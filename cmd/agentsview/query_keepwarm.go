package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/kit/embedconfig"
	kitvec "go.kenn.io/kit/vector"
)

var queryKeepWarmInterval = 4 * time.Minute

type warmQuery struct {
	enc        vectorEncoder
	model, key string
	armed      bool
	override   bool
}

// queryWarmer follows the current serving encoder across replica rewires.
type queryWarmer struct {
	ctx       context.Context
	mu        sync.Mutex
	current   *warmQuery
	scheduler *poller.Scheduler
	wake      chan struct{}
	wg        sync.WaitGroup
	stopped   bool
}

func newQueryWarmer(ctx context.Context) *queryWarmer {
	return &queryWarmer{ctx: ctx}
}

func (w *queryWarmer) wait() {
	w.mu.Lock()
	w.stopped = true
	scheduler := w.scheduler
	w.mu.Unlock()
	if scheduler != nil {
		scheduler.Wait()
	}
	w.wg.Wait()
}

func (w *queryWarmer) wrap(enc vectorEncoder, cfg config.VectorEmbeddingsConfig) kitvec.EncodeFunc {
	_, server, err := cfg.Server("")
	var current *warmQuery
	if err == nil && !server.Local && server.EmbedDeployment().API != embedconfig.APIKit {
		if key, err := server.APIKey(); err == nil {
			current = &warmQuery{enc: enc, model: cfg.Model, key: key}
		}
	}
	w.mu.Lock()
	w.current = current
	w.mu.Unlock()
	if current == nil {
		return enc.Encode
	}
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		vectors, err := enc.Encode(ctx, texts)
		if err == nil {
			w.mu.Lock()
			if !w.stopped && w.current == current && w.ctx.Err() == nil {
				wake := !current.armed || current.override
				current.armed = true
				if w.scheduler == nil {
					w.scheduler = poller.Start(w.ctx, poller.Job{Name: "query-model-warm", Interval: queryKeepWarmInterval, Run: w.run})
					w.wake = make(chan struct{}, 1)
					w.wg.Go(func() {
						for {
							select {
							case <-w.ctx.Done():
								return
							case <-w.wake:
								_ = w.scheduler.TriggerNow("query-model-warm")
							}
						}
					})
				}
				if wake {
					select {
					case w.wake <- struct{}{}:
					default:
					}
				}
			}
			w.mu.Unlock()
		}
		return vectors, err
	}
}

func (w *queryWarmer) run(ctx context.Context) error {
	w.mu.Lock()
	current := w.current
	if current != nil && !current.armed {
		current = nil
	}
	w.mu.Unlock()
	if current == nil {
		return nil
	}
	attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if endpoint, err := current.enc.Endpoint(attempt); err == nil {
		if override, known := warmOllama(attempt, endpoint, current.model, current.key); known {
			w.mu.Lock()
			if w.current == current {
				current.override = override
			}
			w.mu.Unlock()
		}
	}
	return nil
}

var ollamaWarmClient = &http.Client{}

// warmOllama checks the current expiry each tick and preserves longer retention.
func warmOllama(ctx context.Context, endpoint, model, key string) (bool, bool) {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return false, false
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.RawPath = ""
	for _, keepAlive := range []string{"", "5m"} {
		u.Path = base + "/api/ps"
		expiry, ok := ollamaExpiry(ctx, u.String(), model, key)
		if !ok {
			return false, false
		}
		if expiry != nil && (expiry.IsZero() || time.Until(*expiry) > queryKeepWarmInterval+30*time.Second) {
			return false, true
		}
		u.Path = base + "/api/embed"
		if keepAlive == "5m" {
			ollamaRefresh(ctx, u.String(), model, key, keepAlive)
			return true, true
		}
		if !ollamaRefresh(ctx, u.String(), model, key, keepAlive) {
			return false, false
		}
	}
	return false, false
}

func ollamaExpiry(ctx context.Context, endpoint, model, key string) (*time.Time, bool) {
	var processes struct {
		Models []struct {
			Name      string    `json:"name"`
			Model     string    `json:"model"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"models"`
	}
	if !ollamaJSON(ctx, http.MethodGet, endpoint, key, nil, &processes) || processes.Models == nil {
		return nil, false
	}
	for _, running := range processes.Models {
		if sameOllamaModel(model, running.Name) || sameOllamaModel(model, running.Model) {
			return &running.ExpiresAt, true
		}
	}
	return nil, true
}

func ollamaRefresh(ctx context.Context, endpoint, model, key, keepAlive string) bool {
	body := struct {
		Model     string `json:"model"`
		Input     string `json:"input"`
		KeepAlive string `json:"keep_alive,omitzero"`
	}{Model: model, KeepAlive: keepAlive}
	return ollamaJSON(ctx, http.MethodPost, endpoint, key, body, nil)
}

func ollamaJSON(ctx context.Context, method, endpoint, key string, input, output any) bool {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return false
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return false
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := ollamaWarmClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || output != nil && resp.StatusCode != http.StatusOK {
		return false
	}
	return output == nil || json.UnmarshalRead(io.LimitReader(resp.Body, 1<<20), output) == nil
}

func sameOllamaModel(a, b string) bool {
	return b != "" && strings.TrimSuffix(a, ":latest") == strings.TrimSuffix(b, ":latest")
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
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

const queryKeepWarmJob = "query-model-warm"

type warmQuery struct {
	enc        vectorEncoder
	model, key string
	armed      bool
}

// queryWarmer follows the current serving encoder across replica rewires.
type queryWarmer struct {
	ctx       context.Context
	mu        sync.Mutex
	current   *warmQuery
	scheduler *poller.Scheduler
}

func newQueryWarmer(ctx context.Context) *queryWarmer {
	return &queryWarmer{ctx: ctx}
}

func (w *queryWarmer) wait() {
	w.mu.Lock()
	scheduler := w.scheduler
	w.mu.Unlock()
	if scheduler != nil {
		scheduler.Wait()
	}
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
			var scheduler *poller.Scheduler
			w.mu.Lock()
			if w.current == current && !current.armed && w.ctx.Err() == nil {
				if w.scheduler == nil {
					w.scheduler = poller.Start(w.ctx, poller.Job{Name: queryKeepWarmJob, Interval: queryKeepWarmInterval, Run: w.run})
				}
				current.armed = true
				scheduler = w.scheduler
			}
			w.mu.Unlock()
			if scheduler != nil {
				go func() { _ = scheduler.TriggerNow(queryKeepWarmJob) }()
			}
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
		warmOllama(attempt, endpoint, current.model, current.key)
	}
	return nil
}

var ollamaWarmClient = &http.Client{}

// warmOllama checks the current expiry each tick and preserves longer retention.
func warmOllama(ctx context.Context, endpoint, model, key string) {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.RawPath = ""
	u.Path = base + "/api/ps"
	expiry, ok := ollamaExpiry(ctx, u.String(), model, key)
	if !ok || warmExpirySufficient(expiry) {
		return
	}
	// A plain refresh preserves the runner's configured retention after a restart.
	u.Path = base + "/api/embed"
	if !ollamaRefresh(ctx, u.String(), model, key, "") {
		return
	}
	u.Path = base + "/api/ps"
	expiry, ok = ollamaExpiry(ctx, u.String(), model, key)
	if !ok || warmExpirySufficient(expiry) {
		return
	}
	u.Path = base + "/api/embed"
	ollamaRefresh(ctx, u.String(), model, key, "5m")
}

func warmExpirySufficient(expiry *time.Time) bool {
	return expiry != nil && (expiry.IsZero() || time.Until(*expiry) > queryKeepWarmInterval+30*time.Second)
}

func ollamaExpiry(ctx context.Context, endpoint, model, key string) (*time.Time, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := ollamaWarmClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	var processes struct {
		Models []struct {
			Name      string    `json:"name"`
			Model     string    `json:"model"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"models"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&processes) != nil || processes.Models == nil {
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
	body := map[string]string{"model": model, "input": ""}
	if keepAlive != "" {
		body["keep_alive"] = keepAlive
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := ollamaWarmClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func sameOllamaModel(a, b string) bool {
	return b != "" && strings.TrimSuffix(a, ":latest") == strings.TrimSuffix(b, ":latest")
}

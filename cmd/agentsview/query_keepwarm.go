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
	enc                   vectorEncoder
	model, key, keepAlive string
	armed                 bool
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
	if current.keepAlive == "-" {
		current.keepAlive = ""
	}
	attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if endpoint, err := current.enc.Endpoint(attempt); err == nil {
		current.keepAlive = warmOllama(attempt, endpoint, current.model, current.key, current.keepAlive)
	}
	return nil
}

var ollamaWarmClient = &http.Client{}

// warmOllama learns the server's retention before extending a short lifetime.
func warmOllama(ctx context.Context, endpoint, model, key, keepAlive string) string {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return ""
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.RawPath = ""
	if keepAlive == "" {
		u.Path = base + "/api/ps"
		expiry, ok := ollamaExpiry(ctx, u.String(), model, key)
		if !ok {
			return ""
		}
		if expiry != nil {
			if expiry.IsZero() || time.Until(*expiry) > 365*24*time.Hour {
				return "-"
			}
			if time.Until(*expiry) > queryKeepWarmInterval+30*time.Second {
				return ""
			}
		}
		// A plain refresh reveals the configured retention, even after a restart.
		u.Path = base + "/api/embed"
		if !ollamaRefresh(ctx, u.String(), model, key, "") {
			return ""
		}
		u.Path = base + "/api/ps"
		expiry, ok = ollamaExpiry(ctx, u.String(), model, key)
		if !ok {
			return ""
		}
		keepAlive = "5m"
		if expiry != nil {
			if expiry.IsZero() || time.Until(*expiry) > 365*24*time.Hour {
				return "-"
			}
			if duration := time.Until(*expiry).Round(time.Minute); duration > 5*time.Minute {
				keepAlive = duration.String()
			}
		}
	}
	u.Path = base + "/api/embed"
	if !ollamaRefresh(ctx, u.String(), model, key, keepAlive) {
		return ""
	}
	return keepAlive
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

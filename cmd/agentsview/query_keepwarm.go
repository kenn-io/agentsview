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
	"go.kenn.io/agentsview/internal/vector"
	"go.kenn.io/kit/embedconfig"
	kitvec "go.kenn.io/kit/vector"
)

var queryKeepWarmInterval = 4 * time.Minute

type warmQuery struct {
	enc        vectorEncoder
	model, key string
	armed      bool
}

// queryWarmer follows the current serving encoder across replica rewires.
type queryWarmer struct {
	ctx     context.Context
	mu      sync.Mutex
	current *warmQuery
	wake    chan struct{}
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
	if w.wake == nil {
		w.wake = make(chan struct{}, 1)
		go w.run()
	}
	w.mu.Unlock()
	if current == nil {
		return enc.Encode
	}
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		vectors, err := enc.Encode(ctx, texts)
		if err == nil {
			w.mu.Lock()
			if w.current == current && !current.armed {
				current.armed = true
				select {
				case w.wake <- struct{}{}:
				default:
				}
			}
			w.mu.Unlock()
		}
		return vectors, err
	}
}

func (w *queryWarmer) run() {
	ticker := time.NewTicker(queryKeepWarmInterval)
	defer ticker.Stop()
	var excludedEndpoint string
	var previous *warmQuery
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.wake:
		case <-ticker.C:
		}
		w.mu.Lock()
		current := w.current
		if current != nil && !current.armed {
			current = nil
		}
		w.mu.Unlock()
		if current == nil {
			continue
		}
		if current != previous {
			previous, excludedEndpoint = current, ""
		}
		attempt, cancel := context.WithTimeout(w.ctx, 30*time.Second)
		if endpoint, err := current.enc.Endpoint(attempt); err == nil && endpoint != excludedEndpoint {
			if !warmQueryEndpoint(attempt, endpoint, current.model, current.key) {
				excludedEndpoint = endpoint
			}
		}
		cancel()
	}
}

func warmQueryEndpoint(ctx context.Context, endpoint, model, key string) bool {
	warmCtx, release, ok := vector.TryWarmEndpoint(ctx, endpoint)
	if !ok {
		return true
	}
	defer release()
	return warmOllama(warmCtx, endpoint, model, key)
}

var ollamaWarmClient = &http.Client{
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// warmOllama returns false for ineligible endpoints; temporary failures retry.
func warmOllama(ctx context.Context, endpoint, model, key string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return false
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.Path = base + "/api/ps"
	u.RawPath = ""
	expiry, valid, eligible := ollamaExpiry(ctx, u.String(), model, key)
	if !valid || !eligible {
		return eligible
	}
	margin := queryKeepWarmInterval + 30*time.Second
	if expiry != nil && (expiry.IsZero() || time.Until(*expiry) > margin) {
		return true
	}
	u.Path = base + "/api/embed"
	if expiry == nil {
		ollamaRefresh(ctx, u.String(), model, key, "5m")
		return true
	}
	if !ollamaRefresh(ctx, u.String(), model, key, "") {
		return true
	}
	u.Path = base + "/api/ps"
	expiry, valid, eligible = ollamaExpiry(ctx, u.String(), model, key)
	if valid && eligible && (expiry == nil || (!expiry.IsZero() && time.Until(*expiry) <= margin)) {
		u.Path = base + "/api/embed"
		ollamaRefresh(ctx, u.String(), model, key, "5m")
	}
	return eligible
}

func ollamaExpiry(ctx context.Context, endpoint, model, key string) (*time.Time, bool, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, false
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := ollamaWarmClient.Do(req)
	if err != nil {
		return nil, false, true
	}
	defer resp.Body.Close()
	var processes struct {
		Models []struct {
			Name      string    `json:"name"`
			Model     string    `json:"model"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"models"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&processes)
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode == http.StatusOK && (err != nil || processes.Models == nil)) {
		return nil, false, false
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, false, true
	}
	for _, running := range processes.Models {
		if sameOllamaModel(model, running.Name) || sameOllamaModel(model, running.Model) {
			return &running.ExpiresAt, true, true
		}
	}
	return nil, true, true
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

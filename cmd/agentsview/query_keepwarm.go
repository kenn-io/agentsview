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
	"go.kenn.io/kit/embedconfig"
	kitvec "go.kenn.io/kit/vector"
)

const queryKeepWarmInterval = 4 * time.Minute

func isOllamaEndpoint(endpoint string, cpuFallback bool) bool {
	u, err := url.Parse(endpoint)
	return (err == nil && u.Port() == "11434") || cpuFallback
}

// queryWarmer owns the warmers for a serving instance, including encoders
// installed later after a replica push.
type queryWarmer struct {
	ctx context.Context
	wg  sync.WaitGroup
}

func (w *queryWarmer) wrap(enc vectorEncoder, cfg config.VectorEmbeddingsConfig) kitvec.EncodeFunc {
	_, server, err := cfg.Server("")
	if err != nil || server.Local || server.EmbedDeployment().API == embedconfig.APIKit {
		return enc.Encode
	}
	key, err := server.APIKey()
	if err != nil {
		return enc.Encode
	}
	signal := make(chan struct{}, 1)
	w.wg.Go(func() {
		ticker := time.NewTicker(queryKeepWarmInterval)
		defer ticker.Stop()
		searched := false
		var excludedEndpoint string
		for {
			select {
			case <-w.ctx.Done():
				return
			case <-signal:
				searched = true
			case <-ticker.C:
				if !searched {
					continue
				}
			}
			attempt, cancel := context.WithTimeout(w.ctx, 30*time.Second)
			if endpoint, err := enc.Endpoint(attempt); err == nil && endpoint != excludedEndpoint {
				if !warmOllama(attempt, endpoint, cfg.Model, key) {
					excludedEndpoint = endpoint
				}
			}
			cancel()
		}
	})
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		vectors, err := enc.Encode(ctx, texts)
		if err == nil {
			select {
			case signal <- struct{}{}:
			default:
			}
		}
		return vectors, err
	}
}

var ollamaWarmClient = &http.Client{
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// warmOllama returns false only when the endpoint is ineligible, so temporary
// failures can be retried without repeatedly probing other local servers.
func warmOllama(ctx context.Context, endpoint, model, key string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return false
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.Path = base + "/api/ps"
	u.RawPath = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := ollamaWarmClient.Do(req)
	if err != nil {
		return true
	}
	var processes struct {
		Models []struct {
			Name      string    `json:"name"`
			Model     string    `json:"model"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"models"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&processes)
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode == http.StatusOK && (err != nil || processes.Models == nil)) {
		return false
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		return true
	}
	for _, running := range processes.Models {
		if (sameOllamaModel(model, running.Name) || sameOllamaModel(model, running.Model)) && time.Until(running.ExpiresAt) > 5*time.Minute {
			return true
		}
	}
	u.Path = base + "/api/embed"
	body, err := json.Marshal(map[string]string{"model": model, "input": "", "keep_alive": "5m"})
	if err != nil {
		return true
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return true
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if resp, err := ollamaWarmClient.Do(req); err == nil {
		resp.Body.Close()
	}
	return true
}

func sameOllamaModel(a, b string) bool {
	return b != "" && strings.TrimSuffix(a, ":latest") == strings.TrimSuffix(b, ":latest")
}

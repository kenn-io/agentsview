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
	identity warmIdentity
	armed    bool
	checked  bool
	short    bool
	queried  time.Time
}

type warmIdentity struct {
	model, endpoint, key string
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
	identity, ok := warmIdentityFor(cfg, "")
	var current *warmQuery
	if ok {
		current = &warmQuery{identity: identity}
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
			queried := time.Now()
			endpoint, endpointErr := enc.Endpoint(ctx)
			if endpointErr == nil {
				w.querySucceeded(current, endpoint, queried)
			}
		}
		return vectors, err
	}
}

func warmIdentityFor(cfg config.VectorEmbeddingsConfig, name string) (warmIdentity, bool) {
	_, server, err := cfg.Server(name)
	if err != nil || server.Local || server.EmbedDeployment().API == embedconfig.APIKit {
		return warmIdentity{}, false
	}
	var endpoint string
	if server.Endpoint != "" {
		endpoint, err = server.EmbedDeployment().Canonical()
		if err != nil {
			return warmIdentity{}, false
		}
	}
	key, err := server.APIKey()
	if err != nil {
		return warmIdentity{}, false
	}
	return warmIdentity{model: cfg.Model, endpoint: endpoint, key: key}, true
}

func (w *queryWarmer) startLocked() {
	if w.scheduler != nil {
		return
	}
	w.wake = make(chan struct{}, 1)
	w.scheduler = poller.Start(w.ctx, poller.Job{Name: "query-model-warm", Interval: queryKeepWarmInterval, Run: w.run})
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

func (w *queryWarmer) signalLocked() {
	if w.wake == nil || w.stopped || w.ctx.Err() != nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *queryWarmer) querySucceeded(current *warmQuery, endpoint string, queried time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.current != current || w.ctx.Err() != nil {
		return
	}
	first := !current.armed || current.identity.endpoint != endpoint
	if current.identity.endpoint != endpoint || current.short {
		current.identity.endpoint = endpoint
		current.checked = false
		current.short = false
	}
	current.armed = true
	if !current.checked {
		current.queried = queried
	}
	w.startLocked()
	if first || !current.checked {
		w.signalLocked()
	}
}

func (w *queryWarmer) run(ctx context.Context) error {
	w.mu.Lock()
	current := w.current
	if current == nil || !current.armed || current.short {
		w.mu.Unlock()
		return nil
	}
	identity := current.identity
	var queried time.Time
	if !current.checked {
		queried = current.queried
	}
	w.mu.Unlock()

	attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	short, known := warmOllama(attempt, identity.endpoint, identity.model, identity.key, queried)
	w.mu.Lock()
	if known && w.current == current && current.identity == identity && (queried.IsZero() || current.queried.Equal(queried)) {
		current.checked = true
		current.short = short
	}
	w.mu.Unlock()
	return nil
}

var ollamaWarmClient = &http.Client{}

// warmOllama leaves a short or absent model alone after an embedding. On a
// later tick it refreshes a loaded model using the server's own retention.
func warmOllama(ctx context.Context, endpoint, model, key string, queried time.Time) (bool, bool) {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return false, false
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.RawPath = ""
	u.Path = base + "/api/ps"
	expiry, ok := ollamaExpiry(ctx, u.String(), model, key)
	if !ok {
		return false, false
	}
	if !queried.IsZero() && (expiry == nil || !expiry.IsZero() && expiry.Sub(queried).Round(time.Second) < 5*time.Minute) {
		return true, true
	}
	if expiry == nil || expiry.IsZero() || time.Until(*expiry) > queryKeepWarmInterval+30*time.Second {
		return false, true
	}
	u.Path = base + "/api/embed"
	return false, ollamaRefresh(ctx, u.String(), model, key)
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

func ollamaRefresh(ctx context.Context, endpoint, model, key string) bool {
	body := struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}{Model: model}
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

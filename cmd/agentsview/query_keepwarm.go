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
	identity  warmIdentity
	armed     bool
	checked   bool
	short     bool
	lastTouch time.Time
	touches   uint64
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

var activeQueryWarmers = struct {
	sync.Mutex
	items map[*queryWarmer]struct{}
}{items: make(map[*queryWarmer]struct{})}

func newQueryWarmer(ctx context.Context) *queryWarmer {
	w := &queryWarmer{ctx: ctx}
	activeQueryWarmers.Lock()
	activeQueryWarmers.items[w] = struct{}{}
	activeQueryWarmers.Unlock()
	return w
}

func (w *queryWarmer) wait() {
	activeQueryWarmers.Lock()
	delete(activeQueryWarmers.items, w)
	activeQueryWarmers.Unlock()
	w.mu.Lock()
	w.stopped = true
	scheduler := w.scheduler
	w.mu.Unlock()
	if scheduler != nil {
		scheduler.Wait()
	}
	w.wg.Wait()
}

func recordEmbeddingTouch(endpoint, model string, at time.Time) {
	activeQueryWarmers.Lock()
	defer activeQueryWarmers.Unlock()
	for w := range activeQueryWarmers.items {
		w.mu.Lock()
		if current := w.current; current != nil && current.armed && current.identity.endpoint == endpoint && sameOllamaModel(current.identity.model, model) {
			current.touches++
			if at.After(current.lastTouch) {
				current.lastTouch = at
			}
		}
		w.mu.Unlock()
	}
}

type embeddingTouchKey struct{}

type embeddingTouch struct {
	sync.Mutex
	endpoint, model string
	at              time.Time
}

type embeddingTouchTransport struct {
	endpoint, model, embeddingsPath, nativePath string
}

func observeEmbeddingTouch(ctx context.Context, endpoint, model string, started time.Time) {
	recordEmbeddingTouch(endpoint, model, started)
	if touch, ok := ctx.Value(embeddingTouchKey{}).(*embeddingTouch); ok {
		touch.Lock()
		if started.After(touch.at) {
			touch.endpoint, touch.model, touch.at = endpoint, model, started
		}
		touch.Unlock()
	}
}

func (t embeddingTouchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	started := time.Now()
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && req.Method == http.MethodPost && (req.URL.Path == t.embeddingsPath || req.URL.Path == t.nativePath) {
		observeEmbeddingTouch(req.Context(), t.endpoint, t.model, started)
	}
	return resp, err
}

func warmEmbeddingClient(endpoint, model string, timeout time.Duration) *http.Client {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return nil
	}
	path := strings.TrimSuffix(u.Path, "/")
	return &http.Client{Timeout: timeout, Transport: embeddingTouchTransport{
		endpoint: endpoint, model: model, embeddingsPath: path + "/embeddings", nativePath: strings.TrimSuffix(path, "/v1") + "/api/embed",
	}}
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
		touch := &embeddingTouch{}
		vectors, err := enc.Encode(context.WithValue(ctx, embeddingTouchKey{}, touch), texts)
		if err == nil {
			endpoint, endpointErr := enc.Endpoint(ctx)
			if endpointErr == nil {
				var started time.Time
				touch.Lock()
				if touch.endpoint == endpoint && sameOllamaModel(current.identity.model, touch.model) {
					started = touch.at
				}
				touch.Unlock()
				w.querySucceeded(current, endpoint, started)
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

func (w *queryWarmer) querySucceeded(current *warmQuery, endpoint string, started time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.current != current || w.ctx.Err() != nil {
		return
	}
	if current.identity.endpoint != endpoint {
		current.identity.endpoint = endpoint
		current.lastTouch = time.Time{}
		current.checked = false
		current.short = false
	} else if current.short {
		current.checked = false
		current.short = false
	}
	current.armed = true
	if started.After(current.lastTouch) {
		current.lastTouch = started
	}
	w.startLocked()
	if !current.checked {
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
	touches := current.touches
	w.mu.Unlock()

	attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	short, known, refreshed := warmOllama(attempt, identity.endpoint, identity.model, identity.key, func() (time.Time, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.current != current || current.identity != identity || current.touches != touches || w.stopped {
			return time.Time{}, false
		}
		return current.lastTouch, true
	})
	w.mu.Lock()
	if known && w.current == current && current.identity == identity && current.touches == touches {
		current.checked = true
		current.short = short
	}
	w.mu.Unlock()
	if !refreshed.IsZero() {
		recordEmbeddingTouch(identity.endpoint, identity.model, refreshed)
	}
	return nil
}

var ollamaWarmClient = &http.Client{}

// warmOllama leaves a short or absent model alone after an embedding. On a
// later tick it refreshes a loaded model using the server's own retention.
func warmOllama(ctx context.Context, endpoint, model, key string, lastTouch func() (time.Time, bool)) (bool, bool, time.Time) {
	u, err := url.Parse(endpoint)
	if err != nil || !isLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return false, false, time.Time{}
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.RawPath = ""
	u.Path = base + "/api/ps"
	expiry, ok := ollamaExpiry(ctx, u.String(), model, key)
	if !ok {
		return false, false, time.Time{}
	}
	touched, current := lastTouch()
	if !current {
		return false, false, time.Time{}
	}
	if expiry == nil {
		return true, true, time.Time{}
	}
	if !expiry.IsZero() && expiry.Sub(touched) < 4*time.Minute+50*time.Second {
		return true, true, time.Time{}
	}
	if expiry.IsZero() || time.Until(*expiry) > queryKeepWarmInterval+30*time.Second {
		return false, true, time.Time{}
	}
	u.Path = base + "/api/embed"
	started := time.Now()
	if !ollamaRefresh(ctx, u.String(), model, key) {
		return false, false, time.Time{}
	}
	return false, true, started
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

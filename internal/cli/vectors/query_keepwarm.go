package vectors

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/kit/embedconfig"
	kitvec "go.kenn.io/kit/vector"
)

var queryKeepWarmInterval = 4 * time.Minute

type warmQuery struct {
	identity  warmIdentity
	loading   bool
	armed     bool
	checked   bool
	short     bool
	notOllama bool
	lastTouch time.Time
	touches   uint64
}

type warmIdentity struct {
	model, endpoint, key string
}

// QueryWarmer follows the current serving encoder across replica rewires.
type QueryWarmer struct {
	Ctx       context.Context
	mu        sync.Mutex
	current   *warmQuery
	scheduler *poller.Scheduler
	wake      chan struct{}
	wg        sync.WaitGroup
	stopped   bool
}

var activeQueryWarmers = struct {
	sync.Mutex
	items map[*QueryWarmer]struct{}
}{items: make(map[*QueryWarmer]struct{})}

func NewQueryWarmer(ctx context.Context) *QueryWarmer {
	w := &QueryWarmer{Ctx: ctx}
	activeQueryWarmers.Lock()
	activeQueryWarmers.items[w] = struct{}{}
	activeQueryWarmers.Unlock()
	return w
}

func (w *QueryWarmer) Wait() {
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

func localOllamaURL(endpoint string) *url.URL {
	u, err := url.Parse(endpoint)
	if err != nil || !managedcaddy.IsLoopbackHost(u.Hostname()) || !strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") {
		return nil
	}
	return u
}

func warmEmbeddingClient(endpoint, model string, timeout time.Duration) *http.Client {
	u := localOllamaURL(endpoint)
	if u == nil {
		return nil
	}
	path := strings.TrimSuffix(u.Path, "/")
	return &http.Client{Timeout: timeout, Transport: embeddingTouchTransport{
		endpoint: endpoint, model: model, embeddingsPath: path + "/embeddings", nativePath: strings.TrimSuffix(path, "/v1") + "/api/embed",
	}}
}

func (w *QueryWarmer) wrap(enc vectorEncoder, cfg config.VectorEmbeddingsConfig) kitvec.EncodeFunc {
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
	encode := func(ctx context.Context, texts []string) ([][]float32, error) {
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
	if identity.endpoint != "" && localOllamaURL(identity.endpoint) == nil {
		return encode
	}
	return w.keepLoading(current, encode)
}

// Ollama aborts a cold load when its last client disconnects. Let one
// request finish under the encoder timeout and daemon lifetime when
// hybrid search returns word matches before the model is ready.
func (w *QueryWarmer) keepLoading(current *warmQuery, encode kitvec.EncodeFunc) kitvec.EncodeFunc {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		fallback := searchdb.HybridKeywordFallback(ctx)
		if fallback == nil {
			return encode(ctx, texts)
		}
		w.mu.Lock()
		if current.loading || current.notOllama || w.stopped || w.current != current {
			w.mu.Unlock()
			return encode(ctx, texts)
		}
		current.loading = true
		load, cancel := context.WithCancel(w.Ctx)
		done := make(chan struct{})
		var vectors [][]float32
		var err error
		w.wg.Go(func() {
			defer cancel()
			vectors, err = encode(load, texts)
			w.mu.Lock()
			current.loading = false
			w.mu.Unlock()
			close(done)
		})
		w.mu.Unlock()
		select {
		case <-done:
			return vectors, err
		case <-ctx.Done():
			select {
			case <-fallback:
			default:
				cancel()
				<-done
			}
			return nil, ctx.Err()
		}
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

func (w *QueryWarmer) startLocked() {
	if w.scheduler != nil {
		return
	}
	w.wake = make(chan struct{}, 1)
	w.scheduler = poller.Start(w.Ctx, poller.Job{Name: "query-model-warm", Interval: queryKeepWarmInterval, Run: w.run})
	w.wg.Go(func() {
		for {
			select {
			case <-w.Ctx.Done():
				return
			case <-w.wake:
				_ = w.scheduler.TriggerNow("query-model-warm")
			}
		}
	})
}

func (w *QueryWarmer) signalLocked() {
	if w.wake == nil || w.stopped || w.Ctx.Err() != nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *QueryWarmer) querySucceeded(current *warmQuery, endpoint string, started time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.current != current || w.Ctx.Err() != nil {
		return
	}
	if current.identity.endpoint != endpoint {
		current.identity.endpoint = endpoint
		current.lastTouch = time.Time{}
		current.checked = false
		current.short = false
		current.notOllama = false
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

func (w *QueryWarmer) run(ctx context.Context) error {
	w.mu.Lock()
	current := w.current
	if current == nil || !current.armed || current.short || current.notOllama {
		w.mu.Unlock()
		return nil
	}
	identity := current.identity
	touches := current.touches
	w.mu.Unlock()

	attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	check := warmOllama(attempt, identity.endpoint, identity.model, identity.key, func() (time.Time, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.current != current || current.identity != identity || current.touches != touches || w.stopped {
			return time.Time{}, false
		}
		return current.lastTouch, true
	})
	w.mu.Lock()
	if check.known && w.current == current && current.identity == identity {
		// Which server answers does not depend on embedding timing, so an
		// embedding during the probe only invalidates a retention verdict.
		if check.notOllama {
			current.checked = true
			current.notOllama = true
		} else if current.touches == touches {
			current.checked = true
			current.short = check.short
		}
	}
	w.mu.Unlock()
	if !check.refreshed.IsZero() {
		recordEmbeddingTouch(identity.endpoint, identity.model, check.refreshed)
	}
	return nil
}

// warmCheck is the outcome of one keep-warm tick. known is false when the
// tick reached no verdict and the next tick should check again.
type warmCheck struct {
	known, short, notOllama bool
	refreshed               time.Time
}

var ollamaWarmClient = &http.Client{}

// warmOllama leaves a short or absent model alone after an embedding. On a
// later tick it refreshes a loaded model using the server's own retention.
func warmOllama(ctx context.Context, endpoint, model, key string, lastTouch func() (time.Time, bool)) warmCheck {
	u := localOllamaURL(endpoint)
	if u == nil {
		return warmCheck{}
	}
	base := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1")
	u.RawPath = ""
	u.Path = base + "/api/ps"
	expiry, probe := ollamaExpiry(ctx, u.String(), model, key)
	switch probe {
	case ollamaProbeRetry:
		return warmCheck{}
	case ollamaProbeOther:
		return warmCheck{known: true, notOllama: true}
	case ollamaProbeOllama:
	}
	touched, current := lastTouch()
	if !current {
		return warmCheck{}
	}
	if expiry == nil {
		return warmCheck{known: true, short: true}
	}
	if !expiry.IsZero() && expiry.Sub(touched) < 4*time.Minute+50*time.Second {
		return warmCheck{known: true, short: true}
	}
	if expiry.IsZero() || time.Until(*expiry) > queryKeepWarmInterval+30*time.Second {
		return warmCheck{known: true}
	}
	u.Path = base + "/api/embed"
	started := time.Now()
	if !ollamaRefresh(ctx, u.String(), model, key) {
		return warmCheck{}
	}
	return warmCheck{known: true, refreshed: started}
}

type ollamaProbe int

const (
	ollamaProbeRetry ollamaProbe = iota
	ollamaProbeOllama
	ollamaProbeOther
)

// ollamaExpiry reads the model's expiry from Ollama's /api/ps. Ollama always
// answers 200 with a models array, empty when nothing is loaded. Any other
// complete reply comes from a different server on the same port, such as LM
// Studio or llama-swap, so the caller stops checking it. Connection failures,
// server errors, and cut-off bodies are retried.
func ollamaExpiry(ctx context.Context, endpoint, model, key string) (*time.Time, ollamaProbe) {
	resp, err := ollamaDo(ctx, http.MethodGet, endpoint, key, nil)
	if err != nil {
		return nil, ollamaProbeRetry
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return nil, ollamaProbeRetry
	}
	if resp.StatusCode != http.StatusOK {
		return nil, ollamaProbeOther
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, ollamaProbeRetry
	}
	var processes struct {
		Models []struct {
			Name      string    `json:"name"`
			Model     string    `json:"model"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"models"`
	}
	if err := json.Unmarshal(payload, &processes); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ollamaProbeRetry
		}
		return nil, ollamaProbeOther
	}
	if processes.Models == nil {
		return nil, ollamaProbeOther
	}
	for _, running := range processes.Models {
		if sameOllamaModel(model, running.Name) || sameOllamaModel(model, running.Model) {
			return &running.ExpiresAt, ollamaProbeOllama
		}
	}
	return nil, ollamaProbeOllama
}

func ollamaRefresh(ctx context.Context, endpoint, model, key string) bool {
	body := struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}{Model: model}
	resp, err := ollamaDo(ctx, http.MethodPost, endpoint, key, body)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func ollamaDo(ctx context.Context, method, endpoint, key string, input any) (*http.Response, error) {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return ollamaWarmClient.Do(req)
}

func sameOllamaModel(a, b string) bool {
	return b != "" && strings.TrimSuffix(a, ":latest") == strings.TrimSuffix(b, ":latest")
}

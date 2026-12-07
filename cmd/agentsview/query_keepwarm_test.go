package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/vector"
	"go.kenn.io/kit/embedconfig"
)

func TestWarmOllamaRetention(t *testing.T) {
	for _, tc := range []struct {
		name               string
		initial, refreshed time.Duration
		want               []string
	}{
		{"aged hour", 4 * time.Minute, time.Hour, []string{""}},
		{"default", 4 * time.Minute, 5 * time.Minute, []string{""}},
		{"one minute", time.Minute, time.Minute, []string{"", "5m"}},
		{"zero", 0, 0, []string{"5m"}},
		{"still warm", time.Hour, time.Hour, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posts []string
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/api/ps":
					expiry := tc.initial
					if calls > 0 {
						expiry = tc.refreshed
					}
					calls++
					if expiry == 0 {
						fmt.Fprint(w, `{"models":[]}`)
						return
					}
					fmt.Fprintf(w, `{"models":[{"name":"model-a:latest","expires_at":%q}]}`, time.Now().Add(expiry).Format(time.RFC3339Nano))
				case "/api/embed":
					var body map[string]string
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
						return
					}
					assert.Equal(t, "model-a", body["model"])
					assert.Empty(t, body["input"])
					posts = append(posts, body["keep_alive"])
				}
			}))
			t.Cleanup(server.Close)
			assert.True(t, warmOllama(t.Context(), server.URL+"/v1", "model-a", ""))
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tc.want, posts)
		})
	}
}

func TestWarmOllamaKeepsIndefiniteModel(t *testing.T) {
	var embeds atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			fmt.Fprint(w, `{"models":[{"name":"model-a:latest","expires_at":"0001-01-01T00:00:00Z"}]}`)
		case "/api/embed":
			embeds.Add(1)
		}
	}))
	t.Cleanup(server.Close)
	assert.True(t, warmOllama(t.Context(), server.URL+"/v1", "model-a", ""))
	assert.Zero(t, embeds.Load())
}

type warmTestTransport func(*http.Request) (*http.Response, error)

func (f warmTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type interruptedWarmBody struct {
	ctx     context.Context
	started chan struct{}
	partial bool
}

func (b *interruptedWarmBody) Read(p []byte) (int, error) {
	if !b.partial {
		b.partial = true
		return copy(p, `{"models":[`), nil
	}
	close(b.started)
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *interruptedWarmBody) Close() error { return nil }

func TestWarmOllamaRetriesCanceledPartialBody(t *testing.T) {
	original := ollamaWarmClient
	t.Cleanup(func() { ollamaWarmClient = original })
	started := make(chan struct{})
	var probes atomic.Int32
	ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(r *http.Request) (*http.Response, error) {
		body := io.NopCloser(strings.NewReader(`{"models":[]}`))
		if r.URL.Path == "/api/ps" && probes.Add(1) == 1 {
			body = &interruptedWarmBody{ctx: r.Context(), started: started}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header)}, nil
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- warmOllama(ctx, "http://127.0.0.1:11434/v1", "model-a", "") }()
	select {
	case <-started:
	case <-ctx.Done():
		require.FailNow(t, "partial response was not read")
	}
	cancel()
	assert.True(t, <-done, "a canceled partial response must remain eligible")
	assert.True(t, warmOllama(t.Context(), "http://127.0.0.1:11434/v1", "model-a", ""))
	assert.EqualValues(t, 2, probes.Load())
}

func TestWarmOllamaRetriesPartialResponse(t *testing.T) {
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" && probes.Add(1) == 1 {
			_, _ = fmt.Fprint(w, `{"models":[`)
			return
		}
		_, _ = fmt.Fprint(w, `{"models":[]}`)
	}))
	t.Cleanup(server.Close)
	assert.True(t, warmOllama(t.Context(), server.URL+"/v1", "model-a", ""))
	assert.True(t, warmOllama(t.Context(), server.URL+"/v1", "model-a", ""))
	assert.EqualValues(t, 2, probes.Load())
}

func TestQueryKeepWarmLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		original := ollamaWarmClient
		t.Cleanup(func() { ollamaWarmClient = original })
		var mu sync.Mutex
		var calls []string
		snapshot := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), calls...)
		}
		ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls = append(calls, r.URL.Host)
			mu.Unlock()
			body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})}
		warmer := &queryWarmer{ctx: ctx}
		makeQuery := func(endpoint string) func(context.Context, []string) ([][]float32, error) {
			return warmer.wrap(vectorEncoder{
				Endpoint: func(context.Context) (string, error) { return endpoint, nil },
				Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
			}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
		}
		query := makeQuery("http://127.0.0.1:1111/v1")
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Empty(t, snapshot())
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, []string{"127.0.0.1:1111"}, snapshot())
		for range 5 {
			_, err = query(ctx, []string{"query"})
			require.NoError(t, err)
		}
		synctest.Wait()
		assert.Len(t, snapshot(), 1)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 2)
		query2 := makeQuery("http://127.0.0.1:2222/v1")
		_, err = query2(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, []string{"127.0.0.1:1111", "127.0.0.1:1111", "127.0.0.1:2222"}, snapshot())
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Equal(t, []string{"127.0.0.1:1111", "127.0.0.1:1111", "127.0.0.1:2222", "127.0.0.1:2222"}, snapshot())
		cancel()
		synctest.Wait()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 4)
	})
}

func TestWarmOllamaExcludesOtherEndpoints(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); http.NotFound(w, nil) }))
	t.Cleanup(server.Close)
	assert.False(t, warmOllama(t.Context(), server.URL+"/v1", "model-a", ""))
	assert.False(t, warmOllama(t.Context(), "http://192.0.2.1:11434/v1", "model-a", ""))
	assert.EqualValues(t, 1, requests.Load())
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{}`) }))
	t.Cleanup(other.Close)
	assert.False(t, warmOllama(t.Context(), other.URL+"/v1", "model-a", ""))
}

func TestQueryKeepWarmFailedSearch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	warmer := &queryWarmer{ctx: ctx}
	var endpointCalls atomic.Int32
	query := warmer.wrap(vectorEncoder{
		Endpoint: func(context.Context) (string, error) { endpointCalls.Add(1); return "http://localhost:11434/v1", nil },
		Encode:   func(context.Context, []string) ([][]float32, error) { return nil, errors.New("unavailable") },
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
	_, err := query(ctx, []string{"query"})
	require.Error(t, err)
	assert.Zero(t, endpointCalls.Load())
}

func TestQueryKeepWarmSkipsActiveDocumentEncode(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/embeddings":
			close(started)
			<-release
			fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0,0]}]}`)
		case "/api/ps":
			probes.Add(1)
			fmt.Fprint(w, `{"models":[]}`)
		case "/api/embed":
			fmt.Fprint(w, `{"embeddings":[]}`)
		}
	}))
	t.Cleanup(server.Close)
	endpoint := server.URL + "/v1"
	enc, err := vector.NewEncoder(vector.EncoderConfig{
		Model:      embedconfig.Model{Name: "model-a", Dimensions: 3, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
		Deployment: embedconfig.Deployment{BaseURL: endpoint},
	}, embedconfig.RoleDocument)
	require.NoError(t, err)
	go func() { _, err := enc(t.Context(), []string{"document"}); done <- err }()
	<-started
	assert.True(t, warmQueryEndpoint(t.Context(), endpoint, "model-a", ""))
	assert.Zero(t, probes.Load())
	close(release)
	require.NoError(t, <-done)
	assert.True(t, warmQueryEndpoint(t.Context(), endpoint, "model-a", ""))
	assert.EqualValues(t, 1, probes.Load())
}

func TestQueryCancelsBlockedWarmProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	probeStarted := make(chan struct{})
	probeCanceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			close(probeStarted)
			<-r.Context().Done()
			close(probeCanceled)
		case "/v1/embeddings":
			fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0,0]}]}`)
		}
	}))
	t.Cleanup(server.Close)
	endpoint := server.URL + "/v1"
	enc, err := vector.NewEncoder(vector.EncoderConfig{
		Model:      embedconfig.Model{Name: "model-a", Dimensions: 3, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
		Deployment: embedconfig.Deployment{BaseURL: endpoint},
	}, embedconfig.RoleQuery)
	require.NoError(t, err)
	warmDone := make(chan struct{})
	go func() { defer close(warmDone); warmQueryEndpoint(ctx, endpoint, "model-a", "") }()
	select {
	case <-probeStarted:
	case <-ctx.Done():
		require.FailNow(t, "warm probe did not start")
	}
	_, err = enc(ctx, []string{"query"})
	require.NoError(t, err)
	<-probeCanceled
	<-warmDone
}

func TestQueryKeepWarmRetriesInterruptedProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first, second := make(chan struct{}), make(chan struct{})
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			if probes.Add(1) == 1 {
				_, _ = fmt.Fprint(w, `{"models":[`)
				w.(http.Flusher).Flush()
				close(first)
				<-r.Context().Done()
				return
			}
			close(second)
			_, _ = fmt.Fprint(w, `{"models":[]}`)
		case "/api/embed":
			_, _ = fmt.Fprint(w, `{"embeddings":[]}`)
		case "/v1/embeddings":
			_, _ = fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0,0]}]}`)
		}
	}))
	t.Cleanup(server.Close)
	endpoint := server.URL + "/v1"
	enc, err := vector.NewEncoder(vector.EncoderConfig{
		Model:      embedconfig.Model{Name: "model-a", Dimensions: 3, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
		Deployment: embedconfig.Deployment{BaseURL: endpoint},
	}, embedconfig.RoleQuery)
	require.NoError(t, err)
	warmer := &queryWarmer{ctx: ctx}
	query := warmer.wrap(vectorEncoder{
		Endpoint: func(context.Context) (string, error) { return endpoint, nil },
		Encode:   enc,
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: endpoint}}})
	_, err = query(ctx, []string{"first"})
	require.NoError(t, err)
	select {
	case <-first:
	case <-ctx.Done():
		require.FailNow(t, "first probe did not start")
	}
	_, err = query(ctx, []string{"second"})
	require.NoError(t, err)
	warmer.wake <- struct{}{}
	select {
	case <-second:
	case <-ctx.Done():
		require.FailNow(t, "interrupted probe was not retried")
	}
}

func TestQueryKeepWarmAllowsConcurrentQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		warmer := &queryWarmer{ctx: ctx}
		var calls atomic.Int32
		release := make(chan struct{})
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "", nil },
			Encode: func(context.Context, []string) ([][]float32, error) {
				calls.Add(1)
				<-release
				return [][]float32{{1}}, nil
			},
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
		for range 2 {
			go func() { _, _ = query(ctx, []string{"query"}) }()
		}
		synctest.Wait()
		assert.EqualValues(t, 2, calls.Load())
		close(release)
	})
}

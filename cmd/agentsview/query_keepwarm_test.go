package main

import (
	"context"
	"encoding/json"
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
)

func TestWarmOllamaRetention(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		initial, renewed                         time.Duration
		initialAbsent, renewedAbsent, indefinite bool
		want                                     []string
	}{
		{"default", 4 * time.Minute, 5 * time.Minute, false, false, false, []string{""}},
		{"aged hour", 4 * time.Minute, time.Hour, false, false, false, []string{""}},
		{"absent hour", 0, time.Hour, true, false, false, []string{""}},
		{"absent zero", 0, 0, true, true, false, []string{"", "5m"}},
		{"short", time.Minute, time.Minute, false, false, false, []string{"", "5m"}},
		{"indefinite", 0, 0, false, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posts []string
			checks := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/api/ps":
					absent, duration := tc.initialAbsent, tc.initial
					if checks > 0 {
						absent, duration = tc.renewedAbsent, tc.renewed
					}
					checks++
					if absent {
						_, _ = fmt.Fprint(w, `{"models":[]}`)
						return
					}
					expires := time.Now().Add(duration).Format(time.RFC3339Nano)
					if tc.indefinite {
						expires = "0001-01-01T00:00:00Z"
					}
					_, _ = fmt.Fprintf(w, `{"models":[{"name":"model-a:latest","expires_at":%q}]}`, expires)
				case "/api/embed":
					var body map[string]string
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
						return
					}
					posts = append(posts, body["keep_alive"])
				}
			}))
			t.Cleanup(server.Close)
			warmOllama(t.Context(), server.URL+"/v1", "model-a", "")
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tc.want, posts)
		})
	}
}

func TestWarmOllamaDoesNotShortenAgedHour(t *testing.T) {
	var mu sync.Mutex
	remaining := 56 * time.Minute
	var posts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/ps":
			_, _ = fmt.Fprintf(w, `{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(remaining).Format(time.RFC3339Nano))
		case "/api/embed":
			var body map[string]string
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
				return
			}
			posts = append(posts, body["keep_alive"])
			if body["keep_alive"] == "" {
				remaining = time.Hour
			}
		}
	}))
	t.Cleanup(server.Close)
	warmOllama(t.Context(), server.URL+"/v1", "model-a", "")
	mu.Lock()
	assert.Empty(t, posts)
	remaining = 4 * time.Minute
	mu.Unlock()
	warmOllama(t.Context(), server.URL+"/v1", "model-a", "")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{""}, posts)
}

type warmTestTransport func(*http.Request) (*http.Response, error)

func (f warmTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type canceledWarmReader struct{}

func (canceledWarmReader) Read([]byte) (int, error) { return 0, context.Canceled }

func TestQueryKeepWarmRetriesFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		original := ollamaWarmClient
		t.Cleanup(func() { ollamaWarmClient = original })
		var mu sync.Mutex
		var probes int
		var posts []string
		ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			status, body := http.StatusOK, `{"models":[]}`
			if r.URL.Path == "/api/ps" {
				probes++
				switch probes {
				case 1:
					status = http.StatusNotFound
				case 2:
					status = http.StatusServiceUnavailable
				case 3:
					body = `{"models":[`
				}
			} else {
				var request map[string]string
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					return nil, err
				}
				posts = append(posts, request["keep_alive"])
			}
			reader := io.NopCloser(strings.NewReader(body))
			if r.URL.Path == "/api/ps" && probes == 3 {
				reader = io.NopCloser(io.MultiReader(strings.NewReader(body), canceledWarmReader{}))
			}
			return &http.Response{StatusCode: status, Body: reader, Header: make(http.Header)}, nil
		})}
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
			Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		for range 3 {
			time.Sleep(queryKeepWarmInterval)
			synctest.Wait()
		}
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 5, probes)
		assert.Equal(t, []string{"", "5m"}, posts)
	})
}

func TestQueryKeepWarmTriggersAsynchronously(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	endpoint := server.URL + "/v1"
	warmer := newQueryWarmer(ctx)
	defer func() { cancel(); warmer.wait() }()
	query := warmer.wrap(vectorEncoder{
		Endpoint: func(context.Context) (string, error) { return endpoint, nil },
		Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: endpoint}}})
	done := make(chan error, 1)
	go func() { _, err := query(ctx, []string{"query"}); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		require.FailNow(t, "warm probe did not start")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		require.FailNow(t, "query waited for the warm probe")
	}
}

func TestQueryKeepWarmStartsAfterSuccessfulQuery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	warmer := newQueryWarmer(ctx)
	defer func() { cancel(); warmer.wait() }()
	var attempts atomic.Int32
	query := warmer.wrap(vectorEncoder{
		Endpoint: func(context.Context) (string, error) { return "http://192.0.2.1:11434/v1", nil },
		Encode: func(context.Context, []string) ([][]float32, error) {
			if attempts.Add(1) == 1 {
				return nil, context.Canceled
			}
			return [][]float32{{1}}, nil
		},
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
	assert.Nil(t, warmer.scheduler)
	_, err := query(ctx, []string{"first"})
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, warmer.scheduler)
	_, err = query(ctx, []string{"second"})
	require.NoError(t, err)
	assert.NotNil(t, warmer.scheduler)
}

func TestQueryKeepWarmLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		original := ollamaWarmClient
		t.Cleanup(func() { ollamaWarmClient = original })
		var mu sync.Mutex
		var calls []string
		snapshot := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), calls...) }
		ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls = append(calls, r.URL.Host+r.URL.Path)
			mu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[]}`)), Header: make(http.Header)}, nil
		})}
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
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
		assert.Equal(t, []string{"127.0.0.1:1111/api/ps", "127.0.0.1:1111/api/embed", "127.0.0.1:1111/api/ps", "127.0.0.1:1111/api/embed"}, snapshot())
		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Len(t, snapshot(), 4)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 8)
		query = makeQuery("http://127.0.0.1:2222/v1")
		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Len(t, snapshot(), 12)
		cancel()
		synctest.Wait()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 12)
	})
}

func TestQueryKeepWarmRechecksIndefiniteAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		original := ollamaWarmClient
		t.Cleanup(func() { ollamaWarmClient = original })
		var mu sync.Mutex
		restarted := false
		probes := 0
		var posts []string
		ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			body := `{"models":[]}`
			if r.URL.Path == "/api/ps" {
				probes++
				if !restarted {
					body = `{"models":[{"name":"model-a","expires_at":"0001-01-01T00:00:00Z"}]}`
				} else if len(posts) > 0 {
					body = fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(5*time.Minute).Format(time.RFC3339Nano))
				}
			} else {
				var request map[string]string
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					return nil, err
				}
				posts = append(posts, request["keep_alive"])
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})}
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
			Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		mu.Lock()
		assert.Equal(t, 1, probes)
		restarted = true
		mu.Unlock()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 3, probes)
		assert.Equal(t, []string{""}, posts)
	})
}

func TestQueryKeepWarmPreservesLongRetentionAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		original := ollamaWarmClient
		t.Cleanup(func() { ollamaWarmClient = original })
		var mu sync.Mutex
		var remaining time.Duration
		var posts []string
		ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			body := `{"models":[]}`
			if r.URL.Path == "/api/ps" && remaining > 0 {
				body = fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(remaining).Format(time.RFC3339Nano))
			} else if r.URL.Path == "/api/embed" {
				var request map[string]string
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					return nil, err
				}
				posts = append(posts, request["keep_alive"])
				if remaining > 0 && request["keep_alive"] == "" {
					remaining = time.Hour
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})}
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
			Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		mu.Lock()
		assert.Equal(t, []string{"", "5m"}, posts)
		remaining = 56 * time.Minute
		mu.Unlock()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		mu.Lock()
		assert.Equal(t, []string{"", "5m"}, posts)
		remaining = 4 * time.Minute
		mu.Unlock()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"", "5m", ""}, posts)
	})
}

func TestWarmOllamaSkipsNonLoopback(t *testing.T) {
	original := ollamaWarmClient
	t.Cleanup(func() { ollamaWarmClient = original })
	var calls atomic.Int32
	ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, context.Canceled
	})}
	warmOllama(t.Context(), "http://192.0.2.1:11434/v1", "model-a", "")
	assert.Zero(t, calls.Load())
}

func TestWarmOllamaKeepsFarFutureExpiry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/ps", r.URL.Path)
		_, _ = fmt.Fprint(w, `{"models":[{"name":"model-a","expires_at":"2318-01-01T00:00:00Z"}]}`)
	}))
	t.Cleanup(server.Close)
	warmOllama(t.Context(), server.URL+"/v1", "model-a", "")
}

func TestQueryKeepWarmSkipsKitAndFailedQueries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		server config.VectorEmbeddingsServerConfig
		fail   bool
	}{
		{"kit", config.VectorEmbeddingsServerConfig{API: "kit"}, false},
		{"local", config.VectorEmbeddingsServerConfig{Local: true}, false},
		{"failed query", config.VectorEmbeddingsServerConfig{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var calls atomic.Int32
				warmer := newQueryWarmer(ctx)
				defer func() { cancel(); warmer.wait() }()
				query := warmer.wrap(vectorEncoder{
					Endpoint: func(context.Context) (string, error) { calls.Add(1); return "http://127.0.0.1:11434/v1", nil },
					Encode: func(context.Context, []string) ([][]float32, error) {
						if tc.fail {
							return nil, context.Canceled
						}
						return [][]float32{{1}}, nil
					},
				}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": tc.server}})
				_, _ = query(ctx, []string{"query"})
				time.Sleep(queryKeepWarmInterval)
				synctest.Wait()
				assert.Zero(t, calls.Load())
			})
		})
	}
}

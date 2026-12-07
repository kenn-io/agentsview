package main

import (
	"context"
	"encoding/json/v2"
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
	"go.kenn.io/kit/embedlocal"
)

func TestWarmOllamaRetention(t *testing.T) {
	for _, tc := range []struct {
		name                                                string
		initial, renewed                                    time.Duration
		initialAbsent, renewedAbsent, indefinite, farFuture bool
		want                                                []string
	}{
		{"default", 4 * time.Minute, 5 * time.Minute, false, false, false, false, []string{""}},
		{"absent hour", 0, time.Hour, true, false, false, false, []string{""}},
		{"absent zero", 0, 0, true, true, false, false, []string{"", "5m"}},
		{"short", time.Minute, time.Minute, false, false, false, false, []string{"", "5m"}},
		{"indefinite", 0, 0, false, false, true, false, nil},
		{"far future", 0, 0, false, false, false, true, nil},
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
						_, _ = fmt.Fprint(w, `{"models":[{"name":"other","expires_at":"2318-01-01T00:00:00Z"}]}`)
						return
					}
					expires := time.Now().Add(duration).Format(time.RFC3339Nano)
					if tc.indefinite {
						expires = "0001-01-01T00:00:00Z"
					} else if tc.farFuture {
						expires = "2318-01-01T00:00:00Z"
					}
					_, _ = fmt.Fprintf(w, `{"models":[{"name":"other","expires_at":"2318-01-01T00:00:00Z"},{"name":"model-a:latest","expires_at":%q}]}`, expires)
				case "/api/embed":
					var body map[string]string
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
						return
					}
					keepAlive, present := body["keep_alive"]
					assert.Equal(t, keepAlive != "", present)
					posts = append(posts, keepAlive)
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

type warmTestTransport func(*http.Request) (*http.Response, error)

func (f warmTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func setWarmTransport(t *testing.T, transport warmTestTransport) {
	t.Helper()
	original := ollamaWarmClient
	t.Cleanup(func() { ollamaWarmClient = original })
	ollamaWarmClient = &http.Client{Transport: transport}
}

func warmTestQuery(warmer *queryWarmer, endpoint string) func(context.Context, []string) ([][]float32, error) {
	return warmer.wrap(vectorEncoder{
		Endpoint: func(context.Context) (string, error) { return endpoint, nil },
		Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: endpoint}}})
}

func TestQueryKeepWarmRechecksAfterOverlappingSearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var expiry time.Time
		var probes, refreshes atomic.Int32
		refreshStarted := make(chan struct{})
		releaseRefresh := make(chan struct{})
		var releaseOnce sync.Once
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/ps":
				probes.Add(1)
				mu.Lock()
				current := expiry
				mu.Unlock()
				body := `{"models":[]}`
				if !current.IsZero() {
					body = fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, current.Format(time.RFC3339Nano))
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			case "/api/embed":
				var request map[string]string
				require.NoError(t, json.UnmarshalRead(r.Body, &request))
				mu.Lock()
				expiry = time.Now().Add(time.Minute)
				if request["keep_alive"] == "5m" {
					expiry = time.Now().Add(5 * time.Minute)
				}
				mu.Unlock()
				if request["keep_alive"] == "5m" && refreshes.Add(1) == 1 {
					close(refreshStarted)
					<-releaseRefresh
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
			default:
				return nil, fmt.Errorf("unexpected warm request %s", r.URL.Path)
			}
		})
		warmer := newQueryWarmer(ctx)
		defer func() {
			releaseOnce.Do(func() { close(releaseRefresh) })
			cancel()
			warmer.wait()
		}()
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
			Encode: func(context.Context, []string) ([][]float32, error) {
				mu.Lock()
				expiry = time.Now().Add(time.Minute)
				mu.Unlock()
				return [][]float32{{1}}, nil
			},
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: "http://127.0.0.1:11434/v1"}}})
		_, err := query(ctx, []string{"first"})
		require.NoError(t, err)
		<-refreshStarted
		_, err = query(ctx, []string{"overlapping"})
		require.NoError(t, err)
		releaseOnce.Do(func() { close(releaseRefresh) })
		synctest.Wait()
		assert.GreaterOrEqual(t, probes.Load(), int32(4))

		_, err = query(ctx, []string{"later"})
		require.NoError(t, err)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.Greater(t, time.Until(expiry), 4*time.Minute)
	})
}

func TestDocumentEmbeddingsRecheckQueryModelRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var expiry time.Time
		var probes atomic.Int32
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/ps" {
				probes.Add(1)
				mu.Lock()
				current := expiry
				mu.Unlock()
				body := `{"models":[]}`
				if !current.IsZero() {
					body = fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, current.Format(time.RFC3339Nano))
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}
			var request map[string]string
			require.NoError(t, json.UnmarshalRead(r.Body, &request))
			mu.Lock()
			expiry = time.Now().Add(time.Minute)
			if request["keep_alive"] == "5m" {
				expiry = time.Now().Add(5 * time.Minute)
			}
			mu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()

		cfg := config.VectorEmbeddingsConfig{
			Model: "model-a", DefaultServer: "local",
			Servers: map[string]config.VectorEmbeddingsServerConfig{
				"local":  {Endpoint: "http://127.0.0.1:11434/v1"},
				"remote": {Endpoint: "https://embeddings.example/v1"},
			},
		}
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
			Encode: func(context.Context, []string) ([][]float32, error) {
				mu.Lock()
				expiry = time.Now().Add(time.Minute)
				mu.Unlock()
				return [][]float32{{1}}, nil
			},
		}, cfg)
		localEncode := func(context.Context, []string) ([][]float32, error) {
			mu.Lock()
			expiry = time.Now().Add(time.Minute)
			mu.Unlock()
			return [][]float32{{1}}, nil
		}
		remoteEncode := func(context.Context, []string) ([][]float32, error) {
			return [][]float32{{1}}, nil
		}
		encoders := warmer.wrapDocumentEncoders(vector.EncoderSet{
			Default: "local",
			ByName: map[string]vector.ManagedEncoder{
				"local":  {Encode: localEncode},
				"remote": {Encode: remoteEncode},
			},
		}, cfg)
		_, err := encoders.ByName["local"].Encode(ctx, []string{"before search"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Zero(t, probes.Load())

		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		initialProbes := probes.Load()
		require.EqualValues(t, 2, initialProbes)

		for range 2 { // message and recall managers share this encoder set
			_, err = encoders.ByName["local"].Encode(ctx, []string{"document"})
			require.NoError(t, err)
			synctest.Wait()
		}
		assert.EqualValues(t, 6, probes.Load())
		_, err = encoders.ByName["remote"].Encode(ctx, []string{"remote document"})
		require.NoError(t, err)
		synctest.Wait()
		assert.EqualValues(t, 6, probes.Load())
	})
}

func TestQueryKeepWarmAfterWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		warmer := newQueryWarmer(ctx)
		warmer.wait()
		query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Nil(t, warmer.scheduler)
	})
}

func TestQueryReturnsWhileKeepWarmIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		started := make(chan struct{})
		release := make(chan struct{})
		var startOnce sync.Once
		setWarmTransport(t, func(*http.Request) (*http.Response, error) {
			startOnce.Do(func() { close(started) })
			<-release
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[]}`)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() {
			close(release)
			cancel()
			warmer.wait()
		}()

		query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
		type result struct {
			vectors [][]float32
			err     error
		}
		done := make(chan result, 1)
		go func() {
			vectors, err := query(ctx, []string{"query"})
			done <- result{vectors: vectors, err: err}
		}()

		<-started
		synctest.Wait()
		select {
		case got := <-done:
			require.NoError(t, got.err)
			assert.Equal(t, [][]float32{{1}}, got.vectors)
		default:
			require.Fail(t, "query waited for the blocked warm check")
		}
	})
}

func TestQueryKeepWarmAfterLaterQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var expiry time.Time
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, expiry.Format(time.RFC3339Nano))
			if r.URL.Path == "/api/embed" {
				var request map[string]string
				require.NoError(t, json.UnmarshalRead(r.Body, &request))
				if request["keep_alive"] == "5m" {
					expiry = time.Now().Add(5 * time.Minute)
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
			Encode: func(context.Context, []string) ([][]float32, error) {
				mu.Lock()
				expiry = time.Now().Add(time.Minute)
				mu.Unlock()
				return [][]float32{{1}}, nil
			},
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: "http://127.0.0.1:11434/v1"}}})
		_, err := query(ctx, []string{"first"})
		require.NoError(t, err)
		synctest.Wait()
		// A queued check sees the five-minute override from the first refresh.
		// Keep the override until a later embedding proves the server default.
		require.NoError(t, warmer.run(ctx))
		synctest.Wait()
		_, err = query(ctx, []string{"second"})
		require.NoError(t, err)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.Greater(t, time.Until(expiry), 4*time.Minute)
	})
}

func TestQueryKeepWarmStopsQueryProbesOnLongRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var probes atomic.Int32
		var mode atomic.Int32 // 0: short, 1: failure, 2: long
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/ps" {
				probes.Add(1)
				if mode.Load() == 1 {
					return nil, context.DeadlineExceeded
				}
				duration := time.Minute
				if mode.Load() == 2 {
					duration = time.Hour
				}
				body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(duration).Format(time.RFC3339Nano))
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
		_, err := query(ctx, []string{"first"})
		require.NoError(t, err)
		synctest.Wait()
		assert.EqualValues(t, 2, probes.Load())
		mode.Store(1)
		_, err = query(ctx, []string{"failure"})
		require.NoError(t, err)
		synctest.Wait()
		mode.Store(2)
		_, err = query(ctx, []string{"long"})
		require.NoError(t, err)
		synctest.Wait()
		assert.EqualValues(t, 4, probes.Load())
		_, err = query(ctx, []string{"later"})
		require.NoError(t, err)
		synctest.Wait()
		assert.EqualValues(t, 4, probes.Load())
	})
}

func TestQueryKeepWarmDoesNotProbeEveryQuery(t *testing.T) {
	for _, duration := range []time.Duration{5 * time.Minute, time.Hour} {
		t.Run(duration.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var probes atomic.Int32
				setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
					probes.Add(1)
					body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(duration).Format(time.RFC3339Nano))
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})
				warmer := newQueryWarmer(ctx)
				defer func() { cancel(); warmer.wait() }()
				query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
				for range 3 {
					_, err := query(ctx, []string{"query"})
					require.NoError(t, err)
					synctest.Wait()
				}
				assert.EqualValues(t, 1, probes.Load())
			})
		})
	}
}

func TestQueryKeepWarmRetriesFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var mu sync.Mutex
		var probes int
		var posts []string
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			status, body := http.StatusOK, `{"models":[]}`
			if r.URL.Path == "/api/ps" {
				probes++
				switch probes {
				case 1:
					status = http.StatusNotFound
				case 2:
					body = `{"models":[`
				}
			} else {
				var request map[string]string
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					return nil, err
				}
				posts = append(posts, request["keep_alive"])
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		for range 2 {
			time.Sleep(queryKeepWarmInterval)
			synctest.Wait()
		}
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 4, probes)
		assert.Equal(t, []string{"", "5m"}, posts)
	})
}

func TestQueryKeepWarmLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var mu sync.Mutex
		var calls []string
		snapshot := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), calls...) }
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls = append(calls, r.URL.Host+r.URL.Path)
			mu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[]}`)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		makeQuery := func(endpoint string) func(context.Context, []string) ([][]float32, error) {
			return warmTestQuery(warmer, endpoint)
		}
		attempts := 0
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:1111/v1", nil },
			Encode: func(context.Context, []string) ([][]float32, error) {
				attempts++
				if attempts == 1 {
					return nil, context.Canceled
				}
				return [][]float32{{1}}, nil
			},
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: "http://127.0.0.1:1111/v1"}}})
		_, err := query(ctx, []string{"query"})
		require.ErrorIs(t, err, context.Canceled)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Empty(t, snapshot())
		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, []string{"127.0.0.1:1111/api/ps", "127.0.0.1:1111/api/embed", "127.0.0.1:1111/api/ps", "127.0.0.1:1111/api/embed"}, snapshot())
		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Len(t, snapshot(), 8)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 12)
		query = makeQuery("http://127.0.0.1:2222/v1")
		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		callsAfterRewire := snapshot()
		require.Len(t, callsAfterRewire, 20)
		assert.Equal(t, []string{"127.0.0.1:2222/api/ps", "127.0.0.1:2222/api/embed", "127.0.0.1:2222/api/ps", "127.0.0.1:2222/api/embed", "127.0.0.1:2222/api/ps", "127.0.0.1:2222/api/embed", "127.0.0.1:2222/api/ps", "127.0.0.1:2222/api/embed"}, callsAfterRewire[12:])
		cancel()
		synctest.Wait()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 20)
	})
}

func TestQueryKeepWarmPreservesLongRetentionAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var remaining time.Duration
		indefinite := true
		var posts []string
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			body := `{"models":[]}`
			if r.URL.Path == "/api/ps" && indefinite {
				body = `{"models":[{"name":"model-a","expires_at":"0001-01-01T00:00:00Z"}]}`
			} else if r.URL.Path == "/api/ps" && remaining > 0 {
				body = fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(remaining).Format(time.RFC3339Nano))
			} else if r.URL.Path == "/api/embed" {
				var request map[string]string
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					return nil, err
				}
				posts = append(posts, request["keep_alive"])
				if remaining > 0 && request["keep_alive"] == "" {
					remaining = time.Hour
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		mu.Lock()
		assert.Empty(t, posts)
		indefinite = false
		mu.Unlock()
		time.Sleep(queryKeepWarmInterval)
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

func TestQueryKeepWarmSkipsKitAndLocal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		server config.VectorEmbeddingsServerConfig
	}{
		{"kit", config.VectorEmbeddingsServerConfig{API: "kit"}},
		{"local", config.VectorEmbeddingsServerConfig{Local: true}},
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
						return [][]float32{{1}}, nil
					},
				}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": tc.server}})
				_, _ = query(ctx, []string{"query"})
				synctest.Wait()
				assert.Zero(t, calls.Load())
			})
		})
	}
}

func TestQueryKeepWarmAutomaticEndpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var probes atomic.Int32
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/ps" {
				probes.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[]}`)), Header: make(http.Header)}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})
		cfg := config.VectorEmbeddingsConfig{Model: "nomic-embed-text"}
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		endpoint := func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil }
		encode := func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil }
		query := warmer.wrap(vectorEncoder{Encode: encode, Endpoint: endpoint}, cfg)
		documents := warmer.wrapDocumentEncoders(vector.EncoderSet{
			Default: "automatic", ByName: map[string]vector.ManagedEncoder{
				"automatic": {Encode: encode, Endpoint: endpoint},
			},
		}, cfg)
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		require.EqualValues(t, 2, probes.Load())
		_, err = documents.ByName["automatic"].Encode(ctx, []string{"document"})
		require.NoError(t, err)
		synctest.Wait()
		assert.EqualValues(t, 4, probes.Load())
	})
}

func TestQueryKeepWarmDiscoversAutomaticServer(t *testing.T) {
	server := newEmbeddingsStubServer(t, 3)
	original := localEmbeddingEndpoint
	t.Cleanup(func() { localEmbeddingEndpoint = original })
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return server.URL + "/v1", nil }
	probes := make(chan struct{}, 2)
	setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
		probes <- struct{}{}
		body := fmt.Sprintf(`{"models":[{"name":"nomic-embed-text","expires_at":%q}]}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	cfg := config.VectorEmbeddingsConfig{Model: "nomic-embed-text", Dimension: 3}
	queryEncoder, err := newVectorQueryEncoder(cfg, "")
	require.NoError(t, err)
	documents, err := vectorDocumentEncoderSet(cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	warmer := newQueryWarmer(ctx)
	defer func() { cancel(); warmer.wait() }()
	query := warmer.wrap(queryEncoder, cfg)
	documents = warmer.wrapDocumentEncoders(documents, cfg)
	_, err = query(ctx, []string{"query"})
	require.NoError(t, err)
	select {
	case <-probes:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no warm request after query")
	}
	_, err = documents.ByName["automatic"].Encode(ctx, []string{"document"})
	require.NoError(t, err)
	select {
	case <-probes:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no warm request after document")
	}
}

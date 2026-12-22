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
	"go.kenn.io/kit/embedlocal"
)

func TestWarmOllamaRetention(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                              string
		expiry                                            time.Duration
		absent, indefinite, fresh, wantRefresh, wantShort bool
	}{
		{"fresh default", 5 * time.Minute, false, false, true, false, false},
		{"fresh short", time.Minute, false, false, true, false, true},
		{"fresh zero", 0, true, false, true, false, true},
		{"expired zero", 0, true, false, false, false, true},
		{"aged default", time.Minute, false, false, false, true, false},
		{"long", time.Hour, false, false, false, false, false},
		{"indefinite", 0, false, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ps":
					if tc.absent {
						_, _ = fmt.Fprint(w, `{"models":[]}`)
						return
					}
					expires := time.Now().Add(tc.expiry).Format(time.RFC3339Nano)
					if tc.indefinite {
						expires = "0001-01-01T00:00:00Z"
					}
					_, _ = fmt.Fprintf(w, `{"models":[{"name":"model-a:latest","expires_at":%q}]}`, expires)
				case "/api/embed":
					var body map[string]string
					assert.NoError(t, json.UnmarshalRead(r.Body, &body))
					assert.NotContains(t, body, "keep_alive")
					posts.Add(1)
				}
			}))
			t.Cleanup(server.Close)
			lastTouch := time.Now()
			if !tc.fresh {
				lastTouch = lastTouch.Add(-queryKeepWarmInterval)
			}
			check := warmOllama(t.Context(), server.URL+"/v1", "model-a", "", func() (time.Time, bool) { return lastTouch, true })
			assert.True(t, check.known)
			assert.False(t, check.notOllama)
			assert.Equal(t, tc.wantShort, check.short)
			assert.Equal(t, tc.wantRefresh, posts.Load() == 1)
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
		Encode: func(ctx context.Context, _ []string) ([][]float32, error) {
			observeEmbeddingTouch(ctx, endpoint, "model-a", time.Now())
			return [][]float32{{1}}, nil
		},
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: endpoint}}})
}

func TestQueryKeepWarmRespectsShortRetention(t *testing.T) {
	t.Parallel()
	for _, duration := range []time.Duration{0, time.Minute, 4*time.Minute + 30*time.Second, 5 * time.Minute} {
		t.Run(duration.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var posts atomic.Int32
				var expiry time.Time
				setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/embed" {
						posts.Add(1)
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
					}
					body := `{"models":[]}`
					if duration > 0 && time.Now().Before(expiry) {
						body = fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, expiry.Format(time.RFC3339Nano))
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})
				warmer := newQueryWarmer(ctx)
				defer func() { cancel(); warmer.wait() }()
				query := warmer.wrap(vectorEncoder{
					Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
					Encode: func(ctx context.Context, _ []string) ([][]float32, error) {
						observeEmbeddingTouch(ctx, "http://127.0.0.1:11434/v1", "model-a", time.Now())
						expiry = time.Now().Add(duration)
						return [][]float32{{1}}, nil
					},
				}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: "http://127.0.0.1:11434/v1"}}})
				_, err := query(ctx, []string{"query"})
				require.NoError(t, err)
				synctest.Wait()
				time.Sleep(queryKeepWarmInterval)
				synctest.Wait()
				if duration == 5*time.Minute {
					assert.EqualValues(t, 1, posts.Load())
				} else {
					assert.Zero(t, posts.Load())
				}
			})
		})
	}
}

func TestQueryKeepWarmAfterWait(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

func TestQueryKeepWarmDoesNotProbeEveryQuery(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
					status = http.StatusBadGateway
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
		assert.Equal(t, 3, probes)
		assert.Empty(t, posts)
	})
}

func TestQueryKeepWarmStopsForOtherServers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"json without models", http.StatusOK, `{"error":"Unexpected endpoint or method."}`},
		{"plain text", http.StatusOK, "Unexpected endpoint or method."},
		{"not found", http.StatusNotFound, "404 page not found\n"},
		{"unauthorized", http.StatusUnauthorized, `{"error":"unauthorized"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var mu sync.Mutex
				var calls []string
				snapshot := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), calls...) }
				setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					calls = append(calls, r.URL.Host+r.URL.Path)
					mu.Unlock()
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header)}, nil
				})
				warmer := newQueryWarmer(ctx)
				defer func() { cancel(); warmer.wait() }()
				endpoint := "http://127.0.0.1:1234/v1"
				query := warmer.wrap(vectorEncoder{
					Endpoint: func(context.Context) (string, error) { return endpoint, nil },
					Encode: func(ctx context.Context, _ []string) ([][]float32, error) {
						observeEmbeddingTouch(ctx, endpoint, "model-a", time.Now())
						return [][]float32{{1}}, nil
					},
				}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: endpoint}}})

				_, err := query(ctx, []string{"query"})
				require.NoError(t, err)
				synctest.Wait()
				for range 3 {
					time.Sleep(queryKeepWarmInterval)
					synctest.Wait()
				}
				_, err = query(ctx, []string{"query"})
				require.NoError(t, err)
				synctest.Wait()
				time.Sleep(queryKeepWarmInterval)
				synctest.Wait()
				assert.Equal(t, []string{"127.0.0.1:1234/api/ps"}, snapshot())

				endpoint = "http://127.0.0.1:11434/v1"
				_, err = query(ctx, []string{"query"})
				require.NoError(t, err)
				synctest.Wait()
				assert.Equal(t, []string{"127.0.0.1:1234/api/ps", "127.0.0.1:11434/api/ps"}, snapshot())
			})
		})
	}
}

func TestQueryKeepWarmStopsForOtherServerAfterTouchDuringProbe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		started, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		var probes atomic.Int32
		setWarmTransport(t, func(*http.Request) (*http.Response, error) {
			if probes.Add(1) == 1 {
				close(started)
				<-release
			}
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("404 page not found\n")), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { releaseOnce.Do(func() { close(release) }); cancel(); warmer.wait() }()
		query := warmTestQuery(warmer, "http://127.0.0.1:1234/v1")
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		<-started
		observeEmbeddingTouch(ctx, "http://127.0.0.1:1234/v1", "model-a", time.Now())
		releaseOnce.Do(func() { close(release) })
		synctest.Wait()
		for range 3 {
			time.Sleep(queryKeepWarmInterval)
			synctest.Wait()
		}
		assert.EqualValues(t, 1, probes.Load())
	})
}

func TestQueryKeepWarmLifecycle(t *testing.T) {
	t.Parallel()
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
			body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		makeQuery := func(endpoint string) func(context.Context, []string) ([][]float32, error) {
			return warmTestQuery(warmer, endpoint)
		}
		attempts := 0
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:1111/v1", nil },
			Encode: func(ctx context.Context, _ []string) ([][]float32, error) {
				attempts++
				if attempts == 1 {
					return nil, context.Canceled
				}
				observeEmbeddingTouch(ctx, "http://127.0.0.1:1111/v1", "model-a", time.Now())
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
		assert.Equal(t, []string{"127.0.0.1:1111/api/ps"}, snapshot())
		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		assert.Len(t, snapshot(), 1)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 2)
		query = makeQuery("http://127.0.0.1:2222/v1")
		_, err = query(ctx, []string{"query"})
		require.NoError(t, err)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		callsAfterRewire := snapshot()
		require.Len(t, callsAfterRewire, 4)
		assert.Equal(t, []string{"127.0.0.1:2222/api/ps", "127.0.0.1:2222/api/ps"}, callsAfterRewire[2:])
		cancel()
		synctest.Wait()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.Len(t, snapshot(), 4)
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
	warmOllama(t.Context(), "http://192.0.2.1:11434/v1", "model-a", "", func() (time.Time, bool) { return time.Now(), true })
	assert.Zero(t, calls.Load())
}

func TestQueryKeepWarmSkipsKitAndLocal(t *testing.T) {
	t.Parallel()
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

func TestQueryKeepWarmDiscoversAutomaticServer(t *testing.T) {
	server := newEmbeddingsStubServer(t, 3)
	original := localEmbeddingEndpoint
	t.Cleanup(func() { localEmbeddingEndpoint = original })
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return server.URL + "/v1", nil }
	probes := make(chan struct{}, 1)
	setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
		probes <- struct{}{}
		body := fmt.Sprintf(`{"models":[{"name":"nomic-embed-text","expires_at":%q}]}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	cfg := config.VectorEmbeddingsConfig{Model: "nomic-embed-text", Dimension: 3}
	queryEncoder, err := newVectorQueryEncoder(cfg, "")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	warmer := newQueryWarmer(ctx)
	defer func() { cancel(); warmer.wait() }()
	query := warmer.wrap(queryEncoder, cfg)
	_, err = query(ctx, []string{"query"})
	require.NoError(t, err)
	select {
	case <-probes:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no warm request after query")
	}
}

func TestQueryKeepWarmRetriesFailedInitialProbe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		retention   time.Duration
		wantRefresh int32
	}{
		{"default", 5 * time.Minute, 1},
		{"short", 4*time.Minute + 30*time.Second, 0},
		{"just short", 4*time.Minute + 49*time.Second, 0},
		{"threshold", 4*time.Minute + 50*time.Second, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var probes, posts atomic.Int32
				expiry := time.Now().Add(tc.retention)
				setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/embed" {
						posts.Add(1)
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
					}
					if probes.Add(1) == 1 {
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
					}
					body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, expiry.Format(time.RFC3339Nano))
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})
				warmer := newQueryWarmer(ctx)
				defer func() { cancel(); warmer.wait() }()
				query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
				_, err := query(ctx, []string{"query"})
				require.NoError(t, err)
				synctest.Wait()
				require.EqualValues(t, 1, probes.Load())
				time.Sleep(queryKeepWarmInterval)
				synctest.Wait()
				assert.EqualValues(t, 2, probes.Load())
				assert.Equal(t, tc.wantRefresh, posts.Load())
			})
		})
	}
}

func TestQueryKeepWarmPreservesLongRetention(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		expiry := time.Now().Add(time.Hour)
		var posts atomic.Int32
		var request map[string]string
		var decodeErr error
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/embed" {
				decodeErr = json.UnmarshalRead(r.Body, &request)
				posts.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
			}
			body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, expiry.Format(time.RFC3339Nano))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { cancel(); warmer.wait() }()
		query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		synctest.Wait()
		for range 13 {
			time.Sleep(queryKeepWarmInterval)
			synctest.Wait()
		}
		assert.Zero(t, posts.Load())
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		require.EqualValues(t, 1, posts.Load())
		require.NoError(t, decodeErr)
		assert.NotContains(t, request, "keep_alive")
	})
}

func TestQueryKeepWarmDelayedProbeUsesRetention(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		retention   time.Duration
		wantRefresh int32
	}{
		{"default", 5 * time.Minute, 1},
		{"short", 4*time.Minute + 30*time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				started, release := make(chan struct{}), make(chan struct{})
				var probes, posts atomic.Int32
				expiry := time.Now().Add(tc.retention)
				setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/embed" {
						posts.Add(1)
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
					}
					if probes.Add(1) == 1 {
						close(started)
						<-release
					}
					body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, expiry.Format(time.RFC3339Nano))
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})
				warmer := newQueryWarmer(ctx)
				defer func() { cancel(); warmer.wait() }()
				query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
				_, err := query(ctx, []string{"query"})
				require.NoError(t, err)
				<-started
				time.Sleep(20 * time.Second)
				close(release)
				synctest.Wait()
				time.Sleep(queryKeepWarmInterval)
				synctest.Wait()
				assert.Equal(t, tc.wantRefresh, posts.Load())
			})
		})
	}
}

func TestQueryKeepWarmUsesTouchDuringProbe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		started, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		var probes, posts atomic.Int32
		var expiryMu sync.Mutex
		expiry := time.Now().Add(time.Hour)
		setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/embed" {
				posts.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
			}
			switch probes.Add(1) {
			case 2:
				close(started)
				<-release
			}
			expiryMu.Lock()
			body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, expiry.Format(time.RFC3339Nano))
			expiryMu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})
		warmer := newQueryWarmer(ctx)
		defer func() { releaseOnce.Do(func() { close(release) }); cancel(); warmer.wait() }()
		query := warmTestQuery(warmer, "http://127.0.0.1:11434/v1")
		_, err := query(ctx, []string{"first"})
		require.NoError(t, err)
		synctest.Wait()
		time.Sleep(queryKeepWarmInterval)
		<-started
		observeEmbeddingTouch(ctx, "http://127.0.0.1:11434/v1", "model-a", time.Now())
		expiryMu.Lock()
		expiry = time.Now().Add(4*time.Minute + 30*time.Second)
		expiryMu.Unlock()
		releaseOnce.Do(func() { close(release) })
		synctest.Wait()
		assert.Zero(t, posts.Load())
		warmer.mu.Lock()
		assert.True(t, warmer.current.checked)
		assert.False(t, warmer.current.short)
		warmer.mu.Unlock()
		expiryMu.Lock()
		expiry = time.Now().Add(5 * time.Minute)
		expiryMu.Unlock()
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.EqualValues(t, 1, posts.Load())
	})
}

func TestQueryKeepWarmRecordsDocumentEmbedding(t *testing.T) {
	t.Parallel()
	server := newEmbeddingsStubServer(t, 3)
	cfg := config.VectorEmbeddingsConfig{Model: "model-a", Dimension: 3, Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: server.URL + "/v1", Timeout: "10s"}}}
	ctx, cancel := context.WithCancel(t.Context())
	warmer := newQueryWarmer(ctx)
	defer func() { cancel(); warmer.wait() }()
	identity, ok := warmIdentityFor(cfg, "")
	require.True(t, ok)
	before := time.Now().Add(-time.Minute)
	warmer.current = &warmQuery{identity: identity, armed: true, lastTouch: before}
	encode, err := newVectorDocumentEncoder(cfg, "")
	require.NoError(t, err)
	_, err = encode.Encode(ctx, []string{"document"})
	require.NoError(t, err)
	assert.True(t, warmer.current.lastTouch.After(before))
	touch := warmer.current.lastTouch
	recordEmbeddingTouch(identity.endpoint, "other-model", time.Now().Add(time.Minute))
	recordEmbeddingTouch("http://127.0.0.1:1/v1", identity.model, time.Now().Add(time.Minute))
	assert.Equal(t, touch, warmer.current.lastTouch)
	var posts atomic.Int32
	setWarmTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/embed" {
			posts.Add(1)
		}
		body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, touch.Add(4*time.Minute+30*time.Second).Format(time.RFC3339Nano))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	require.NoError(t, warmer.run(ctx))
	assert.True(t, warmer.current.short)
	assert.Zero(t, posts.Load())
}

func TestQueryKeepWarmRecordsSuccessfulRetry(t *testing.T) {
	for _, role := range []string{"query", "document"} {
		t.Run(role, func(t *testing.T) {
			var calls atomic.Int32
			firstFailure := make(chan time.Time, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					firstFailure <- time.Now()
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0,0]}]}`)
			}))
			defer server.Close()
			cfg := config.VectorEmbeddingsConfig{Model: "model-a", Dimension: 3, Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: server.URL + "/v1", Timeout: "10s", MaxRetries: 2}}}
			ctx, cancel := context.WithCancel(t.Context())
			warmer := newQueryWarmer(ctx)
			defer func() { cancel(); warmer.wait() }()
			setWarmTransport(t, func(*http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})
			var encode func(context.Context, []string) ([][]float32, error)
			if role == "query" {
				enc, err := newVectorQueryEncoder(cfg, "")
				require.NoError(t, err)
				encode = warmer.wrap(enc, cfg)
			} else {
				identity, ok := warmIdentityFor(cfg, "")
				require.True(t, ok)
				warmer.current = &warmQuery{identity: identity, armed: true}
				document, err := newVectorDocumentEncoder(cfg, "")
				require.NoError(t, err)
				encode = document.Encode
			}
			_, err := encode(ctx, []string{"text"})
			require.NoError(t, err)
			boundary := <-firstFailure
			warmer.mu.Lock()
			touch := warmer.current.lastTouch
			warmer.mu.Unlock()
			assert.EqualValues(t, 2, calls.Load())
			assert.True(t, touch.After(boundary))
		})
	}
}

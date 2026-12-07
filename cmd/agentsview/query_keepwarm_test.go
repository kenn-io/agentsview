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
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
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

type warmTestTransport func(*http.Request) (*http.Response, error)

func (f warmTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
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

func TestQueryKeepWarmWaitsForQueryRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		original := ollamaWarmClient
		t.Cleanup(func() { ollamaWarmClient = original })
		var requests atomic.Int32
		ollamaWarmClient = &http.Client{Transport: warmTestTransport(func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			body := fmt.Sprintf(`{"models":[{"name":"model-a","expires_at":%q}]}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		})}
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		warmer := &queryWarmer{ctx: ctx}
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:11434/v1", nil },
			Encode: func(context.Context, []string) ([][]float32, error) {
				if calls.Add(1) == 2 {
					close(started)
					<-release
				}
				return [][]float32{{1}}, nil
			},
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
		_, err := query(ctx, []string{"first"})
		require.NoError(t, err)
		synctest.Wait()
		assert.EqualValues(t, 1, requests.Load())
		go func() { defer close(done); _, _ = query(ctx, []string{"recovery"}) }()
		<-started
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.EqualValues(t, 1, requests.Load())
		close(release)
		<-done
		synctest.Wait()
		assert.EqualValues(t, 2, requests.Load())
	})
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

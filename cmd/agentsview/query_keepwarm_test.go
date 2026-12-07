package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestWarmOllama(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expires time.Duration
		want    bool
	}{
		{"short retention", 90 * time.Second, true},
		{"long retention", 24 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var embeds atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ps":
					fmt.Fprintf(w, `{"models":[{"name":"model-a:latest","expires_at":%q}]}`, time.Now().Add(tc.expires).Format(time.RFC3339Nano))
				case "/api/embed":
					embeds.Add(1)
					var body map[string]string
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, map[string]string{"model": "model-a", "input": "", "keep_alive": "5m"}, body)
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
				}
			}))
			t.Cleanup(server.Close)
			assert.True(t, warmOllama(t.Context(), server.URL+"/v1", "model-a", ""))
			if tc.want {
				assert.EqualValues(t, 1, embeds.Load())
			} else {
				assert.Zero(t, embeds.Load())
			}
		})
	}
}

func TestQueryKeepWarmAfterSearch(t *testing.T) {
	requests := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			fmt.Fprint(w, `{"models":[]}`)
		case "/api/embed":
			requests <- struct{}{}
		}
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(t.Context())
	warmer := &queryWarmer{ctx: ctx}
	t.Cleanup(func() { cancel(); warmer.wg.Wait() })
	query := warmer.wrap(vectorEncoder{
		Endpoint: func(context.Context) (string, error) { return server.URL + "/v1", nil },
		Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {Endpoint: server.URL + "/v1"}}})
	_, err := query(ctx, []string{"query"})
	require.NoError(t, err)
	select {
	case <-requests:
	case <-time.After(5 * time.Second):
		t.Fatal("no keep-alive after successful query")
	}
	cancel()
	warmer.wg.Wait()
}

func TestWarmOllamaExcludesOtherEndpoints(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.NotFound(w, nil)
	}))
	t.Cleanup(server.Close)
	assert.False(t, warmOllama(t.Context(), server.URL+"/v1", "model-a", ""))
	assert.False(t, warmOllama(t.Context(), "http://192.0.2.1:11434/v1", "model-a", ""))
	assert.EqualValues(t, 1, requests.Load())
}

func TestQueryKeepWarmFailedSearch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	warmer := &queryWarmer{ctx: ctx}
	var endpointCalls atomic.Int32
	query := warmer.wrap(vectorEncoder{
		Endpoint: func(context.Context) (string, error) {
			endpointCalls.Add(1)
			return "http://localhost:11434/v1", nil
		},
		Encode: func(context.Context, []string) ([][]float32, error) { return nil, errors.New("unavailable") },
	}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": {}}})
	_, err := query(ctx, []string{"query"})
	require.Error(t, err)
	cancel()
	warmer.wg.Wait()
	assert.Zero(t, endpointCalls.Load())
}

func TestQueryKeepWarmSkipsKitServer(t *testing.T) {
	for _, server := range []config.VectorEmbeddingsServerConfig{{Local: true}, {API: "kit"}} {
		ctx, cancel := context.WithCancel(t.Context())
		warmer := &queryWarmer{ctx: ctx}
		var endpointCalls atomic.Int32
		query := warmer.wrap(vectorEncoder{
			Endpoint: func(context.Context) (string, error) { endpointCalls.Add(1); return "", nil },
			Encode:   func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil },
		}, config.VectorEmbeddingsConfig{Model: "model-a", Servers: map[string]config.VectorEmbeddingsServerConfig{"local": server}})
		_, err := query(ctx, []string{"query"})
		require.NoError(t, err)
		cancel()
		warmer.wg.Wait()
		assert.Zero(t, endpointCalls.Load())
	}
}

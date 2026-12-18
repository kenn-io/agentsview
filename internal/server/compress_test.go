package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGzipMiddlewareCompressesAPIResponse(t *testing.T) {
	body := strings.Repeat(`{"sessions":[{"id":"s"}]}`, 80)
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(body))
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sessions/sidebar-index", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
	assert.Contains(t, resp.Header.Values("Vary"), "Accept-Encoding")

	gr, err := gzip.NewReader(resp.Body)
	require.NoError(t, err)
	defer gr.Close()
	got, err := io.ReadAll(gr)
	require.NoError(t, err)
	require.Equal(t, body, string(got))
}

func TestGzipMiddlewareCompressesMultiWriteAPIResponse(t *testing.T) {
	first := strings.Repeat(`{"sessions":[{"id":"s"}]}`, 80)
	second := strings.Repeat(`{"sessions":[{"id":"t"}]}`, 80)
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(first))
		_, _ = w.Write([]byte(second))
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sessions/sidebar-index", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	defer resp.Body.Close()
	require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))

	gr, err := gzip.NewReader(resp.Body)
	require.NoError(t, err)
	defer gr.Close()
	got, err := io.ReadAll(gr)
	require.NoError(t, err)
	require.Equal(t, first+second, string(got))
}

func TestGzipMiddlewareSkipsEventStreams(t *testing.T) {
	body := strings.Repeat("event: message\ndata: {}\n\n", 80)
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/events", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	defer resp.Body.Close()
	require.Empty(t, resp.Header.Get("Content-Encoding"))
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(got))
}

func TestGzipMiddlewareKeepsFlushedEventStreamPlain(t *testing.T) {
	body := strings.Repeat("event: progress\ndata: {}\n\n", 80)
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte(body))
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sync", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	defer resp.Body.Close()
	require.Empty(t, resp.Header.Get("Content-Encoding"))
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(got))
}

func TestGzipMiddlewareLeavesSmallAPIResponsePlain(t *testing.T) {
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("ok"))
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Empty(t, resp.Header.Get("Content-Encoding"))
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "ok", string(got))
}

func TestGzipMiddlewareHonorsQValuesAndRepeatedHeaders(t *testing.T) {
	body := strings.Repeat(`{"sessions":[{"id":"s"}]}`, 80)
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))

	tests := []struct {
		name           string
		acceptEncoding []string
		accept         []string
		wantGzip       bool
	}{
		{
			name:           "gzip q=0 disables compression",
			acceptEncoding: []string{"gzip;q=0"},
			wantGzip:       false,
		},
		{
			name:           "gzip q=0.000 with other encoding disables compression",
			acceptEncoding: []string{"br, gzip; q=0.000"},
			wantGzip:       false,
		},
		{
			name:           "gzip invalid q-value is rejected",
			acceptEncoding: []string{"gzip;q=NaN"},
			wantGzip:       false,
		},
		{
			name:           "gzip positive q-value enables compression",
			acceptEncoding: []string{"br, gzip;q=0.5"},
			wantGzip:       true,
		},
		{
			name:           "repeated Accept-Encoding header lines are checked",
			acceptEncoding: []string{"br", "gzip"},
			wantGzip:       true,
		},
		{
			name:           "repeated Accept-Encoding with explicit q=0 disables compression",
			acceptEncoding: []string{"gzip", "gzip;q=0"},
			wantGzip:       false,
		},
		{
			name:           "repeated Accept header with text/event-stream disables compression",
			acceptEncoding: []string{"gzip"},
			accept:         []string{"application/json", "text/event-stream"},
			wantGzip:       false,
		},
		{
			name:           "Accept text/event-stream with q=0 still allows compression",
			acceptEncoding: []string{"gzip"},
			accept:         []string{"text/event-stream;q=0, application/json"},
			wantGzip:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sessions/sidebar-index", nil)
			for _, v := range tt.acceptEncoding {
				req.Header.Add("Accept-Encoding", v)
			}
			for _, v := range tt.accept {
				req.Header.Add("Accept", v)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			resp := w.Result()
			defer resp.Body.Close()
			if tt.wantGzip {
				require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
			} else {
				require.Empty(t, resp.Header.Get("Content-Encoding"))
			}
		})
	}
}

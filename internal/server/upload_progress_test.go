package server

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGzipResponseWriterPassesInformational(t *testing.T) {
	body := strings.Repeat("content", 100)
	server := httptest.NewServer(gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusProcessing)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	})))
	defer server.Close()
	var statuses []int
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		statuses = append(statuses, code)
		return nil
	}}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, server.URL+"/api/test", nil)
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer remote-token")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, []int{http.StatusProcessing}, statuses)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
	reader, err := gzip.NewReader(resp.Body)
	require.NoError(t, err)
	defer reader.Close()
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
}

func TestRemoteSyncSlowUploadSurvivesProductionReadTimeout(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("exercises the production read timeout")
	}
	for _, path := range []string{"/api/v1/remote-sync/manifest", "/api/v1/remote-sync/archive"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			_, handler, _ := newRemoteSyncServer(t)
			server := httptest.NewUnstartedServer(handler)
			server.Config.ReadTimeout = defaultHTTPReadTimeout
			server.Start()
			defer server.Close()
			reader, writer := io.Pipe()
			defer reader.Close()
			go func() {
				defer writer.Close()
				for range 13 {
					if _, err := writer.Write([]byte(" ")); err != nil {
						return
					}
					select {
					case <-time.After(time.Second):
					case <-t.Context().Done():
						return
					}
				}
				_, _ = writer.Write([]byte("{}"))
			}()
			var statuses atomic.Int32
			trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
				if code == http.StatusProcessing {
					statuses.Add(1)
				}
				return nil
			}}
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodPost, server.URL+path, reader)
			require.NoError(t, err)
			req.Header.Set("X-AgentsView-Remote-Sync-Progress-Interval", "20")
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set("Authorization", "Bearer remote-token")
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.GreaterOrEqual(t, statuses.Load(), int32(3))
		})
	}
}

func TestRemoteSyncStalledUploadEndsAtIdle(t *testing.T) {
	srv, handler, _ := newRemoteSyncServer(t)
	srv.remoteSyncBodyIdle = 400 * time.Millisecond
	server := httptest.NewServer(handler)
	defer server.Close()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	go func() { _, _ = writer.Write([]byte("{")) }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/remote-sync/archive", reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer remote-token")
	req.Header.Set("X-AgentsView-Remote-Sync-Progress-Interval", "20")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.NoError(t, ctx.Err())
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

type bytesWithEOF struct{ data []byte }

func (r *bytesWithEOF) Read(p []byte) (int, error) {
	return copy(p, r.data), io.EOF
}

func TestRemoteSyncNoRearmAtEOF(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		body := remoteSyncProgressBody{Reader: &bytesWithEOF{data: []byte("x")}, w: w, idle: 200 * time.Millisecond}
		_, _ = io.ReadAll(&body)
		time.Sleep(500 * time.Millisecond) //nolint:kennlint // sleeptest: wait past the idle deadline after EOF
		if r.Context().Err() == nil {
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader("x"))
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "ok", string(got))
}

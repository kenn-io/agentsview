package server

import (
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

func TestRemoteSyncUploadProgress(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		slow bool
	}{
		{name: "slow manifest", path: "/api/v1/remote-sync/manifest", slow: true},
		{name: "stalled manifest", path: "/api/v1/remote-sync/manifest"},
		{name: "stalled archive", path: "/api/v1/remote-sync/archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.slow && testing.Short() {
				t.Skip("exercises the production read timeout")
			}
			srv, handler, _ := newRemoteSyncServer(t)
			srv.remoteSyncBodyIdle = 400 * time.Millisecond
			if tc.slow {
				srv.remoteSyncBodyIdle = 5 * time.Second
			}
			server := httptest.NewUnstartedServer(handler)
			server.Config.ReadTimeout = defaultHTTPReadTimeout
			server.Start()
			defer server.Close()
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			go func() {
				if !tc.slow {
					_, _ = writer.Write([]byte("{"))
					return
				}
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
			ctx, cancel := context.WithTimeout(httptrace.WithClientTrace(t.Context(), trace), 20*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+tc.path, reader)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer remote-token")
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.NoError(t, ctx.Err())
			if tc.slow {
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.GreaterOrEqual(t, statuses.Load(), int32(3))
			} else {
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			}
		})
	}
	t.Run("EOF", func(t *testing.T) {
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
	})
}

type bytesWithEOF struct{ data []byte }

func (r *bytesWithEOF) Read(p []byte) (int, error) {
	return copy(p, r.data), io.EOF
}

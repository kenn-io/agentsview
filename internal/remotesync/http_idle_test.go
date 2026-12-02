package remotesync

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testHTTPIdle = 400 * time.Millisecond

func TestHTTPSourceIdleTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		body bool
	}{{name: "headers"}, {name: "body", body: true}} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.body {
					_, _ = w.Write([]byte("part"))
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			t.Cleanup(server.Close)
			source := HTTPSource{URL: server.URL, Client: newHTTPClient(testHTTPIdle)} //nolint:kennlint // deadlinetest: the server stalls the response
			var err error
			if tc.body {
				var stream *ArchiveStream
				stream, err = source.Archive(t.Context(), ArchiveRequest{})
				require.NoError(t, err)
				_, err = io.ReadAll(stream.Body)
				assert.NoError(t, stream.Body.Close())
			} else {
				_, err = source.Targets(t.Context())
			}
			require.Error(t, err)
			var netErr net.Error
			require.ErrorAs(t, err, &netErr)
			assert.True(t, netErr.Timeout())
		})
	}
	t.Run("progress", func(t *testing.T) {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if !assert.NoError(t, err) {
				return
			}
			defer conn.Close()
			for _, b := range []byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\ntest") {
				if _, err := rw.Write([]byte{b}); err != nil {
					return
				}
				if err := rw.Flush(); err != nil {
					return
				}
				time.Sleep(testHTTPIdle / 4)
			}
		}))
		server.EnableHTTP2 = true
		server.StartTLS()
		t.Cleanup(server.Close)
		client := newHTTPClient(testHTTPIdle)                                                              //nolint:kennlint // deadlinetest: progress keeps the response read alive
		client.Transport.(idleTransport).transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // httptest certificate
		resp, err := client.Get(server.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, 1, resp.ProtoMajor)
		buf := make([]byte, 1)
		_, err = io.ReadFull(resp.Body, buf)
		require.NoError(t, err)
		time.Sleep(testHTTPIdle + testHTTPIdle/4)
		rest, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "test", string(append(buf, rest...)))
	})
	t.Run("pooled connection", func(t *testing.T) {
		var requests atomic.Int32
		var connections atomic.Int32
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) == 2 {
				time.Sleep(testHTTPIdle / 2)
			}
			_, _ = io.WriteString(w, "ok")
		}))
		server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		}
		server.Start()
		t.Cleanup(server.Close)
		client := newHTTPClient(testHTTPIdle) //nolint:kennlint // deadlinetest: a pooled connection waits before its next response
		for i := range 2 {
			if i == 1 {
				time.Sleep(testHTTPIdle * 3 / 4)
			}
			resp, err := client.Get(server.URL)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
		}
		assert.EqualValues(t, 1, connections.Load())
	})
}

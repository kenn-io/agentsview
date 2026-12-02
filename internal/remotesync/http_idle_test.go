package remotesync

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testHTTPIdle = 400 * time.Millisecond

func idleTestGet(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func TestHTTPSourceIdleTimeout(t *testing.T) {
	newHTTP2Server := func(t *testing.T, handler http.Handler) (*httptest.Server, *http.Client) {
		t.Helper()
		server := httptest.NewUnstartedServer(handler)
		server.EnableHTTP2 = true
		server.StartTLS()
		t.Cleanup(server.Close)
		client := newHTTPClient(testHTTPIdle)
		client.Transport.(idleTransport).transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // httptest certificate
		return server, client
	}
	t.Run("partial headers", func(t *testing.T) {
		done := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if !assert.NoError(t, err) {
				return
			}
			defer conn.Close()
			_, err = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/")
			if !assert.NoError(t, err) || !assert.NoError(t, rw.Flush()) {
				return
			}
			<-done
		}))
		t.Cleanup(server.Close)
		defer close(done)
		source := HTTPSource{URL: server.URL, Client: newHTTPClient(testHTTPIdle)}
		_, err := source.Targets(t.Context())
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		assert.True(t, netErr.Timeout())
		assert.True(t, IsHostUnavailable(err))
	})
	t.Run("default client timeout", func(t *testing.T) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer listener.Close()
		transport := defaultHTTPClient.Transport.(idleTransport).transport
		conn, err := transport.DialContext(t.Context(), "tcp", listener.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		idleConn, ok := conn.(*idleConn)
		require.True(t, ok)
		assert.Equal(t, httpIdleTimeout, idleConn.idle)
	})
	t.Run("HTTP/2 only", func(t *testing.T) {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		server.EnableHTTP2 = true
		server.TLS = &tls.Config{NextProtos: []string{"h2"}}
		server.StartTLS()
		t.Cleanup(server.Close)
		client := newHTTPClient(testHTTPIdle)
		client.Transport.(idleTransport).transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // httptest certificate
		resp, err := idleTestGet(t.Context(), client, server.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 2, resp.ProtoMajor)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "ok", string(body))
	})
	t.Run("retry error", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				_, _ = io.WriteString(w, "ok")
				return
			}
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		client := newHTTPClient(testHTTPIdle)
		transport := client.Transport.(idleTransport).transport
		dial := transport.DialContext
		retryErr := errors.New("retry dial failed")
		var dials atomic.Int32
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if dials.Add(1) > 1 {
				return nil, retryErr
			}
			return dial(ctx, network, address)
		}
		resp, err := idleTestGet(t.Context(), client, server.URL)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		resp, err = idleTestGet(t.Context(), client, server.URL)
		if resp != nil {
			defer resp.Body.Close()
		}
		require.ErrorIs(t, err, retryErr)
		assert.EqualValues(t, 2, dials.Load())
	})
	t.Run("body", func(t *testing.T) {
		server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("part"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		source := HTTPSource{URL: server.URL, Client: newHTTPClient(testHTTPIdle)}
		stream, err := source.Archive(t.Context(), ArchiveRequest{})
		require.NoError(t, err)
		_, err = io.ReadAll(stream.Body)
		require.NoError(t, stream.Body.Close())
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		assert.True(t, netErr.Timeout())
	})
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
				time.Sleep(testHTTPIdle / 4) //nolint:kennlint // sleeptest: space response bytes to test progress before the idle deadline
			}
		}))
		server.StartTLS()
		t.Cleanup(server.Close)
		client := newHTTPClient(testHTTPIdle)
		client.Transport.(idleTransport).transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // httptest certificate
		resp, err := idleTestGet(t.Context(), client, server.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, 1, resp.ProtoMajor)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "test", string(body))
	})
	t.Run("pooled connection", func(t *testing.T) {
		var requests atomic.Int32
		var connections atomic.Int32
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) == 2 {
				time.Sleep(testHTTPIdle / 2) //nolint:kennlint // sleeptest: delay the second response to exercise the renewed deadline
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
		client := newHTTPClient(testHTTPIdle)
		for i := range 2 {
			if i == 1 {
				time.Sleep(testHTTPIdle * 3 / 4) //nolint:kennlint // sleeptest: leave the pooled connection idle before reusing it
			}
			resp, err := idleTestGet(t.Context(), client, server.URL)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
		}
		assert.EqualValues(t, 1, connections.Load())
	})

	t.Run("HTTP/2 concurrent progress", func(t *testing.T) {
		started := make(chan struct{})
		server, client := newHTTP2Server(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/silent" {
				close(started)
				<-r.Context().Done()
				return
			}
			for range 8 {
				_, _ = w.Write([]byte("x"))
				w.(http.Flusher).Flush()
				time.Sleep(testHTTPIdle / 4) //nolint:kennlint // sleeptest: keep one HTTP/2 stream active while the other times out
			}
		}))
		result := make(chan error, 1)
		go func() {
			resp, err := idleTestGet(t.Context(), client, server.URL+"/silent")
			if err == nil {
				_ = resp.Body.Close()
			}
			result <- err
		}()
		<-started
		resp, err := idleTestGet(t.Context(), client, server.URL+"/busy")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 2, resp.ProtoMajor)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		err = <-result
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout())
	})

	t.Run("HTTP/2 between reads", func(t *testing.T) {
		resume := make(chan struct{})
		frameSent := make(chan struct{})
		resumed := false
		defer func() {
			if !resumed {
				close(resume)
			}
		}()
		server, client := newHTTP2Server(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("a"))
			w.(http.Flusher).Flush()
			<-resume
			_, _ = w.Write([]byte("b"))
			w.(http.Flusher).Flush()
			close(frameSent)
			<-r.Context().Done()
		}))
		resp, err := idleTestGet(t.Context(), client, server.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 2, resp.ProtoMajor)
		first := make([]byte, 1)
		_, err = io.ReadFull(resp.Body, first)
		require.NoError(t, err)
		close(resume)
		resumed = true
		<-frameSent
		time.Sleep(2 * testHTTPIdle) //nolint:kennlint // sleeptest: verify time between reads does not count as an idle read
		second := make([]byte, 1)
		_, err = io.ReadFull(resp.Body, second)
		require.NoError(t, err)
		require.Equal(t, "ab", string(first)+string(second))
		_, err = io.ReadAll(resp.Body)
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout())
	})

	t.Run("error body", func(t *testing.T) {
		server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		source := HTTPSource{URL: server.URL, Client: newHTTPClient(testHTTPIdle)}
		_, err := source.Archive(t.Context(), ArchiveRequest{})
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		assert.True(t, netErr.Timeout())
		var statusErr *StatusError
		assert.NotErrorAs(t, err, &statusErr)
	})
	t.Run("slow upload", func(t *testing.T) {
		srv := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
		defer srv.Close()
		idle := 100 * time.Millisecond
		client := newHTTPClient(idle)
		client.Transport.(idleTransport).transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &idleConn{Conn: slowUploadConn{c}, idle: idle}, nil
		}
		files := make([]string, 30000)
		for i := range files {
			files[i] = fmt.Sprintf("/session/%05d/", i) + strings.Repeat("a", 95)
		}
		source := HTTPSource{URL: srv.URL, Client: client}
		start := time.Now()
		_, err := source.Archive(t.Context(), ArchiveRequest{DeltaFiles: files})
		elapsed := time.Since(start)
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout(), "%v", err)
		assert.True(t, IsHostUnavailable(err))
		require.Less(t, elapsed, time.Second, "silent remote retained the request for %s", elapsed)
	})
}

type slowUploadConn struct{ net.Conn }

func (c slowUploadConn) Write(p []byte) (int, error) {
	time.Sleep(25 * time.Millisecond) //nolint:kennlint // sleeptest: slow the upload while the response stays silent
	return c.Conn.Write(p)
}

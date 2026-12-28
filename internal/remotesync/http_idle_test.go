package remotesync

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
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
	t.Parallel()
	newTLSServer := func(t *testing.T, handler http.Handler, http2 bool) (*httptest.Server, *http.Client) {
		t.Helper()
		server := httptest.NewUnstartedServer(handler)
		server.EnableHTTP2 = http2
		server.StartTLS()
		t.Cleanup(server.Close)
		client := newHTTPClient(testHTTPIdle)
		client.Transport.(idleTransport).transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // httptest certificate
		return server, client
	}
	t.Run("partial headers", func(t *testing.T) {
		t.Parallel()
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
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := source.Targets(ctx)
		require.NoError(t, ctx.Err())
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		assert.True(t, netErr.Timeout())
	})
	t.Run("default client timeout", func(t *testing.T) {
		t.Parallel()
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer listener.Close()
		transport := defaultHTTPClient.Transport.(idleTransport).transport
		conn, err := transport.DialContext(t.Context(), "tcp", listener.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		idleConn, ok := conn.(*idleConn)
		require.True(t, ok)
		assert.Equal(t, 3*time.Minute, idleConn.idle)
		assert.Same(t, defaultHTTPClient, (HTTPSource{}).client())
	})
	t.Run("progress", func(t *testing.T) {
		t.Parallel()
		server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if !assert.NoError(t, err) {
				return
			}
			defer conn.Close()
			// Together the pauses outlast the idle deadline, but no single one does.
			for part := range slices.Chunk([]byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\ntest"), 6) {
				if _, err := rw.Write(part); err != nil {
					return
				}
				if err := rw.Flush(); err != nil {
					return
				}
				time.Sleep(testHTTPIdle / 4) //nolint:kennlint // sleeptest: space response bytes to test progress before the idle deadline
			}
		}), false)
		resp, err := idleTestGet(t.Context(), client, server.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, 1, resp.ProtoMajor)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "test", string(body))
	})
	t.Run("pooled connection", func(t *testing.T) {
		t.Parallel()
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
		t.Parallel()
		started := make(chan struct{})
		server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/silent" {
				close(started)
				<-r.Context().Done()
				return
			}
			for {
				if _, err := w.Write([]byte("x")); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(testHTTPIdle / 4): //nolint:kennlint // deadlinetest: keep the busy stream active during the silent timeout
				}
			}
		}), true)
		result := make(chan error, 1)
		go func() {
			resp, err := idleTestGet(t.Context(), client, server.URL+"/silent")
			if err == nil {
				_ = resp.Body.Close()
			}
			result <- err
		}()
		<-started
		resp, err := idleTestGet(t.Context(), client, server.URL+"/busy") //nolint:bodyclose // Closed below before waiting for the drain goroutine.
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 2, resp.ProtoMajor)
		drained := make(chan error, 1)
		go func() { _, err := io.Copy(io.Discard, resp.Body); drained <- err }()
		select {
		case err = <-result:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "silent request did not time out while the busy stream continued")
		}
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout())
		select {
		case err := <-drained:
			require.FailNowf(t, "busy stream ended before the silent request", "%v", err)
		default:
		}
		require.NoError(t, resp.Body.Close())
		<-drained
	})

	t.Run("HTTP/2 between reads", func(t *testing.T) {
		t.Parallel()
		resume := make(chan struct{})
		frameSent := make(chan struct{})
		resumed := false
		defer func() {
			if !resumed {
				close(resume)
			}
		}()
		server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("a"))
			w.(http.Flusher).Flush()
			<-resume
			_, _ = w.Write([]byte("b"))
			w.(http.Flusher).Flush()
			close(frameSent)
			<-r.Context().Done()
		}), true)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		resp, err := idleTestGet(ctx, client, server.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 2, resp.ProtoMajor)
		first := make([]byte, 1)
		_, err = io.ReadFull(resp.Body, first)
		require.NoError(t, err)
		time.Sleep(2 * testHTTPIdle) //nolint:kennlint // sleeptest: verify time between reads does not count as an idle read
		close(resume)
		resumed = true
		<-frameSent
		second := make([]byte, 1)
		_, err = io.ReadFull(resp.Body, second)
		require.NoError(t, err)
		require.Equal(t, "ab", string(first)+string(second))
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, ctx.Err())
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout())
	})

	t.Run("error body", func(t *testing.T) {
		t.Parallel()
		server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		source := HTTPSource{URL: server.URL, Client: newHTTPClient(testHTTPIdle)}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := source.Archive(ctx, ArchiveRequest{})
		require.NoError(t, ctx.Err())
		var statusErr *StatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusUnauthorized, statusErr.Code)
		assert.Contains(t, statusErr.Detail, "partial")
	})
	t.Run("slow upload", func(t *testing.T) {
		t.Parallel()
		srv := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
		defer srv.Close()
		client := newHTTPClient(testHTTPIdle / 4)
		upload := &slowUploadConn{}
		dial := client.Transport.(idleTransport).transport.DialContext
		client.Transport.(idleTransport).transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			conn := c.(*idleConn)
			upload.Conn = conn.Conn
			conn.Conn = upload
			return conn, nil
		}
		files := make([]string, 40)
		for i := range files {
			files[i] = fmt.Sprintf("/session/%05d/", i) + strings.Repeat("a", 95)
		}
		source := HTTPSource{URL: srv.URL, Client: client}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := source.Archive(ctx, ArchiveRequest{DeltaFiles: files})
		require.NoError(t, ctx.Err())
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout(), "%v", err)
		assert.True(t, upload.cutOff.Load(), "upload finished before the silent remote timed out")
	})
}

// slowUploadConn dribbles writes out in small pieces so an upload outlasts
// the idle timeout while the remote stays silent.
type slowUploadConn struct {
	net.Conn
	cutOff atomic.Bool
}

func (c *slowUploadConn) Write(p []byte) (int, error) {
	const piece = 32
	written := 0
	for written < len(p) {
		end := min(written+piece, len(p))
		n, err := c.Conn.Write(p[written:end])
		written += n
		if err != nil {
			c.cutOff.Store(true)
			return written, err
		}
		time.Sleep(5 * time.Millisecond) //nolint:kennlint // sleeptest: stretch the upload past the idle timeout while the response stays silent
	}
	return written, nil
}

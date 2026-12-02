package remotesync

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

const testHTTPIdle = 400 * time.Millisecond

func TestRemoteSyncSilentReleasesLocalSync(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "remote.jsonl", time.Now(), "remote session")
	started := make(chan struct{})
	var attempts atomic.Int32
	remote.serveArchive = func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			_, _ = w.Write([]byte("partial archive"))
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			return
		}
		assert.NoError(t, WriteArchive(r.Context(), w, remote.targets))
	}
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	hs.Source = HTTPSource{URL: remote.ts.URL, Client: newHTTPClient(testHTTPIdle)} //nolint:kennlint // deadlinetest: the remote stalls the archive read
	localRoot := t.TempDir()
	localDir := filepath.Join(localRoot, "project")
	require.NoError(t, os.MkdirAll(localDir, 0o755))
	localPath := filepath.Join(localDir, "local.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte(`{"type":"user","message":{"role":"user","content":"local session"},"sessionId":"local","timestamp":"2026-01-01T00:00:00Z"}`+"\n"), 0o644))
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {localRoot}}})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*testHTTPIdle)
	defer cancel()
	start := time.Now()
	remoteDone := make(chan error, 1)
	go func() { remoteDone <- engine.RunExclusive(func() error { _, err := hs.Run(ctx); return err }) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("remote archive did not start before the deadline")
	}
	localDone := make(chan error, 1)
	go func() { localDone <- engine.SyncPathsContext(ctx, []string{localPath}) }()
	var err error
	select {
	case err = <-remoteDone:
		require.NoError(t, ctx.Err())
		assert.Less(t, time.Since(start), 5*testHTTPIdle)
	case <-ctx.Done():
		t.Fatal("remote sync did not finish before the deadline")
	}
	require.Error(t, err)
	assert.True(t, IsHostUnavailable(err))
	select {
	case err = <-localDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("local sync did not finish before the deadline")
	}
	result, err := database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "local session", Limit: 10, IncludeOneShot: true})
	require.NoError(t, err)
	require.Len(t, result.Matches, 1)
	entries, err := os.ReadDir(filepath.Dir(MirrorDir(dataDir, hs.Host)))
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), "agentsview-http-archive-")
	}
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Positive(t, stats.SessionsSynced)
}

func TestHTTPSourceIdleTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       bool
		processing bool
	}{{name: "headers"}, {name: "body", body: true}, {name: "silent after 102", processing: true}} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.processing {
					w.WriteHeader(http.StatusProcessing)
				}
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
			if tc.processing {
				assert.True(t, errors.Is(err, os.ErrDeadlineExceeded))
			} else {
				var netErr net.Error
				require.ErrorAs(t, err, &netErr)
				assert.True(t, netErr.Timeout())
			}
			assert.Contains(t, FailureSummary(err), "HTTP remote sync failed: connection timed out")
			assert.True(t, IsHostUnavailable(err))
		})
	}
}

func TestHTTPSourceIdleProgress(t *testing.T) {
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
	client := newHTTPClient(testHTTPIdle)                                                      //nolint:kennlint // deadlinetest: progress keeps the response read alive
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // httptest certificate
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
}

func TestHTTPSourceIdlePooledConnection(t *testing.T) {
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
}

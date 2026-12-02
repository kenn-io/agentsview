package remotesync

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSilentRemoteReleasesLocalSync(t *testing.T) {
	started := make(chan struct{})
	srv := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer srv.Close()
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer database.Close()
	remote := RemoteSync{Host: "silent", DataDir: t.TempDir(), DB: database, Source: HTTPSource{URL: srv.URL, Client: newHTTPClient(100 * time.Millisecond)}} //nolint:kennlint // deadlinetest: the remote stalls the response
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0700))
	localPath := filepath.Join(project, "local.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "local session").String()), 0600))
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	defer engine.Close()
	result := make(chan error, 1)
	go func() { result <- engine.RunExclusive(func() error { _, err := remote.Run(t.Context()); return err }) }()
	<-started
	local := make(chan struct{})
	go func() { engine.SyncAll(t.Context(), nil); close(local) }()
	select {
	case <-local:
		t.Fatal("local work acquired lock before remote failed")
	case <-time.After(25 * time.Millisecond): //nolint:kennlint // deadlinetest: the remote holds the sync lock
	}
	select {
	case err := <-result:
		require.Error(t, err)
		require.True(t, IsHostUnavailable(err), "%v", err)
	case <-time.After(time.Second):
		t.Fatal("remote still holds lock")
	}
	select {
	case <-local:
	case <-time.After(5 * time.Second):
		t.Fatal("local work still waits")
	}
	ids, err := database.ListSessionIDsByFilePath(t.Context(), localPath, "claude")
	require.NoError(t, err)
	require.Len(t, ids, 1)
}

type slowUploadConn struct{ net.Conn }

func (c slowUploadConn) Write(p []byte) (int, error) {
	time.Sleep(25 * time.Millisecond)
	return c.Conn.Write(p)
}
func TestSilentRemoteDuringSlowUpload(t *testing.T) {
	srv := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer srv.Close()
	idle := 100 * time.Millisecond
	client := newHTTPClient(idle) //nolint:kennlint // deadlinetest: the remote reads the upload without responding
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
	require.Error(t, err)
	require.Less(t, elapsed, 3*idle, "silent remote retained the request for %s", elapsed)
}

func TestSilentErrorBodyFailsPass(t *testing.T) {
	remote := newMirrorTestRemote(t)
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	remote.writeSession(t, "one.jsonl", ts, "one")
	remote.writeSession(t, "two.jsonl", ts, "two")
	_, hs := newMirrorSync(t, remote, t.TempDir())
	source := hs.Source.(HTTPSource)
	source.Client = newHTTPClient(100 * time.Millisecond) //nolint:kennlint // deadlinetest: the error body stalls
	hs.Source = source
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	remote.writeSession(t, "one.jsonl", ts.Add(time.Second), "one", "changed")
	calls := 0
	remote.serveArchive = func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_ = WriteArchive(r.Context(), w, remote.targets)
	}
	_, err = hs.Run(t.Context())
	require.Error(t, err, "a stalled error response should fail this pass, not retry the entire archive (requests: %d)", calls)
	require.True(t, IsHostUnavailable(err), "%v", err)
	require.Equal(t, 1, calls)
}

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
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSilentRemoteReleasesLocalSync(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "remote.jsonl", time.Now(), "remote session")
	archiveStarted := make(chan struct{})
	localStarted := make(chan struct{})
	requests := 0
	remote.serveArchive = func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			close(archiveStarted)
			select {
			case <-localStarted:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte("part"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_ = WriteArchive(r.Context(), w, remote.targets)
	}
	database, host := newMirrorSync(t, remote, t.TempDir())
	host.Source = HTTPSource{URL: remote.ts.URL, Client: newHTTPClient(400 * time.Millisecond)} //nolint:kennlint // deadlinetest: the remote stalls its archive response
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0700))
	localPath := filepath.Join(project, "local.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "local session").String()), 0600))
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	remoteResult := make(chan error, 1)
	go func() { remoteResult <- engine.RunExclusive(func() error { _, err := host.Run(ctx); return err }) }()
	<-archiveStarted
	require.ErrorIs(t, engine.TryRunExclusive(func() error { return nil }), syncpkg.ErrSyncInProgress)
	localResult := make(chan error, 1)
	go func() {
		close(localStarted)
		localResult <- engine.SyncPathsContext(ctx, []string{localPath})
	}()
	require.Error(t, <-remoteResult)
	require.NoError(t, <-localResult)
	ids, err := database.ListSessionIDsByFilePath(ctx, localPath, "claude")
	require.NoError(t, err)
	require.Len(t, ids, 1)
	stats, err := host.Run(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, stats.SessionsSynced)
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
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), "%v", err)
	require.Less(t, elapsed, 3*idle, "silent remote retained the request for %s", elapsed)
}

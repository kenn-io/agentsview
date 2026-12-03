package remotesync

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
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
	remote.serveArchive = func(w http.ResponseWriter, r *http.Request) {
		close(archiveStarted)
		select {
		case <-localStarted:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	database, host := newMirrorSync(t, remote, t.TempDir())
	host.Source = HTTPSource{URL: remote.ts.URL, Client: newHTTPClient(400 * time.Millisecond)}
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	localPath := filepath.Join(project, "local.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "local session").String()), 0o600))
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	remoteResult := make(chan error, 1)
	go func() { remoteResult <- engine.RunExclusive(func() error { _, err := host.Run(ctx); return err }) }()
	<-archiveStarted
	localResult := make(chan error, 1)
	go func() {
		close(localStarted)
		localResult <- engine.SyncPathsContext(ctx, []string{localPath})
	}()
	require.ErrorIs(t, <-remoteResult, os.ErrDeadlineExceeded)
	require.NoError(t, <-localResult)
	ids, err := database.ListSessionIDsByFilePath(ctx, localPath, "claude")
	require.NoError(t, err)
	require.Len(t, ids, 1)
}

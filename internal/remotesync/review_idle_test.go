package remotesync

import (
	"context"
	"fmt"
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

func TestRemoteImportUsesWriteTurns(t *testing.T) {
	remote := newMirrorTestRemote(t)
	when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 250 {
		remote.writeSession(t, fmt.Sprintf("%03d.jsonl", i), when, "first message")
	}
	database, host := newMirrorSync(t, remote, t.TempDir())
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	turns := 0
	ctx := syncpkg.WithWriteTurn(t.Context(), func(ctx context.Context) (func(), error) {
		if turns == 10 {
			err := engine.RunExclusive(func() error {
				if err := database.CloseWriter(); err != nil {
					return err
				}
				return database.ReopenWriter()
			})
			if err != nil {
				return nil, err
			}
		}
		release, err := engine.HoldExclusiveCtx(ctx)
		if err != nil {
			return nil, err
		}
		require.ErrorIs(t, engine.TryRunExclusive(func() error { return nil }), syncpkg.ErrSyncInProgress)
		turns++
		return release, nil
	})
	stats, err := host.Run(ctx)
	require.NoError(t, err)
	require.Equal(t, JournalRetired, stats.JournalOutcome)
	require.Zero(t, stats.Failed)
	require.GreaterOrEqual(t, turns, 250)
	require.NoError(t, engine.TryRunExclusive(func() error { return nil }))
	for i := range 250 {
		remote.writeSession(t, fmt.Sprintf("%03d.jsonl", i), when.Add(time.Second), "first message", "second message")
	}
	stats, err = host.Run(ctx)
	require.NoError(t, err)
	require.Equal(t, JournalRetired, stats.JournalOutcome)
	require.Zero(t, stats.Failed)
}

func TestRemoteOutcomeWaitsForMaintenance(t *testing.T) {
	remote := newMirrorTestRemote(t)
	database, host := newMirrorSync(t, remote, t.TempDir())
	waiting := make(chan context.Context, 1)
	release := make(chan struct{})
	ctx := syncpkg.WithWriteTurn(t.Context(), func(ctx context.Context) (func(), error) {
		waiting <- ctx
		<-release
		return func() {}, nil
	})
	done := make(chan struct{})
	go func() { host.recordOutcome(ctx, nil); close(done) }()
	lockCtx := <-waiting
	_, hasDeadline := lockCtx.Deadline()
	close(release)
	require.False(t, hasDeadline)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "remote outcome did not finish after maintenance")
	}
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, statuses[host.Host].LastSync)
}

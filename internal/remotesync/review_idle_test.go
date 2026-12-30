package remotesync

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestRemoteImportUsesWriteTurns(t *testing.T) {
	remote := newMirrorTestRemote(t)
	const identity = "fedcba9876543210fedcba9876543210"
	remote.targets.InstallationID = identity
	when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 3 {
		remote.writeSession(t, fmt.Sprintf("%03d.jsonl", i), when, "first message")
	}
	database, host := newMirrorSync(t, remote, t.TempDir())
	localRoot := t.TempDir()
	localProject := filepath.Join(localRoot, "project")
	require.NoError(t, os.MkdirAll(localProject, 0o755))
	localSession := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2024-01-01T00:00:00Z", "local message", "local-session").String()
	require.NoError(t, os.WriteFile(filepath.Join(localProject, "local-session.jsonl"), []byte(localSession), 0o600))
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {localRoot}}})
	t.Cleanup(engine.Close)
	entered, releaseFetch := make(chan struct{}, 1), make(chan struct{})
	remote.onArchive = func(ArchiveRequest) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-releaseFetch
	}
	turns := 0
	ctx := syncpkg.WithWriteTurn(t.Context(), func(ctx context.Context) (func(), error) {
		if turns == 1 {
			if err := engine.RunExclusive(func() error { return nil }); err != nil {
				return nil, err
			}
		}
		release, err := engine.HoldExclusiveCtx(ctx)
		if err == nil {
			turns++
		}
		return release, err
	})
	type outcome struct {
		stats SyncStats
		err   error
	}
	done := make(chan outcome, 1)
	go func() { stats, err := host.Run(ctx); done <- outcome{stats, err} }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(releaseFetch)
		require.FailNow(t, "remote fetch did not start")
	}
	localDone := make(chan syncpkg.SyncStats, 1)
	go func() { localDone <- engine.SyncAll(t.Context(), nil) }()
	var localStats syncpkg.SyncStats
	select {
	case localStats = <-localDone:
	case <-time.After(10 * time.Second):
		close(releaseFetch)
		select {
		case <-localDone:
		case <-time.After(10 * time.Second):
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		require.FailNow(t, "local sync waited for remote fetch")
	}
	close(releaseFetch)
	var result outcome
	select {
	case result = <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "remote import did not finish")
	}
	require.True(t, localStats.ProcessingComplete())
	require.Equal(t, 1, localStats.Synced)
	local, err := database.GetSession(t.Context(), "local-session")
	require.NoError(t, err)
	require.NotNil(t, local)
	require.NoError(t, result.err)
	require.Equal(t, JournalRetired, result.stats.JournalOutcome)
	require.Zero(t, result.stats.Failed)
	require.GreaterOrEqual(t, turns, 3)
	origin, err := database.GetSyncState(t.Context(), db.MachineOriginKeyPrefix+host.Host)
	require.NoError(t, err)
	require.Equal(t, identity, origin)
	remote.onArchive = nil
	turns = 0
	for i := range 3 {
		remote.writeSession(t, fmt.Sprintf("%03d.jsonl", i), when.Add(time.Second), "first message", "second message")
	}
	stats, err := host.Run(ctx)
	require.NoError(t, err)
	require.Equal(t, JournalRetired, stats.JournalOutcome)
	require.Zero(t, stats.Failed)
	require.Equal(t, 3, stats.FilesProcessed)
	require.GreaterOrEqual(t, turns, 3)
}

func TestRemoteOutcomeWaitsForMaintenance(t *testing.T) {
	t.Parallel()
	database, host := newMirrorSync(t, newMirrorTestRemote(t), t.TempDir())
	host.runPrepare = func(context.Context) (*PreparedRemote, error) {
		return nil, &StatusError{Code: http.StatusUnauthorized}
	}
	synctest.Test(t, func(t *testing.T) {
		pass, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		acquired := false
		ctx := syncpkg.WithWriteTurn(pass, func(lockCtx context.Context) (func(), error) {
			select {
			case <-lockCtx.Done():
				return nil, lockCtx.Err()
			case <-time.After(6 * time.Second):
				acquired = true
				return func() {}, nil
			}
		})
		_, err := host.Run(ctx)
		require.Error(t, err)
		require.True(t, acquired)
	})
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.Contains(t, statuses[host.Host].LastError, "rejected the sync token")
}

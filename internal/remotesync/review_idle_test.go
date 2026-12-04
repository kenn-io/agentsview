package remotesync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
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
	remote := newMirrorTestRemote(t)
	database, host := newMirrorSync(t, remote, t.TempDir())
	waiting, release := make(chan struct{}), make(chan struct{})
	ctx := syncpkg.WithWriteTurn(t.Context(), func(context.Context) (func(), error) {
		close(waiting)
		<-release
		return func() {}, nil
	})
	done := make(chan struct{})
	go func() { host.recordOutcome(ctx, errors.New("remote unavailable")); close(done) }()
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		close(release)
		require.FailNow(t, "remote outcome did not wait for maintenance")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "remote outcome did not finish after maintenance")
	}
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.Equal(t, "remote sync failed", statuses[host.Host].LastError)
}

package remotesync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"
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
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{Machine: "local"})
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
	err := engine.TryRunExclusive(func() error { return nil })
	close(releaseFetch)
	require.NoError(t, err)
	var result outcome
	select {
	case result = <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "remote import did not finish")
	}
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

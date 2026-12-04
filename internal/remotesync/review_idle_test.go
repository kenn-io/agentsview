package remotesync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func TestRemoteImportUsesWriteTurns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed bool
	}{
		{name: "initial"},
		{name: "changed paths", changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			const identity = "fedcba9876543210fedcba9876543210"
			remote.targets.InstallationID = identity
			when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			for i := range 12 {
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
			require.GreaterOrEqual(t, turns, 12)
			require.NoError(t, engine.TryRunExclusive(func() error { return nil }))
			origin, err := database.GetSyncState(t.Context(), db.MachineOriginKeyPrefix+host.Host)
			require.NoError(t, err)
			require.Equal(t, identity, origin)
			if !tc.changed {
				return
			}
			turns = 0
			for i := range 12 {
				remote.writeSession(t, fmt.Sprintf("%03d.jsonl", i), when.Add(time.Second), "first message", "second message")
			}
			stats, err = host.Run(ctx)
			require.NoError(t, err)
			require.Equal(t, JournalRetired, stats.JournalOutcome)
			require.Zero(t, stats.Failed)
			require.Equal(t, 12, stats.FilesProcessed)
			require.GreaterOrEqual(t, turns, 12)
		})
	}
}

func TestRemoteOutcomeWaitsForMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prior   string
		outcome error
		want    string
	}{
		{name: "failure", outcome: errors.New("remote unavailable"), want: "remote sync failed"},
		{name: "recovery", prior: "previous failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			database, host := newMirrorSync(t, remote, t.TempDir())
			require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), host.Host, time.Now(), tc.prior))
			waiting := make(chan context.Context, 1)
			release := make(chan struct{})
			ctx := syncpkg.WithWriteTurn(t.Context(), func(ctx context.Context) (func(), error) {
				waiting <- ctx
				<-release
				return func() {}, nil
			})
			done := make(chan struct{})
			go func() { host.recordOutcome(ctx, tc.outcome); close(done) }()
			var lockCtx context.Context
			select {
			case lockCtx = <-waiting:
			case <-time.After(10 * time.Second):
				close(release)
				require.FailNow(t, "remote outcome did not wait for maintenance")
			}
			_, hasDeadline := lockCtx.Deadline()
			close(release)
			require.False(t, hasDeadline)
			require.NoError(t, lockCtx.Err())
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "remote outcome did not finish after maintenance")
			}
			statuses, err := database.RemoteSyncStatuses(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.want, statuses[host.Host].LastError)
		})
	}
}

func TestRemoteOutcomeBoundsExpiredDeadline(t *testing.T) {
	remote := newMirrorTestRemote(t)
	database, host := newMirrorSync(t, remote, t.TempDir())
	prior := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), host.Host, prior, ""))
	synctest.Test(t, func(t *testing.T) {
		expired, cancel := context.WithDeadline(t.Context(), time.Now())
		defer cancel()
		ctx := syncpkg.WithWriteTurn(expired, func(ctx context.Context) (func(), error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		start := time.Now()
		host.recordOutcome(ctx, errors.New("remote unavailable"))
		require.Equal(t, 5*time.Second, time.Since(start))
	})
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.Equal(t, prior.Format(time.RFC3339), statuses[host.Host].LastSync)
}

func TestRemoteOutcomeShutdownLockTimeoutKeepsPriorStatus(t *testing.T) {
	remote := newMirrorTestRemote(t)
	database, host := newMirrorSync(t, remote, t.TempDir())
	prior := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), host.Host, prior, ""))
	synctest.Test(t, func(t *testing.T) {
		pass, cancel := context.WithCancel(t.Context())
		defer cancel()
		attempts := 0
		ctx := syncpkg.WithWriteTurn(pass, func(ctx context.Context) (func(), error) {
			attempts++
			if attempts == 1 {
				cancel()
			} else {
				_, hasDeadline := ctx.Deadline()
				require.True(t, hasDeadline)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		host.recordOutcome(ctx, errors.New("remote unavailable"))
		require.Equal(t, 1, attempts)
	})
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.Equal(t, prior.Format(time.RFC3339), statuses[host.Host].LastSync)
}

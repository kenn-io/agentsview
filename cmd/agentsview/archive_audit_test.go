package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestArchiveAuditRetriesWithBackoffOnFailure(t *testing.T) {
	for _, tc := range []struct {
		first time.Duration
		want  []time.Duration
	}{
		{0, []time.Duration{0, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, archiveAuditInterval, archiveAuditInterval}},
		{archiveAuditInterval, []time.Duration{archiveAuditInterval, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, archiveAuditInterval, archiveAuditInterval}},
		{archiveAuditRetryInitial, []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, archiveAuditInterval, archiveAuditInterval, archiveAuditInterval}},
	} {
		t.Run(tc.first.String(), func(t *testing.T) {
			var delays []time.Duration
			attempts := 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wait := func(ctx context.Context, delay time.Duration) bool {
				delays = append(delays, delay)
				return ctx.Err() == nil
			}
			audit := func(context.Context) bool {
				attempts++
				if attempts == 7 {
					cancel()
					return true
				}
				return false
			}
			runArchiveAuditLoop(ctx, tc.first, wait, audit)
			assert.Equal(t, 7, attempts)
			assert.Equal(t, tc.want, delays)
		})
	}
}

// TestArchiveAuditRetriesRequiredRebuild runs the stale-archive audit against
// the real resync build behind the worker-launch seam. An aborted build or a
// spawn failure must stay a retryable error and never start an archive-wide
// pass in the daemon.
func TestArchiveAuditRetriesRequiredRebuild(t *testing.T) {
	for _, tc := range []struct {
		name        string
		missingSrc  bool
		spawnFails  bool
		wantErr     string
		wantErrIs   error
		wantRebuilt bool
	}{
		{name: "rebuild completes", wantRebuilt: true},
		{
			name:       "rebuild aborts",
			missingSrc: true,
			wantErr:    "resync-build: aborted (kept the existing archive: the rebuild found no session files, but the archive has 1 session from files)",
		},
		{name: "worker cannot start", spawnFails: true, wantErrIs: errWorkerSpawn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
			if tc.missingSrc {
				cfg.AgentDirs[parser.AgentClaude] = []string{t.TempDir()}
				missing := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "missing.jsonl")
				dbtest.SeedSession(t, seed, "existing", "project", func(s *db.Session) {
					s.FilePath = &missing
				})
			}
			require.NoError(t, seed.Close())
			clitest.MarkArchiveStale(t, cfg.DBPath)
			database, lock := openTestWriteDB(t, cfg)
			engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
			t.Cleanup(engine.Close)
			var modes []string
			restore := stubLaunchSyncWorker(t, func(
				_ context.Context, c config.Config, request syncWorkerRequest, _ func(workerLine),
			) (workerResult, error) {
				modes = append(modes, request.Mode)
				if tc.spawnFails {
					return workerResult{}, fmt.Errorf("%w: test", errWorkerSpawn)
				}
				var result workerResult
				err := runSyncWorkerResyncBuild(t.Context(), c, request.Mode, func(line workerLine) {
					if line.Result != nil {
						result = *line.Result
					}
				}, func(sync.Progress) {})
				if err == nil && result.Status != "ok" {
					err = fmt.Errorf("worker reported %s", result.Status)
				}
				return result, err
			})
			defer restore()

			err := runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)

			switch {
			case tc.wantErrIs != nil:
				require.ErrorIs(t, err, tc.wantErrIs)
			case tc.wantErr != "":
				require.ErrorContains(t, err, tc.wantErr)
			default:
				require.NoError(t, err)
			}
			assert.Equal(t, []string{"resync-build"}, modes)
			assert.Equal(t, !tc.wantRebuilt, database.NeedsResync())
			assert.False(t, database.WriterClosed())
			if !tc.wantRebuilt {
				assert.True(t, engine.LastSync().IsZero(),
					"a failed rebuild retry must not sync in the daemon")
			}
		})
	}
}

func TestArchiveAuditWorkerRetryCoverage(t *testing.T) {
	t.Run("deferred file and failed missing source check", func(t *testing.T) {
		cfg := clitest.ConfigWithClaudeFixture(t)
		database, lock := openTestWriteDB(t, cfg)
		var batches []filewatch.WatchBatch
		engineCfg := workerEngineConfig(cfg)
		engineCfg.OnRebuildDeferred = func(batch filewatch.WatchBatch) bool { batches = append(batches, batch); return true }
		engine := sync.NewEngine(t.Context(), database, engineCfg)
		t.Cleanup(engine.Close)
		restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
			if req.Mode != "audit" {
				return workerResult{Status: "ok", DiscoveryComplete: true}, nil
			}
			result := workerResult{Status: "failed", DiscoveryComplete: true, Deferred: 1, DeferredRetry: filewatch.WatchBatch{Paths: []string{"source"}}}
			applyAuditError(&result, errors.New("missing source check failed"))
			return result, &workerReportedError{detail: result.Error}
		})
		defer restore()
		err := runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)
		require.ErrorContains(t, err, "missing source check failed")
		assert.False(t, engine.StartupReconciled())
		assert.Empty(t, batches)
	})

	for _, tc := range []struct {
		name         string
		result       workerResult
		workerErr    error
		ready        bool
		batch        filewatch.WatchBatch
		startupReady bool
		pending      bool
	}{
		{name: "pending upgrade", startupReady: true, pending: true, ready: true, result: workerResult{Status: "ok", DiscoveryComplete: true}},
		{name: "deferred", startupReady: true, result: workerResult{Status: "failed", DiscoveryComplete: true, Deferred: 1, DeferredRetry: filewatch.WatchBatch{Paths: []string{"source"}}}, workerErr: &workerReportedError{detail: "worker failed"}, ready: true, batch: filewatch.WatchBatch{Paths: []string{"source"}}},
		{name: "file and deferred", result: workerResult{Status: "failed", DiscoveryComplete: true, Failed: 1, OnlyFileFailures: true, Deferred: 1, FileRetry: filewatch.WatchBatch{Paths: []string{"failed"}}, DeferredRetry: filewatch.WatchBatch{Paths: []string{"deferred"}}}, workerErr: &workerReportedError{detail: "worker failed"}, ready: true, batch: filewatch.WatchBatch{Paths: []string{"deferred", "failed"}}},
		{name: "global failure", result: workerResult{Status: "failed", DiscoveryComplete: true, Failed: 1}, workerErr: &workerReportedError{detail: "worker failed"}},
		{name: "failed handoff after report", result: workerResult{Status: "failed", DiscoveryComplete: true, Failed: 1, OnlyFileFailures: true}, workerErr: errors.Join(&workerReportedError{detail: "worker failed"}, errors.New("reload failed"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			database, lock := openTestWriteDB(t, cfg)
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
				return err
			}))
			var batches []filewatch.WatchBatch
			engineCfg := workerEngineConfig(cfg)
			engineCfg.OnRebuildDeferred = func(batch filewatch.WatchBatch) bool { batches = append(batches, batch); return true }
			engine := sync.NewEngine(t.Context(), database, engineCfg)
			t.Cleanup(engine.Close)
			if tc.startupReady {
				engine.RecordStartupReconciled(sync.SyncStats{}, nil)
			}
			var modes []string
			restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
				modes = append(modes, req.Mode)
				if req.Mode == "audit" {
					return workerResult{Status: "ok", DiscoveryComplete: true}, nil
				}
				return tc.result, tc.workerErr
			})
			defer restore()
			err := runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)
			pending, pendingErr := database.ScopedUpgradePending(t.Context())
			require.NoError(t, pendingErr)
			assert.Equal(t, tc.ready, engine.StartupReconciled())
			assert.Equal(t, !tc.ready || tc.pending, pending)
			if tc.ready && !tc.pending {
				require.NoError(t, err)
				assert.Equal(t, []filewatch.WatchBatch{tc.batch}, batches)
				assert.Equal(t, []string{"sync", "audit"}, modes)
			} else {
				require.Error(t, err)
				assert.Empty(t, batches)
				assert.Equal(t, []string{"sync", "audit"}, modes)
			}
		})
	}
}

func TestArchiveAuditRetryHandoff(t *testing.T) {
	for _, tc := range []struct {
		name         string
		startupReady bool
		accept       bool
	}{
		{name: "startup recovery accepted", accept: true},
		{name: "routine audit accepted", startupReady: true, accept: true},
		{name: "startup recovery rejected"},
		{name: "routine audit rejected", startupReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			database, lock := openTestWriteDB(t, cfg)
			var batches []filewatch.WatchBatch
			engineCfg := workerEngineConfig(cfg)
			engineCfg.OnRebuildDeferred = func(batch filewatch.WatchBatch) bool {
				batches = append(batches, batch)
				return tc.accept
			}
			engine := sync.NewEngine(t.Context(), database, engineCfg)
			t.Cleanup(engine.Close)
			if tc.startupReady {
				engine.RecordStartupReconciled(sync.SyncStats{}, nil)
			}
			restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
				if req.Mode != "audit" {
					return workerResult{Status: "ok", DiscoveryComplete: true}, nil
				}
				return workerResult{Status: "failed", DiscoveryComplete: true, Deferred: 1, DeferredRetry: filewatch.WatchBatch{Paths: []string{"source"}}}, &workerReportedError{detail: "audit failed"}
			})
			defer restore()

			err := runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)
			if tc.accept {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "audit failed")
			}
			assert.Equal(t, []filewatch.WatchBatch{{Paths: []string{"source"}}}, batches)
		})
	}
}

func TestArchiveAuditRecoveryMarksMissedSourcesMissing(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
	seedEngine := sync.NewEngine(t.Context(), seed, workerEngineConfig(cfg))
	require.Equal(t, 3, seedEngine.SyncAll(t.Context(), nil).Synced)
	seedEngine.Close()
	require.NoError(t, seed.Close())
	for i := range 2 {
		require.NoError(t, os.Remove(filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], fmt.Sprintf("-home-proj%d", i), fmt.Sprintf("session%d.jsonl", i))))
	}

	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, errors.New("startup gap failed"))
	require.False(t, engine.StartupReconciled())
	var modes []string
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		modes = append(modes, request.Mode)
		var wire bytes.Buffer
		err := runSyncWorkerContext(ctx, cfg, request, &wire)
		result, readErr := readWorkerResult(&wire, nil)
		require.NoError(t, readErr)
		return result, err
	})
	defer restore()

	require.NoError(t, runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil))
	assert.True(t, engine.StartupReconciled())
	var missing int
	require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT COUNT(*) FROM sessions WHERE source_missing_at IS NOT NULL").Scan(&missing))
	assert.Equal(t, 2, missing)
	assert.Equal(t, []string{"sync", "audit"}, modes)
}

func TestArchiveAuditPublishesAndClearsWorkerProgress(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		ProgressStallAfter: time.Nanosecond,
	})
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, nil)
	workerStarted := make(chan struct{})
	emitProgress := make(chan struct{}, 1)
	progressSeen := make(chan struct{})
	release := make(chan struct{}, 1)
	defer func() {
		select {
		case emitProgress <- struct{}{}:
		default:
		}
		select {
		case release <- struct{}{}:
		default:
		}
	}()
	sentinel := errors.New("audit worker stopped")
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, request syncWorkerRequest, onLine func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		assert.Equal(t, "audit", mode)
		close(workerStarted)
		<-emitProgress
		if onLine != nil {
			onLine(workerLine{Progress: &sync.Progress{
				Phase: sync.PhaseSyncing, SessionsTotal: 9, SessionsDone: 4,
			}})
		}
		close(progressSeen)
		<-release
		return workerResult{}, sentinel
	})
	defer restore()
	done := make(chan error, 1)
	go func() {
		done <- runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)
	}()
	select {
	case <-workerStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "audit worker did not start")
	}

	var progress sync.Progress
	require.Eventually(t, func() bool {
		current, active := engine.CurrentProgress()
		if !active || !current.Stalled {
			return false
		}
		progress = current
		return true
	}, time.Second, time.Millisecond,
		"daemon health must observe a stalled audit blocked in its worker pass")
	assert.Equal(t, sync.PhaseDiscovering, progress.Phase)

	emitProgress <- struct{}{}
	select {
	case <-progressSeen:
	case <-time.After(time.Second):
		require.FailNow(t, "audit worker did not publish progress")
	}
	progress, active := engine.CurrentProgress()
	require.True(t, active,
		"daemon health must receive progress from the audit worker")
	assert.Equal(t, sync.PhaseSyncing, progress.Phase)
	assert.Equal(t, 9, progress.SessionsTotal)
	assert.Equal(t, 4, progress.SessionsDone)

	release <- struct{}{}
	require.ErrorIs(t, <-done, sentinel)
	_, active = engine.CurrentProgress()
	assert.False(t, active,
		"completed audit pass must clear daemon-visible progress")
}

// TestArchiveAuditEmitsOnDataChange asserts a successful audit that changed data
// emits the sessions scope so connected clients refresh.
func TestArchiveAuditEmitsOnDataChange(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, nil)
	em := &clitest.ScopedEmitter{Scopes: make(chan string, 1)}

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		return workerResult{Status: "ok", Synced: 2, DiscoveryComplete: true}, nil
	})
	defer restore()

	require.NoError(t, runArchiveAudit(
		t.Context(), cfg, engine, database, lock, em, nil,
	))
	select {
	case scope := <-em.Scopes:
		assert.Equal(t, "sessions", scope)
	default:
		require.FailNow(t, "an audit with Synced>0 must emit the sessions scope")
	}
}

func TestArchiveAuditReloadsParentSkipCacheAfterWorkerTombstones(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	hashKey := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "project", "session.jsonl") +
		"?source_hash=unchanged"
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{hashKey: 123}))
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, nil)
	require.Contains(t, engine.SnapshotSkipCache(), hashKey)

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, workerCfg config.Config, request syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		assert.Equal(t, "audit", mode)
		workerDB, err := archivedb.Wrap(db.Open(t.Context(), workerCfg.DBPath))
		require.NoError(t, err)
		require.NoError(t, workerDB.ReplaceSkippedFiles(t.Context(), map[string]int64{}))
		require.NoError(t, workerDB.Close())
		return workerResult{
			Status: "ok", Tombstoned: 1, DiscoveryComplete: true,
		}, nil
	})
	defer restore()

	require.NoError(t, runArchiveAudit(
		t.Context(), cfg, engine, database, lock, nil, nil,
	))
	assert.NotContains(t, engine.SnapshotSkipCache(), hashKey,
		"the daemon must discard a hash-qualified entry removed by its audit worker")
}

// TestArchiveAuditReloadsSkipCacheOnLostTerminalResult pins the reload trigger
// to "the worker ran", not to the terminal result's content: a child can commit
// tombstones and durable skip-cache deletions and then die before its result
// line reaches the parent, so a zero-value result with a protocol error must
// still refresh the daemon's in-memory skip cache.
func TestArchiveAuditReloadsSkipCacheOnLostTerminalResult(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	hashKey := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "project", "session.jsonl") +
		"?source_hash=unchanged"
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{hashKey: 123}))
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, nil)
	require.Contains(t, engine.SnapshotSkipCache(), hashKey)

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, workerCfg config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		workerDB, err := archivedb.Wrap(db.Open(t.Context(), workerCfg.DBPath))
		require.NoError(t, err)
		require.NoError(t, workerDB.ReplaceSkippedFiles(t.Context(), map[string]int64{}))
		require.NoError(t, workerDB.Close())
		return workerResult{}, errors.New(
			"audit worker: sync worker emitted 0 terminal results, want exactly 1",
		)
	})
	defer restore()

	err := runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)
	require.Error(t, err, "the protocol failure must surface so the caller retries")
	assert.NotContains(t, engine.SnapshotSkipCache(), hashKey,
		"a lost terminal result must not leave the daemon's skip cache stale")
}

// TestArchiveAuditEmitsOnPartialSuccess proves committed changes reach SSE
// clients even when the pass also failed: the retry sees those rows as already
// synchronized and would never re-emit, so the emit must not be gated on a nil
// error. The error still propagates so the retry obligation is retained.
func TestArchiveAuditEmitsOnPartialSuccess(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, nil)
	em := &clitest.ScopedEmitter{Scopes: make(chan string, 1)}

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		return workerResult{Status: "failed", Synced: 2, Failed: 1},
			errors.New("audit worker pass reported failed")
	})
	defer restore()

	err := runArchiveAudit(t.Context(), cfg, engine, database, lock, em, nil)
	require.Error(t, err, "the partial failure must still surface for retry")
	select {
	case scope := <-em.Scopes:
		assert.Equal(t, "sessions", scope)
	default:
		require.FailNow(t, "an audit that committed sessions must emit even on failure")
	}
}

// TestArchiveAuditSurfacesWorkerFailureWithoutFallback proves the no-fallback
// rule: a failed worker audit returns an error (so the caller retries), runs no
// in-process sync, and emits nothing.
func TestArchiveAuditSurfacesWorkerFailureWithoutFallback(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, nil)
	lastSync := engine.LastSync()
	em := &clitest.ScopedEmitter{Scopes: make(chan string, 1)}

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		return workerResult{Status: "failed"}, errors.New("audit boom")
	})
	defer restore()

	err := runArchiveAudit(t.Context(), cfg, engine, database, lock, em, nil)
	require.Error(t, err, "a failed audit must surface the error for retry")
	assert.Equal(t, lastSync, engine.LastSync(),
		"a failed audit must not fall back to an in-process sync")
	select {
	case <-em.Scopes:
		require.FailNow(t, "a failed audit must not emit")
	default:
	}
}

// TestArchiveAuditAttemptLogsWorkerError proves the worker's terminal Error is
// no longer swallowed: a failed attempt logs the actual error and reports false.
func TestArchiveAuditAttemptLogsWorkerError(t *testing.T) {
	logs := testutil.CaptureLog(t)
	ok := runArchiveAuditAttempt(
		t.Context(), nil,
		func(context.Context) error { return errors.New("audit boom") },
	)
	assert.False(t, ok, "a failed attempt reports failure")
	assert.Contains(t, logs.String(), "audit boom",
		"the worker's terminal error must reach the log")
}

// TestArchiveAuditAttemptSilentOnCancel proves a failure during shutdown does not
// log: the cancelled context suppresses the spurious failure line.
func TestArchiveAuditAttemptSilentOnCancel(t *testing.T) {
	logs := testutil.CaptureLog(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ok := runArchiveAuditAttempt(
		ctx, nil,
		func(context.Context) error { return errors.New("audit boom") },
	)
	assert.False(t, ok)
	assert.NotContains(t, logs.String(), "audit boom",
		"a cancelled attempt must not log a failure")
}

// TestArchiveAuditLoopSuppressesBackoffLogOnShutdown proves the loop stays quiet
// once the context is cancelled: the "next attempt" backoff line is suppressed.
func TestArchiveAuditLoopSuppressesBackoffLogOnShutdown(t *testing.T) {
	logs := testutil.CaptureLog(t)
	ctx, cancel := context.WithCancel(t.Context())
	wait := func(ctx context.Context, _ time.Duration) bool {
		return ctx.Err() == nil
	}
	audit := func(context.Context) bool {
		cancel() // fail this attempt and shut down before the next wait
		return false
	}
	runArchiveAuditLoop(ctx, archiveAuditInterval, wait, audit)
	assert.NotContains(t, logs.String(), "next attempt",
		"shutdown must not emit a backoff line")
}

// TestArchiveAuditLoopLogsBackoffWhileRunning proves the backoff line is still
// logged for a genuine mid-run failure, so suppression is scoped to shutdown.
func TestArchiveAuditLoopLogsBackoffWhileRunning(t *testing.T) {
	logs := testutil.CaptureLog(t)
	ctx, cancel := context.WithCancel(t.Context())
	attempts := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		return ctx.Err() == nil
	}
	audit := func(context.Context) bool {
		attempts++
		if attempts >= 2 {
			cancel()
		}
		return false // first attempt fails while the context is still live
	}
	runArchiveAuditLoop(ctx, archiveAuditInterval, wait, audit)
	assert.Contains(t, logs.String(), "next attempt",
		"a live-run failure must log the backoff line")
}

// TestStartArchiveAuditSelectsFirstDelay checks that stale archives rebuild
// after an hour and routine audits wait a day. Idle collection defers both;
// battery power defers only routine audits.
func TestStartArchiveAuditSelectsFirstDelay(t *testing.T) {
	type attempt struct {
		delay time.Duration
		mode  string
	}
	for _, tc := range []struct {
		name                string
		stale               bool
		battery             bool
		idle                bool
		pending             bool
		batteryAfterStartup bool
		want                attempt
	}{
		{name: "current", want: attempt{archiveAuditInterval, "audit"}},
		{name: "battery after startup", pending: true, battery: true, batteryAfterStartup: true, want: attempt{archiveAuditRetryInitial + 3*vectors.BatteryRecheckInterval, "audit"}},
		{name: "battery", battery: true, want: attempt{archiveAuditInterval + 3*vectors.BatteryRecheckInterval, "audit"}},
		{name: "required on battery", battery: true, stale: true, want: attempt{archiveAuditRetryInitial, "resync-build"}},
		{name: "required while idle", idle: true, stale: true, want: attempt{archiveAuditRetryInitial + vectors.BatteryRecheckInterval, "resync-build"}},
		{name: "idle", idle: true, want: attempt{archiveAuditInterval + vectors.BatteryRecheckInterval, "audit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := clitest.ConfigWithClaudeFixture(t)
				seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
				require.NoError(t, seed.Close())
				if tc.stale {
					clitest.MarkArchiveStale(t, cfg.DBPath)
				}
				database, lock := openTestWriteDB(t, cfg)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started := time.Now()
				var battery atomic.Bool
				battery.Store(tc.battery)
				attempts := make(chan attempt, 1)
				restore := stubLaunchSyncWorker(t, func(
					_ context.Context, _ config.Config, request syncWorkerRequest, _ func(workerLine),
				) (workerResult, error) {
					attempts <- attempt{time.Since(started), request.Mode}
					return workerResult{}, errors.New("worker stopped")
				})
				defer restore()
				engine := sync.NewEngine(ctx, database, workerEngineConfig(cfg))
				defer engine.Close()
				if !tc.pending {
					engine.RecordStartupReconciled(sync.SyncStats{}, nil)
				}
				ingestion := &daemonIngestion{paused: tc.idle}
				done := make(chan struct{})
				go func() {
					defer close(done)
					startArchiveAudit(ctx, cfg, engine, database, lock, nil, nil, nil, ingestion, battery.Load)
				}()
				if tc.idle {
					first := archiveAuditInterval
					if tc.stale {
						first = archiveAuditRetryInitial
					}
					synctest.Sleep(first)
					synctest.Wait()
					assert.Empty(t, attempts, "the due audit waits for collection to resume")
					ingestion.mu.Lock()
					ingestion.paused = false
					ingestion.mu.Unlock()
					synctest.Wait()
				}
				if tc.battery && !tc.stale {
					first := archiveAuditInterval
					if tc.batteryAfterStartup {
						first = archiveAuditRetryInitial
					}
					synctest.Sleep(first + 2*vectors.BatteryRecheckInterval)
					synctest.Wait()
					assert.Empty(t, attempts, "routine audit must wait on battery")
					if tc.batteryAfterStartup {
						engine.RecordStartupReconciled(sync.SyncStats{}, nil)
					}
					battery.Store(false)
				}
				synctest.Sleep(tc.want.delay - time.Since(started))
				synctest.Wait()
				require.Len(t, attempts, 1)
				assert.Equal(t, tc.want, <-attempts)
				cancel()
				<-done
			})
		})
	}
}

func TestStartArchiveAuditPendingSyncBacksOffToDaily(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := clitest.ConfigWithClaudeFixture(t)
		database, lock := openTestWriteDB(t, cfg)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		engine := sync.NewEngine(ctx, database, workerEngineConfig(cfg))
		defer engine.Close()
		attempts := make(chan time.Time, 1)
		restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
			if req.Mode == "sync" {
				attempts <- time.Now()
			}
			return workerResult{}, errors.New("worker stopped")
		})
		defer restore()
		done := make(chan struct{})
		go func() {
			defer close(done)
			startArchiveAudit(ctx, cfg, engine, database, lock, nil, nil, nil, nil, nil)
		}()
		previous := time.Now()
		for _, delay := range []time.Duration{time.Hour, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
			next := <-attempts
			assert.Equal(t, delay, next.Sub(previous))
			previous = next
		}
		cancel()
		<-done
	})
}

// TestArchiveAuditLoopStopsOnContextCancel guards the shutdown path: a cancelled
// context ends the loop without running an audit.
func TestArchiveAuditLoopStopsOnContextCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	audited := false
	runArchiveAuditLoop(ctx, archiveAuditInterval,
		func(context.Context, time.Duration) bool { return false },
		func(context.Context) bool { audited = true; return true },
	)
	assert.False(t, audited, "a cancelled context must stop the loop before auditing")
}

// TestSyncWorkerAuditModeRunsSyncPass confirms the audit worker mode performs a
// full authoritative pass over the archive and emits an ok terminal result.
func TestSyncWorkerAuditModeRunsSyncPass(t *testing.T) {
	t.Parallel()
	cfg := clitest.ConfigWithClaudeFixture(t)
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "audit"}, &out))
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "ok", result.Status)
	assert.True(t, result.DiscoveryComplete)
	assert.Equal(t, 3, result.Synced)
}

// TestSyncWorkerAuditMarksMissedSourceMissing is the audit's safety-net
// regression: a source file deleted while no watcher was running must be
// marked missing by the daily audit, with the session left browsable in the
// persistent archive.
func TestSyncWorkerAuditMarksMissedSourceMissing(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	claudeDir := cfg.AgentDirs[parser.AgentClaude][0]
	deletedPath := filepath.Join(claudeDir, "-home-proj0", "session0.jsonl")
	hashKey := deletedPath + "?source_hash=unchanged"
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{hashKey: 123}))
	engine.Close()
	require.NoError(t, database.Close())

	// Delete one source with no watcher running: only the audit can notice.
	require.NoError(t, os.Remove(deletedPath))

	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "audit"}, &out))
	result := decodeSingleResult(t, &out)
	assert.Equal(t, "ok", result.Status)
	assert.Equal(t, 1, result.Tombstoned,
		"the audit must report the source-state change the watcher missed")

	database, err = archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	defer database.Close()
	var visible, sourceMissing, total int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL",
	).Scan(&visible))
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM sessions WHERE source_missing_at IS NOT NULL",
	).Scan(&sourceMissing))
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM sessions",
	).Scan(&total))
	assert.Equal(t, 3, visible, "a missing source must not hide its session")
	assert.Equal(t, 1, sourceMissing, "the audit must record the missing source")
	assert.Equal(t, 3, total, "source reconciliation must preserve every archived row")
	persistedSkips, err := database.LoadSkippedFiles(t.Context())
	require.NoError(t, err)
	assert.NotContains(t, persistedSkips, hashKey,
		"the audit worker must durably remove the tombstoned source's hash key")
}

func TestWorkerResultHasSessionChangesSeesMetadataOnlyStats(t *testing.T) {
	t.Parallel()
	assert.False(t, workerResultHasSessionChanges(workerResult{}))
	assert.True(t, workerResultHasSessionChanges(workerResult{Synced: 1}))
	assert.True(t, workerResultHasSessionChanges(workerResult{Tombstoned: 1}))

	cwdOnly := workerResult{Stats: &sync.SyncStats{CwdUpdated: 1}}
	assert.True(t, workerResultHasSessionChanges(cwdOnly),
		"a cwd-only audit pass must still notify SSE clients")

	linksOnly := workerResult{Stats: &sync.SyncStats{LinksUpdated: 1}}
	assert.True(t, workerResultHasSessionChanges(linksOnly),
		"a link-only audit pass must still notify SSE clients")
}

func TestArchiveAuditRecoveryWaitsForMissingSourceCheck(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, errors.New("startup gap failed"))
	failAudit := true
	restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		if req.Mode == "audit" && failAudit {
			return workerResult{Status: "failed"}, &workerReportedError{detail: "missing source check failed"}
		}
		return workerResult{Status: "ok", DiscoveryComplete: true}, nil
	})
	defer restore()
	require.Error(t, runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil))
	assert.False(t, engine.StartupReconciled())
	failAudit = false
	require.NoError(t, runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil))
	assert.True(t, engine.StartupReconciled())
}

func TestArchiveAuditQueuesFailedSourceRetry(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	var batches []filewatch.WatchBatch
	engineCfg := workerEngineConfig(cfg)
	engineCfg.OnRebuildDeferred = func(batch filewatch.WatchBatch) bool { batches = append(batches, batch); return true }
	engine := sync.NewEngine(t.Context(), database, engineCfg)
	t.Cleanup(engine.Close)
	engine.RecordStartupReconciled(sync.SyncStats{}, nil)
	restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		require.Equal(t, "audit", req.Mode)
		return workerResult{Status: "failed", DiscoveryComplete: true, Failed: 1, OnlyFileFailures: true, FileRetry: filewatch.WatchBatch{Paths: []string{"failed"}}}, &workerReportedError{detail: "failed source"}
	})
	defer restore()
	_ = runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)
	assert.Equal(t, []filewatch.WatchBatch{{Paths: []string{"failed"}}}, batches)
}

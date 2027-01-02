package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// openTestWriteDB opens a writable DB and acquires the write-owner lock for cfg,
// cleaning both up at test end.
func openTestWriteDB(t *testing.T, cfg config.Config) (*archivedb.DB, *runtimestate.WriteOwnerLock) {
	t.Helper()
	database, lock, err := daemonctl.OpenWriteDB(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { daemonctl.CloseWriteDB(database, lock) })
	return database, lock
}

// writeOneSession attempts a single write through the DB writer pool.
func writeOneSession(ctx context.Context, database *archivedb.DB) error {
	return database.UpsertSession(ctx, db.Session{
		ID:      "worker-pass-write",
		Project: "handoff",
		Machine: "local",
		Agent:   "claude",
	})
}

// stubLaunchSyncWorker swaps the launchSyncWorker seam for a test double and
// restores it when the returned func runs.
func stubLaunchSyncWorker(
	t *testing.T,
	fn func(
		context.Context, config.Config, syncWorkerRequest, func(workerLine),
	) (workerResult, error),
) func() {
	t.Helper()
	prev := launchSyncWorker
	launchSyncWorker = fn
	return func() { launchSyncWorker = prev }
}

// stubCloseWriterFailure swaps the closeWriterForHandoff seam for a double
// that reproduces the drain-timeout failure posture — the writer really is
// closed (barrier active, this process keeps the flock) and an error is
// returned — restoring the seam when the returned func runs.
func stubCloseWriterFailure(t *testing.T) func() {
	t.Helper()
	prev := closeWriterForHandoff
	closeWriterForHandoff = func(d *archivedb.DB) error {
		if err := d.CloseWriter(); err != nil {
			return err
		}
		return errors.New("writer connection still in use after close")
	}
	return func() { closeWriterForHandoff = prev }
}

func TestRunWorkerWritePassRecoversWriterWhenCloseFails(t *testing.T) {
	for _, mode := range []string{"audit", "resync build"} {
		t.Run(mode, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			database, lock := openTestWriteDB(t, cfg)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
			defer engine.Close()
			restoreClose := stubCloseWriterFailure(t)
			defer restoreClose()
			calls := 0
			restoreLaunch := stubLaunchSyncWorker(t, func(context.Context, config.Config, syncWorkerRequest, func(workerLine)) (workerResult, error) {
				calls++
				return workerResult{}, errors.New("worker must not launch")
			})
			defer restoreLaunch()
			var err error
			if mode == "audit" {
				_, err = runWorkerWritePass(t.Context(), t.Context(), cfg, engine, database, lock, mode, nil)
			} else {
				ready := make(chan struct{})
				var spawnFailed bool
				_, err, spawnFailed = runWorkerResyncBuild(t.Context(), t.Context(), cfg, engine, database, nil, true, ready)
				select {
				case <-ready:
				default:
					require.FailNow(t, "early failure must release HTTP startup")
				}
				assert.False(t, spawnFailed)
			}
			require.ErrorContains(t, err, "close writer for "+mode)
			assert.Zero(t, calls)
			runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir, "failed close must keep ownership")
			assert.NoError(t, writeOneSession(t.Context(), database), "writes must recover without restart")
		})
	}
}

func TestRunWorkerWritePassYieldsWriteOwnership(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, request syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		assert.Equal(t, "audit", mode)
		runtimetest.RequireWriteOwnerLockReleased(t, cfg.DataDir, "flock released before spawn")
		return workerResult{Status: "ok", DiscoveryComplete: true}, nil
	})
	defer restore()

	result, err := runWorkerWritePass(
		t.Context(), t.Context(), cfg, engine, database, lock, "audit", nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "ok", result.Status)
	runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir, "flock reacquired after the worker")
	assert.NoError(t, writeOneSession(t.Context(), database), "writer reopened")
}

func scopedConversationArchive(t *testing.T) (config.Config, *archivedb.DB, *runtimestate.WriteOwnerLock) {
	t.Helper()
	cfg := clitest.ConfigWithClaudeFixture(t)
	cfg.DataDir = clitest.DataDir(t)
	cfg.DBPath = filepath.Join(cfg.DataDir, "sessions.db")
	seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
	require.NoError(t, seed.UpsertSession(t.Context(), db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, seed.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "user", Content: "saved message", SourceUUID: "message-a"}}))
	require.NoError(t, seed.Close())
	clitest.PromoteScopedUpgrade(t, cfg.DBPath)
	database, lock := openTestWriteDB(t, cfg)
	return cfg, database, lock
}

func TestConversationExportDuringScopedWorkerHandoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
		fail    bool
	}{
		{name: "no export index"},
		{name: "pending visible text update", pending: true},
		{name: "visible text update fails", pending: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, database, lock := scopedConversationArchive(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
			defer engine.Close()
			if tc.pending {
				_, err := database.EnsureConversationExportInitialized(t.Context())
				require.NoError(t, err)
				raw, err := sql.Open("sqlite3", cfg.DBPath)
				require.NoError(t, err)
				_, err = raw.ExecContext(t.Context(), `INSERT INTO archive_metadata(key, value) VALUES ('conversation_visible_backfill_pending', '1')`)
				defer raw.Close()
				require.NoError(t, err)
				if tc.fail {
					_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER fail_visible_backfill BEFORE DELETE ON archive_metadata
				WHEN OLD.key = 'conversation_visible_backfill_pending'
				BEGIN SELECT RAISE(ABORT, 'visible backfill failed'); END`)
					require.NoError(t, err)
				}
			}

			called := false
			restore := stubLaunchSyncWorker(t, func(ctx context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
				called = true
				if !tc.pending {
					return workerResult{Status: "ok", DiscoveryComplete: true}, nil
				}
				page, err := database.ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{TextMode: "visible"})
				if tc.fail {
					assert.ErrorIs(t, err, db.ErrWriterClosed)
					return workerResult{Status: "ok", DiscoveryComplete: true}, nil
				}
				require.NoError(t, err)
				require.Len(t, page.Changes, 1)
				assert.Equal(t, "chat", page.Changes[0].SessionID)
				return workerResult{Status: "ok", DiscoveryComplete: true}, nil
			})
			defer restore()
			_, err := runWorkerWritePass(t.Context(), t.Context(), cfg, engine, database, lock, "startup", nil)
			require.NoError(t, err)
			assert.True(t, called)
			if !tc.pending {
				active, err := database.ConversationExportActive(t.Context())
				require.NoError(t, err)
				assert.False(t, active)
			}
		})
	}
}

// TestRunWorkerWritePassReloadsSkipCacheBeforeReleasingLock checks the durable
// skip-cache reload before the pass's exclusive section returns. A reload
// after unlocking could let a queued watcher persist stale entries again.
func TestRunWorkerWritePassReloadsSkipCacheBeforeReleasingLock(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	hashKey := filepath.Join(t.TempDir(), "session.jsonl") + "?source_hash=unchanged"
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{hashKey: 123}))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()
	require.Contains(t, engine.SnapshotSkipCache(), hashKey)

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, workerCfg config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		// The worker durably deletes the entry, exactly like a tombstoning
		// audit pass.
		workerDB, err := archivedb.Wrap(db.Open(t.Context(), workerCfg.DBPath))
		require.NoError(t, err)
		require.NoError(t, workerDB.ReplaceSkippedFiles(t.Context(), map[string]int64{}))
		require.NoError(t, workerDB.Close())
		return workerResult{
			Status: "ok", Tombstoned: 1, DiscoveryComplete: true,
		}, nil
	})
	defer restore()

	_, err := runWorkerWritePassExclusive(
		t.Context(), t.Context(), cfg, engine, database, lock,
		"audit", nil, func(work func() error) error {
			return engine.RunExclusive(func() error {
				err := work()
				assert.NotContains(t, engine.SnapshotSkipCache(), hashKey,
					"the skip cache must be reloaded before the exclusive section returns")
				return err
			})
		},
	)
	require.NoError(t, err)
}

// TestRunWorkerWritePassKeepsSkipCacheOnSpawnFailure pins the reload gate: when
// no worker ever ran, the archive was not touched, so the daemon's in-memory
// skip state (which may be ahead of the last persisted snapshot) must be kept
// rather than clobbered by a reload.
func TestRunWorkerWritePassKeepsSkipCacheOnSpawnFailure(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	hashKey := filepath.Join(t.TempDir(), "session.jsonl") + "?source_hash=unchanged"
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{hashKey: 123}))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()
	require.Contains(t, engine.SnapshotSkipCache(), hashKey)
	// Make the durable snapshot lag the in-memory state, as after a failed
	// persist: a reload here would wrongly drop the in-memory entry.
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{}))

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		return workerResult{}, fmt.Errorf("%w: starting process: boom", errWorkerSpawn)
	})
	defer restore()

	_, err := runWorkerWritePass(
		t.Context(), t.Context(), cfg, engine, database, lock,
		"audit", nil,
	)
	require.ErrorIs(t, err, errWorkerSpawn)
	assert.Contains(t, engine.SnapshotSkipCache(), hashKey,
		"a pass whose worker never ran must not reload away in-memory skip state")
}

func TestRunWorkerWritePassReacquiresOnWorkerFailure(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()

	workerErr := errors.New("worker boom")
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		return workerResult{Status: "failed"}, workerErr
	})
	defer restore()

	result, err := runWorkerWritePass(
		t.Context(), t.Context(), cfg, engine, database, lock, "audit", nil,
	)
	require.Error(t, err)
	require.ErrorIs(t, err, workerErr, "worker error must propagate")
	assert.Equal(t, "failed", result.Status)
	runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir,
		"flock reacquired even after worker failure")
	assert.NoError(t, writeOneSession(t.Context(), database),
		"writer reopened even after worker failure")
}

func TestRunWorkerWritePassRetriesReacquireUntilLockFree(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()

	prevInitial, prevMax := reacquireBackoffInitial, reacquireBackoffMax
	reacquireBackoffInitial = 5 * time.Millisecond
	reacquireBackoffMax = 20 * time.Millisecond
	defer func() {
		reacquireBackoffInitial, reacquireBackoffMax = prevInitial, prevMax
	}()

	retrying := make(chan struct{}, 1)
	originalLog := log.Writer()
	log.SetOutput(clitest.ObservedOutput{Writer: originalLog, Observe: func(p []byte) {
		if bytes.Contains(p, []byte("reacquire write lock after")) {
			select {
			case retrying <- struct{}{}:
			default:
			}
		}
	}})
	t.Cleanup(func() { log.SetOutput(originalLog) })
	closeErr := make(chan error, 1)
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		// The daemon released the flock for the pass; a contender grabs it and
		// holds it until the first reacquire failure is observed, then releases
		// so the retry loop must recover instead of stranding the writer.
		contender, err := runtimestate.TryAcquireWriteOwnerLock(cfg.DataDir)
		require.NoError(t, err, "contender takes the freed lock")
		go func() {
			<-retrying
			closeErr <- contender.Close()
		}()
		return workerResult{Status: "ok", DiscoveryComplete: true}, nil
	})
	defer restore()

	result, err := runWorkerWritePass(
		t.Context(), t.Context(), cfg, engine, database, lock, "audit", nil,
	)
	require.NoError(t, err, "pass recovers once the contender releases the lock")
	require.NoError(t, <-closeErr, "contender released the lock cleanly")
	assert.Equal(t, "ok", result.Status)
	runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir, "flock eventually reacquired")
	assert.NoError(t, writeOneSession(t.Context(), database), "writer reopened after recovery")
}

// TestRunWorkerSyncPassRecordsSyncBookkeeping pins SyncThenRun parity for the
// worker-backed foreground sync: the full SyncStats payload reaches the
// caller, last-sync state feeds /sync/status, startup is reconciled, and the
// "sync" event is emitted for subscribers.
func TestRunWorkerSyncPassRecordsSyncBookkeeping(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	em := &clitest.ScopedEmitter{Scopes: make(chan string, 4)}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{Emitter: em})
	defer engine.Close()

	workerStats := sync.SyncStats{
		TotalSessions:  5,
		Synced:         3,
		OrphanedCopied: 2,
		Warnings:       []string{"one warning"},
	}
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, request syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		assert.Equal(t, "sync", mode)
		assert.True(t, request.Startup)
		return workerResult{
			Status: "ok", Synced: 3, DiscoveryComplete: true,
			Stats: &workerStats,
		}, nil
	})
	defer restore()

	stats, ran, err := runWorkerSyncPass(
		t.Context(), t.Context(), cfg, engine, database, lock, false, nil,
	)
	require.NoError(t, err)
	assert.True(t, ran)
	assert.Equal(t, 5, stats.TotalSessions,
		"the full SyncStats payload must survive the worker protocol")
	assert.Equal(t, 2, stats.OrphanedCopied)
	assert.Equal(t, []string{"one warning"}, stats.Warnings)
	assert.False(t, engine.LastSync().IsZero(),
		"last-sync state must reflect the worker-backed pass")
	assert.Equal(t, stats, engine.LastSyncStats())
	assert.True(t, engine.StartupReconciled())
	require.Len(t, em.Scopes, 2)
	assert.Equal(t, "sessions", <-em.Scopes)
	assert.Equal(t, "sync", <-em.Scopes)
}

func TestRunForegroundWorkerSyncPassRejectsBusyEngineBeforeWorkerLaunch(
	t *testing.T,
) {
	engine := sync.NewEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{})
	t.Cleanup(engine.Close)
	entered := make(chan struct{})
	release := make(chan struct{}, 1)
	defer func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}()
	done := make(chan error, 1)
	go func() {
		done <- engine.RunExclusive(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		require.FailNow(t, "first exclusive sync did not acquire the lock")
	}
	restore := stubLaunchSyncWorker(t, func(
		context.Context, config.Config, syncWorkerRequest, func(workerLine),
	) (workerResult, error) {
		return workerResult{}, errors.New("busy foreground sync must not launch another worker")
	})
	defer restore()

	_, ran, err := runForegroundWorkerSyncPass(
		t.Context(), t.Context(), config.Config{}, engine, nil, nil, nil,
	)

	require.ErrorIs(t, err, sync.ErrSyncInProgress)
	assert.False(t, ran)
	release <- struct{}{}
	require.NoError(t, <-done)
}

func TestRunForegroundWorkerSyncPassPublishesAndClearsWorkerProgress(
	t *testing.T,
) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	t.Cleanup(engine.Close)
	progressSeen := make(chan struct{})
	release := make(chan struct{}, 1)
	defer func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}()
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, onLine func(workerLine),
	) (workerResult, error) {
		onLine(workerLine{Progress: &sync.Progress{
			Phase: sync.PhaseSyncing, SessionsTotal: 4, SessionsDone: 1,
		}})
		close(progressSeen)
		<-release
		return workerResult{Status: "ok", DiscoveryComplete: true}, nil
	})
	defer restore()
	type passResult struct {
		ran bool
		err error
	}
	done := make(chan passResult, 1)
	go func() {
		_, ran, err := runForegroundWorkerSyncPass(
			t.Context(), t.Context(), cfg, engine, database, lock,
			func(workerLine) {},
		)
		done <- passResult{ran: ran, err: err}
	}()
	select {
	case <-progressSeen:
	case <-time.After(time.Second):
		require.FailNow(t, "worker did not publish progress")
	}

	current, active := engine.CurrentProgress()
	require.True(t, active,
		"daemon health must observe progress from the worker process")
	assert.Equal(t, sync.PhaseSyncing, current.Phase)
	assert.Equal(t, 4, current.SessionsTotal)
	assert.Equal(t, 1, current.SessionsDone)
	assert.False(t, current.StartedAt.IsZero())
	assert.False(t, current.UpdatedAt.IsZero())

	release <- struct{}{}
	result := <-done
	require.NoError(t, result.err)
	assert.True(t, result.ran)
	_, active = engine.CurrentProgress()
	assert.False(t, active,
		"completed worker pass must clear daemon-visible progress")
}

func TestRunWorkerResyncBuildHonorsRequiredOnly(t *testing.T) {
	for _, tc := range []struct {
		name                string
		stale, full, launch bool
	}{
		{name: "current"},
		{name: "stale", stale: true, launch: true},
		{name: "explicit full on current archive", full: true, launch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
			require.NoError(t, seed.Close())
			if tc.stale {
				clitest.MarkArchiveStale(t, cfg.DBPath)
			}
			database, _ := openTestWriteDB(t, cfg)
			engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
			t.Cleanup(engine.Close)
			launched := false
			sentinel := errors.New("build stopped")
			restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
				launched = true
				assert.False(t, request.Startup)
				return workerResult{}, sentinel
			})
			defer restore()
			_, err, spawnFailed := runWorkerResyncBuild(t.Context(), t.Context(), cfg, engine, database, nil, tc.full, nil)
			if tc.launch {
				require.ErrorIs(t, err, sentinel)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.launch, launched)
			assert.False(t, spawnFailed)
			assert.False(t, database.WriterClosed())
		})
	}
}

func TestStartupRebuildFailurePassesStartupAndReleasesWriter(t *testing.T) {
	for _, outcome := range []string{"failed", "aborted", "unlaunchable"} {
		t.Run(outcome, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			cfg.Host = "127.0.0.1"
			seed, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
			require.NoError(t, err)
			dbtest.SeedSessionWithMessages(t, seed, "retained", "project", []db.Message{dbtest.UserMsg("retained", 0, "retained transcript")})
			require.NoError(t, seed.Close())
			clitest.MarkArchiveStale(t, cfg.DBPath)
			database, _ := openTestWriteDB(t, cfg)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{DeferStartupMaintenance: true})
			t.Cleanup(engine.Close)
			release := make(chan struct{})
			sentinel := errors.New("worker stopped")
			if outcome == "unlaunchable" {
				sentinel = errWorkerSpawn
			}
			defer stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
				assert.Equal(t, "resync-build", request.Mode)
				assert.True(t, request.Startup)
				<-release
				return workerResult{Status: outcome}, sentinel
			})()
			ready, done := make(chan struct{}), make(chan error, 1)
			closing, allowClose := make(chan struct{}), make(chan struct{})
			originalClose := closeWriterForHandoff
			closeWriterForHandoff = func(database *archivedb.DB) error {
				close(closing)
				<-allowClose
				return originalClose(database)
			}
			defer func() { closeWriterForHandoff = originalClose }()
			go func() {
				_, err, _ := runWorkerResyncBuild(t.Context(), t.Context(), cfg, engine, database, nil, false, ready)
				done <- err
			}()
			<-closing
			select {
			case <-ready:
				assert.Fail(t, "HTTP readiness preceded the write barrier")
			default:
			}
			close(allowClose)
			<-ready
			require.True(t, database.WriterClosed())
			close(release)
			require.ErrorIs(t, <-done, sentinel)
			requireStartupMaintenanceReleased(t, engine)
			require.NoError(t, writeOneSession(t.Context(), database))
			written, err := database.GetSession(t.Context(), "worker-pass-write")
			require.NoError(t, err)
			require.NotNil(t, written)
			assert.Equal(t, "handoff", written.Project)
		})
	}
}

func TestRunWorkerResyncBuildPublishesAndClearsWorkerProgress(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, _ := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	t.Cleanup(engine.Close)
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
	sentinel := errors.New("resync worker stopped")
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, request syncWorkerRequest, onLine func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		assert.Equal(t, "resync-build", mode)
		close(workerStarted)
		<-emitProgress
		onLine(workerLine{Progress: &sync.Progress{
			Phase: sync.PhaseSyncing, SessionsTotal: 8, SessionsDone: 3,
		}})
		close(progressSeen)
		<-release
		return workerResult{}, sentinel
	})
	defer restore()
	type buildResult struct {
		err         error
		spawnFailed bool
	}
	done := make(chan buildResult, 1)
	go func() {
		_, err, spawnFailed := runWorkerResyncBuild(
			t.Context(), t.Context(), cfg, engine, database, nil, true, nil,
		)
		done <- buildResult{err: err, spawnFailed: spawnFailed}
	}()
	select {
	case <-workerStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "resync worker did not start")
	}

	current, active := engine.CurrentProgress()
	require.True(t, active,
		"daemon health must observe resync before its first worker update")
	assert.Equal(t, sync.PhasePreparingResync, current.Phase)
	assert.False(t, current.StartedAt.IsZero())
	assert.False(t, current.UpdatedAt.IsZero())

	emitProgress <- struct{}{}
	select {
	case <-progressSeen:
	case <-time.After(time.Second):
		require.FailNow(t, "resync worker did not publish progress")
	}
	current, active = engine.CurrentProgress()
	require.True(t, active,
		"daemon health must receive progress from the resync worker")
	assert.Equal(t, sync.PhaseSyncing, current.Phase)
	assert.Equal(t, 8, current.SessionsTotal)
	assert.Equal(t, 3, current.SessionsDone)

	release <- struct{}{}
	result := <-done
	require.ErrorIs(t, result.err, sentinel)
	assert.False(t, result.spawnFailed)
	_, active = engine.CurrentProgress()
	assert.False(t, active,
		"completed resync worker must clear daemon-visible progress")
}

// TestRunWorkerSyncPassNoWorkerRecordsNothing pins first-attempt semantics for
// every failure mode in which no worker process ran: a pre-launch writer-close
// failure, a pre-launch lock-release failure, and a spawn failure. The pass
// must report ran=false, record no startup reconciliation or last-sync state,
// keep the OnStartupReconciled callback (watcher dispatch) closed, and leave
// the archive writable so a retry or in-process fallback can run the first
// real attempt.
func TestRunWorkerSyncPassNoWorkerRecordsNothing(t *testing.T) {
	tests := []struct {
		name        string
		failClose   bool
		failRelease bool
		failSpawn   bool
		wantErrIs   error
		wantErrText string
	}{
		{
			name:        "writer close failure",
			failClose:   true,
			wantErrIs:   errWorkerHandoff,
			wantErrText: "close writer for sync pass",
		},
		{
			name:        "lock release failure",
			failRelease: true,
			wantErrIs:   errWorkerHandoff,
			wantErrText: "release write lock for sync pass",
		},
		{
			name:      "spawn failure",
			failSpawn: true,
			wantErrIs: errWorkerSpawn,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			database, lock := openTestWriteDB(t, cfg)
			reconciled := make(chan error, 1)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				OnStartupReconciled: func(_ sync.SyncStats, err error) {
					reconciled <- err
				},
			})
			defer engine.Close()

			restoreClose := func() {}
			if tt.failClose {
				restoreClose = stubCloseWriterFailure(t)
			}
			defer restoreClose()
			passLock := lock
			if tt.failRelease {
				// A nil inner flock makes Release fail after the writer close
				// succeeded; the daemon's real flock stays held throughout.
				passLock = &runtimestate.WriteOwnerLock{}
			}
			restoreLaunch := stubLaunchSyncWorker(t, func(
				context.Context, config.Config, syncWorkerRequest, func(workerLine),
			) (workerResult, error) {
				if tt.failSpawn {
					return workerResult{}, fmt.Errorf(
						"%w: starting process: boom", errWorkerSpawn,
					)
				}
				return workerResult{}, errors.New("worker must not launch after a pre-launch handoff failure")
			})
			defer restoreLaunch()

			stats, ran, err := runWorkerSyncPass(
				t.Context(), t.Context(), cfg, engine,
				database, passLock, false, nil,
			)
			require.ErrorIs(t, err, tt.wantErrIs)
			if tt.wantErrText != "" {
				require.ErrorContains(t, err, tt.wantErrText)
			}
			assert.False(t, ran, "no worker ran, so the pass must report ran=false")
			assert.False(t, engine.PendingSubagentLinks(), "no worker ran to leave unfinished links")
			assert.Equal(t, sync.SyncStats{}, stats,
				"a pass without a worker must not synthesize stats")
			assert.False(t, engine.StartupReconciled(),
				"startup must stay unreconciled when no worker ran")
			assert.True(t, engine.LastSync().IsZero(),
				"no last-sync bookkeeping without a worker")
			assert.Equal(t, sync.SyncStats{}, engine.LastSyncStats(),
				"no last-sync stats without a worker")
			select {
			case cbErr := <-reconciled:
				require.FailNowf(t, "startup must not be acknowledged when no worker ran",
					"callback fired with: %v", cbErr)
			default:
			}
			runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir,
				"the daemon must keep write ownership across the failed pass")
			require.NoError(t, writeOneSession(t.Context(), database),
				"writes must recover without a daemon restart")

			// First-attempt semantics survive: a later pass over the intact
			// state runs the worker and records reconciliation normally.
			restoreClose()
			restoreLaunch()
			restoreRetry := stubLaunchSyncWorker(t, func(
				context.Context, config.Config, syncWorkerRequest, func(workerLine),
			) (workerResult, error) {
				return workerResult{Status: "ok", DiscoveryComplete: true}, nil
			})
			defer restoreRetry()
			_, ran, err = runWorkerSyncPass(
				t.Context(), t.Context(), cfg, engine,
				database, lock, false, nil,
			)
			require.NoError(t, err)
			assert.True(t, ran, "the retry runs the first real worker pass")
			assert.True(t, engine.StartupReconciled(),
				"the successful retry must reconcile startup")
			select {
			case cbErr := <-reconciled:
				require.NoError(t, cbErr,
					"the retry acknowledges startup without a prior failed attempt")
			default:
				require.FailNow(t, "a successful retry must acknowledge startup")
			}
		})
	}
}

// TestRunWorkerSyncPassWorkerFailureStillRecords pins the ran-and-failed path:
// a worker that launched and reported failure is surfaced as-is — ran stays
// true, last-sync stats carry the aborted pass, and the startup attempt is
// acknowledged (with its error) rather than re-run.
func TestRunWorkerSyncPassWorkerFailureStillRecords(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	reconciled := make(chan error, 1)
	em := &clitest.ScopedEmitter{Scopes: make(chan string, 2)}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		Emitter: em,
		OnStartupReconciled: func(_ sync.SyncStats, err error) {
			reconciled <- err
		},
	})
	defer engine.Close()

	workerErr := errors.New("worker boom")
	restore := stubLaunchSyncWorker(t, func(
		context.Context, config.Config, syncWorkerRequest, func(workerLine),
	) (workerResult, error) {
		return workerResult{Status: "failed", Tombstoned: 1}, workerErr
	})
	defer restore()

	stats, ran, err := runWorkerSyncPass(
		t.Context(), t.Context(), cfg, engine, database,
		lock, false, nil,
	)
	require.ErrorIs(t, err, workerErr)
	assert.True(t, ran, "a worker that launched and failed still ran")
	assert.True(t, stats.Aborted,
		"an incomplete worker pass must surface as aborted stats")
	assert.Equal(t, stats, engine.LastSyncStats(),
		"the failed pass must reach last-sync bookkeeping")
	require.Len(t, em.Scopes, 2)
	assert.Equal(t, "sessions", <-em.Scopes)
	assert.Equal(t, "sync", <-em.Scopes)
	select {
	case cbErr := <-reconciled:
		require.ErrorIs(t, cbErr, workerErr,
			"the startup attempt is acknowledged with the worker's error")
	default:
		require.FailNow(t, "a worker that ran must acknowledge the startup attempt")
	}
}

// TestWorkerNeverRanClassifiesFallbackErrors pins the caller-side fallback
// gate: only failures in which no worker process ran — spawn and pre-launch
// handoff — may trigger the in-process fallback; a worker that ran and failed
// must be surfaced without re-running.
func TestWorkerNeverRanClassifiesFallbackErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{
			name: "spawn failure",
			err:  fmt.Errorf("%w: starting process: boom", errWorkerSpawn),
			want: true,
		},
		{
			name: "pre-launch handoff failure",
			err:  fmt.Errorf("%w: close writer for sync pass: boom", errWorkerHandoff),
			want: true,
		},
		{
			name: "worker ran and failed",
			err:  errors.New("sync worker pass reported failed"),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, workerNeverRan(tt.err))
		})
	}
}

// TestRunWorkerSyncPassLockHeldRecheckSkipsDuplicate is the regression for the
// deferred-startup race: the timer fires while a foreground worker pass is
// still running, so the pre-lock StartupReconciled check reads false. The
// foreground pass records reconciliation before releasing the exclusive lock,
// and the deferred pass rechecks the gate while holding it, so exactly one
// archive-scale worker runs.
func TestRunWorkerSyncPassLockHeldRecheckSkipsDuplicate(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()

	launches := make(chan struct{}, 2)
	release := make(chan struct{})
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		launches <- struct{}{}
		<-release
		return workerResult{Status: "ok", Synced: 1, DiscoveryComplete: true}, nil
	})
	defer restore()

	require.False(t, engine.StartupReconciled(),
		"the deferred fallback's pre-lock gate must read false mid-race")

	type passOutcome struct {
		ran bool
		err error
	}
	foreground := make(chan passOutcome, 1)
	go func() {
		_, ran, err := runWorkerSyncPass(
			t.Context(), t.Context(), cfg, engine, database, lock, false, nil,
		)
		foreground <- passOutcome{ran: ran, err: err}
	}()
	<-launches // the foreground worker is running and holds the exclusive lock

	exclusiveEntered := make(chan struct{})
	deferred := make(chan passOutcome, 1)
	go func() {
		_, ran, err := runWorkerSyncPassExclusive(
			t.Context(), t.Context(), cfg, engine, database, lock, true, nil,
			func(work func() error) error { close(exclusiveEntered); return engine.RunExclusive(work) },
			nil,
		)
		deferred <- passOutcome{ran: ran, err: err}
	}()
	// Let the deferred pass reach the exclusive lock before the foreground
	// worker finishes, then release the worker.
	<-exclusiveEntered
	close(release)

	fg := <-foreground
	require.NoError(t, fg.err)
	assert.True(t, fg.ran)
	df := <-deferred
	require.NoError(t, df.err)
	assert.False(t, df.ran,
		"the deferred pass must skip after the foreground pass reconciled startup")
	assert.Empty(t, launches,
		"exactly one archive-scale worker may launch across the race")
	runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir, "flock restored after both passes")
	assert.NoError(t, writeOneSession(t.Context(), database), "writer restored after both passes")
}

func TestRunWorkerWritePassRecoversLockAfterRequestCancel(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()

	prevInitial, prevMax := reacquireBackoffInitial, reacquireBackoffMax
	reacquireBackoffInitial = 5 * time.Millisecond
	reacquireBackoffMax = 20 * time.Millisecond
	defer func() {
		reacquireBackoffInitial, reacquireBackoffMax = prevInitial, prevMax
	}()

	ctx, cancel := context.WithCancel(t.Context())
	retrying := make(chan struct{}, 1)
	originalLog := log.Writer()
	log.SetOutput(clitest.ObservedOutput{Writer: originalLog, Observe: func(p []byte) {
		if bytes.Contains(p, []byte("reacquire write lock after")) {
			select {
			case retrying <- struct{}{}:
			default:
			}
		}
	}})
	t.Cleanup(func() { log.SetOutput(originalLog) })
	closeErr := make(chan error, 1)
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		// The client disconnects mid-pass while a contender briefly holds the
		// freed lock: recovery must still reacquire and reopen the writer.
		contender, err := runtimestate.TryAcquireWriteOwnerLock(cfg.DataDir)
		require.NoError(t, err, "contender takes the freed lock")
		cancel()
		go func() {
			<-retrying
			closeErr <- contender.Close()
		}()
		return workerResult{Status: "ok", DiscoveryComplete: true}, nil
	})
	defer restore()

	result, err := runWorkerWritePass(
		ctx, t.Context(), cfg, engine, database, lock, "sync", nil,
	)
	require.NoError(t, err,
		"recovery must survive request cancellation during contention")
	require.NoError(t, <-closeErr, "contender released the lock cleanly")
	assert.Equal(t, "ok", result.Status)
	runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir,
		"flock reacquired despite cancelled request")
	assert.NoError(t, writeOneSession(t.Context(), database),
		"writer reopened despite cancelled request")
}

func TestReacquireWriteOwnerLockStopsOnContextCancel(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	_, lock := openTestWriteDB(t, cfg)
	require.NoError(t, lock.Release())

	prevInitial := reacquireBackoffInitial
	reacquireBackoffInitial = time.Hour // never elapses within the test
	defer func() { reacquireBackoffInitial = prevInitial }()

	// A contender holds the lock so every reacquire attempt fails.
	contender, err := runtimestate.TryAcquireWriteOwnerLock(cfg.DataDir)
	require.NoError(t, err)
	defer func() { assert.NoError(t, contender.Close()) }()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = reacquireWriteOwnerLock(ctx, lock, "audit")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestReadWorkerResultRequiresExactlyOneResult(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantErr   string
		wantLines int
		wantKnown bool
	}{
		{
			name: "single result",
			input: `{"progress":{"phase":"syncing"}}` + "\n" +
				`{"result":{"status":"ok","discoveryComplete":true,"linkStateKnown":true}}` + "\n",
			wantLines: 2,
			wantKnown: true,
		},
		{
			name:      "zero results is a protocol failure",
			input:     `{"progress":{"phase":"syncing"}}` + "\n",
			wantErr:   "0 terminal results",
			wantLines: 1,
		},
		{
			name: "duplicate results is a protocol failure",
			input: `{"result":{"status":"ok","discoveryComplete":true,"linkStateKnown":true}}` + "\n" +
				`{"result":{"status":"ok","discoveryComplete":true,"linkStateKnown":true}}` + "\n",
			wantErr:   "2 terminal results",
			wantLines: 2,
		},
		{
			name: "malformed line is a protocol failure",
			input: "not json\n" +
				`{"result":{"status":"ok","discoveryComplete":true,"linkStateKnown":true}}` + "\n",
			wantErr:   "malformed",
			wantLines: 1,
		},
		{
			name: "read error after result cannot acknowledge links",
			input: `{"result":{"status":"ok","discoveryComplete":true,"linkStateKnown":true}}` + "\n" +
				strings.Repeat("x", workerLineMaxBytes+1),
			wantErr:   "token too long",
			wantLines: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen := 0
			result, err := readWorkerResult(
				strings.NewReader(tt.input),
				func(workerLine) { seen++ },
			)
			assert.Equal(t, tt.wantLines, seen, "forwarded line count")
			assert.Equal(t, tt.wantKnown, result.LinkStateKnown,
				"only a valid terminal result may acknowledge link state")
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "ok", result.Status)
			assert.True(t, result.DiscoveryComplete)
		})
	}
}

func TestWorkerHandoffRetainsLinksWhenWorkerCannotStartSync(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	defer engine.Close()
	engine.RetainSubagentLinkRetry(true)
	restore := stubLaunchSyncWorker(t, func(
		ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		var wire bytes.Buffer
		workerErr := runSyncWorkerContext(ctx, cfg, request, &wire)
		require.Error(t, workerErr)
		result, err := readWorkerResult(&wire, nil)
		require.NoError(t, err)
		require.NotNil(t, result.Stats, "early failure still carries synthetic stats")
		require.False(t, result.Stats.LinksPending)
		return result, workerErr
	})
	defer restore()
	_, err := runWorkerWritePass(t.Context(), t.Context(), cfg, engine, database, lock, "audit", nil)
	require.Error(t, err)
	assert.True(t, engine.PendingSubagentLinks(), "synthetic failure stats cannot clear unfinished repairs")
}

// TestOversizedWorkerOutputHelperProcess is the re-exec target for the
// oversized-output regression test. Gated by env, it emits a line beyond the
// parent's workerLineMaxBytes cap followed by far more output than any OS
// pipe buffer holds, then exits 0.
func TestOversizedWorkerOutputHelperProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGENTSVIEW_OVERSIZED_WORKER_HELPER") != "1" {
		return
	}
	w := bufio.NewWriter(os.Stdout)
	mustWrite := func(s string) {
		_, err := w.WriteString(s)
		require.NoError(t, err)
	}
	mustWrite(strings.Repeat("a", workerLineMaxBytes+1) + "\n")
	filler := strings.Repeat("b", 1024) + "\n"
	for range 512 {
		mustWrite(filler)
	}
	mustWrite(`{"result":{"status":"ok","discoveryComplete":true}}` + "\n")
	require.NoError(t, w.Flush())
	os.Exit(0)
}

// TestCollectWorkerResultOversizedLineDoesNotDeadlock pins the drain-before-
// Wait contract: an oversized line stops the scanner mid-stream, and the
// remaining child output must be discarded before Wait — otherwise the child
// blocks writing to the full stdout pipe, Wait blocks waiting for an exit
// that cannot happen, and the sync pass hangs until daemon shutdown.
func TestCollectWorkerResultOversizedLineDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(),
		os.Args[0], "-test.run=^TestOversizedWorkerOutputHelperProcess$",
	)
	cmd.Env = append(os.Environ(), "AGENTSVIEW_OVERSIZED_WORKER_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())

	type outcome struct {
		parseErr error
		waitErr  error
	}
	done := make(chan outcome, 1)
	go func() {
		_, parseErr, waitErr := collectWorkerResult(cmd, stdout, nil)
		done <- outcome{parseErr: parseErr, waitErr: waitErr}
	}()
	select {
	case out := <-done:
		require.ErrorIs(t, out.parseErr, bufio.ErrTooLong,
			"the oversized line must surface as the scanner's protocol error")
		require.NoError(t, out.waitErr, "the drained child must exit cleanly")
	case <-time.After(30 * time.Second):
		// The wedged child dies on the closed pipe when the test binary exits.
		require.FailNow(t, "collectWorkerResult deadlocked: oversized output left the child blocked writing to a full, unread stdout pipe")
	}
}

func TestSyncWorkerAcquiresWriteLockWhenDaemonYielded(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	t.Setenv(daemonctl.SyncWorkerChildEnvVar, "1")
	_, err := runtimestate.WriteDaemonRuntime(dataDir, "127.0.0.1", 9, "test", false)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dataDir) })

	// The daemon lives but has yielded: writer closed, write lock free.
	database, lock, err := openWorkerWriteDB(t.Context(), cfg, nil)
	require.NoError(t, err,
		"worker must acquire while a yielded daemon still lives")
	daemonctl.CloseWriteDB(database, lock)
}

// A sync-worker pass tears down through CloseWriteDB (see
// runSyncWorkerStartup): when the database close fails because a connection
// never drained, the write-owner flock must be retained — releasing it would
// let another process acquire writer ownership alongside the surviving
// SQLite connection.
func TestSyncWorkerTeardownKeepsWriteOwnerLockWhenCloseFails(t *testing.T) {
	restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
	defer restore()
	_, cfg := clitest.WriteDBConfig(t)

	database, lock, err := openWorkerWriteDB(t.Context(), cfg, nil)
	require.NoError(t, err)

	rows, err := database.Reader().Query(t.Context(), "SELECT 1")
	require.NoError(t, err, "hold a reader connection so Close cannot drain")
	defer rows.Close()

	daemonctl.CloseWriteDB(database, lock)
	runtimetest.AssertWriteOwnerLockHeld(t, cfg.DataDir,
		"a failed database close must retain the write-owner flock")

	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	daemonctl.CloseWriteDB(database, lock)
	runtimetest.RequireWriteOwnerLockReleased(t, cfg.DataDir,
		"a successful close after the connection drains releases the flock")
}

func TestSyncWorkerRefusedWhenDaemonHoldsWriteLock(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	t.Setenv(daemonctl.SyncWorkerChildEnvVar, "1")
	_, err := runtimestate.WriteDaemonRuntime(dataDir, "127.0.0.1", 9, "test", false)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dataDir) })
	runtimetest.HoldWriteOwnerLock(t, dataDir) // daemon has NOT yielded the flock

	_, _, err = openWorkerWriteDB(t.Context(), cfg, nil)
	require.Error(t, err,
		"worker must be refused while the daemon still holds the write lock")
	assert.ErrorContains(t, err, "write lock")
}

// A failed writer restoration must be retried, not logged and abandoned:
// giving up leaves the daemon running with every write endpoint failing
// until restart.
func TestRestoreArchiveAccessRetriesUntilSuccess(t *testing.T) {
	prevInitial := reacquireBackoffInitial
	reacquireBackoffInitial = time.Millisecond
	defer func() { reacquireBackoffInitial = prevInitial }()

	attempts := 0
	err := restoreArchiveAccess(
		t.Context(), "test restore", func() error {
			attempts++
			if attempts < 3 {
				return fmt.Errorf("attempt %d fails", attempts)
			}
			return nil
		},
	)
	require.NoError(t, err)
	assert.Equal(t, 3, attempts,
		"restoration must retry failures until it succeeds")
}

func TestRestoreArchiveAccessStopsOnContextCancel(t *testing.T) {
	prevInitial := reacquireBackoffInitial
	reacquireBackoffInitial = time.Hour // never elapses within the test
	defer func() { reacquireBackoffInitial = prevInitial }()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := restoreArchiveAccess(ctx, "test restore", func() error {
		return errors.New("always fails")
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

// Persistent recovery failure must not outlive the daemon: recovery ignores
// request cancellation but stops at daemon shutdown, so a held-forever lock
// cannot block exit while the pass holds the engine's exclusive sync lock.
func TestRunWorkerWritePassShutdownStopsPersistentRecovery(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()

	prevInitial, prevMax := reacquireBackoffInitial, reacquireBackoffMax
	reacquireBackoffInitial = 5 * time.Millisecond
	reacquireBackoffMax = 20 * time.Millisecond
	defer func() {
		reacquireBackoffInitial, reacquireBackoffMax = prevInitial, prevMax
	}()

	daemonCtx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	var contender *runtimestate.WriteOwnerLock
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		// A contender takes the freed lock and never releases it, then the
		// daemon shuts down while reacquisition is retrying.
		taken, err := runtimestate.TryAcquireWriteOwnerLock(cfg.DataDir)
		require.NoError(t, err, "contender takes the freed lock")
		contender = taken
		shutdown()
		return workerResult{Status: "ok", DiscoveryComplete: true}, nil
	})
	defer restore()
	defer func() {
		if contender != nil {
			assert.NoError(t, contender.Close())
		}
	}()

	done := make(chan error, 1)
	go func() {
		_, err := runWorkerWritePass(
			t.Context(), daemonCtx, cfg, engine, database, lock,
			"sync", nil,
		)
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err,
			"an unrecovered pass must surface its failure")
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "recovery kept retrying past daemon shutdown")
	}
}

// TestRunWorkerResyncBuildDropsTombstonesWhenSwapFailsBeforeInstall pins the
// daemon-side counterpart of the in-process rule: a worker build's tombstones
// live only in the staged replacement, so a swap that fails before the rename
// must not report them.
func TestRunWorkerResyncBuildDropsTombstonesWhenSwapFailsBeforeInstall(
	t *testing.T,
) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, _ := openTestWriteDB(t, cfg)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	defer engine.Close()

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, request syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		assert.Equal(t, "resync-build", mode)
		// Report a build that tombstoned a row but stage no replacement, so
		// the daemon's swap fails at the rename with the original intact.
		return workerResult{
			Status: "ok", DiscoveryComplete: true, Tombstoned: 1,
			Stats: &sync.SyncStats{Tombstoned: 1, LinksUpdated: 1},
		}, nil
	})
	defer restore()

	result, err, spawnFailed := runWorkerResyncBuild(
		t.Context(), t.Context(), cfg, engine, database, nil, true, nil,
	)
	require.False(t, spawnFailed)
	require.ErrorContains(t, err, "swap resync database")
	assert.Zero(t, result.Tombstoned,
		"a discarded replacement's tombstones must not be reported")
	require.NotNil(t, result.Stats)
	assert.Zero(t, result.Stats.Tombstoned,
		"the worker stats payload must not carry discarded tombstones")
	assert.Zero(t, result.Stats.LinksUpdated,
		"the worker stats payload must not carry discarded parent repairs")
	assert.NoError(t, writeOneSession(t.Context(), database),
		"writes must recover without a daemon restart")
}

func TestWorkerResyncNotifiesInstalledRepairAfterCancellation(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, _ := openTestWriteDB(t, cfg)
	em := &clitest.ScopedEmitter{Scopes: make(chan string, 8)}
	engineCfg := workerEngineConfig(cfg)
	engineCfg.Emitter = em
	engine := sync.NewEngine(t.Context(), database, engineCfg)
	defer engine.Close()
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "archived-parent", Agent: "claude", Project: "project", Machine: "local", MessageCount: 1,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "archived-parent", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolName: "Task", ToolUseID: "spawn", SubagentSessionID: "session0"}},
	}}))
	before, err := database.GetSession(t.Context(), "session0")
	require.NoError(t, err)
	require.Nil(t, before.ParentSessionID)
	for len(em.Scopes) > 0 {
		<-em.Scopes
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, c config.Config, request syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		var result workerResult
		err := runSyncWorkerResyncBuild(t.Context(), c, mode, func(line workerLine) {
			if line.Result != nil {
				result = *line.Result
			}
		}, func(sync.Progress) {})
		require.NoError(t, err)
		require.Equal(t, 1, result.Stats.LinksUpdated)
		cancel()
		return result, nil
	})
	defer restore()
	result, err, spawnFailed := runWorkerResyncBuild(ctx, t.Context(), cfg, engine, database, nil, true, nil)
	require.False(t, spawnFailed)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "reloading skip cache after swap")
	require.Equal(t, 1, result.Stats.LinksUpdated)
	after, err := database.GetSession(t.Context(), "session0")
	require.NoError(t, err)
	require.Equal(t, new("archived-parent"), after.ParentSessionID)
	require.Len(t, em.Scopes, 1)
	require.Equal(t, "sync", <-em.Scopes)
}

func TestWorkerSyncRelaysStartupBeforeFinalRefresh(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	initial := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	stats := initial.SyncAll(t.Context(), nil)
	initial.Close()
	require.Equal(t, 3, stats.Synced)
	path := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", "new.jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "new").String()))
	recent := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, recent, recent))

	b := server.NewBroadcaster(10 * time.Second)
	events, unsubscribe := b.Subscribe()
	defer unsubscribe()
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{Emitter: b})
	defer engine.Close()
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, request syncWorkerRequest, onLine func(workerLine)) (workerResult, error) {
		var result workerResult
		err := runSyncWorkerStartup(ctx, cfg, request, func(line workerLine) {
			if line.Result != nil {
				result = *line.Result
			}
			onLine(line)
		}, func(p sync.Progress) {
			if p.Phase == sync.PhaseDone {
				assert.Len(t, events, 1, "subscriber must hear about recent sessions before the worker finishes")
			}
		})
		return result, err
	})
	defer restore()
	_, ran, err := runWorkerSyncPass(t.Context(), t.Context(), cfg, engine, database, lock, false, nil)
	require.NoError(t, err)
	require.True(t, ran)
	require.Len(t, events, 2)
	assert.Equal(t, "sessions", (<-events).Scope)
	// SyncAll sends the final sessions event before the daemon emits sync.
	assert.Equal(t, "sessions", (<-events).Scope)
}

func TestWorkerSyncRelaysSessionRefreshBeforeCompletion(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, lock := openTestWriteDB(t, cfg)
	broadcaster := server.NewBroadcaster(0)
	events, unsubscribe := broadcaster.Subscribe()
	defer unsubscribe()
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{Emitter: broadcaster})
	defer engine.Close()
	sessions := 0
	restore := stubLaunchSyncWorker(t, func(_ context.Context, _ config.Config, _ syncWorkerRequest, onLine func(workerLine)) (workerResult, error) {
		onLine(workerLine{SessionScope: "sessions"})
		select {
		case event := <-events:
			assert.Equal(t, "sessions", event.Scope)
			sessions++
		default:
			assert.Fail(t, "open subscriber did not receive the committed batch refresh")
		}
		return workerResult{Status: "ok", DiscoveryComplete: true, Stats: &sync.SyncStats{TitlesUpdated: 1}}, nil
	})
	defer restore()
	_, ran, err := runWorkerSyncPass(t.Context(), t.Context(), cfg, engine, database, lock, false, nil)
	require.NoError(t, err)
	assert.True(t, ran)
	for len(events) > 0 {
		if (<-events).Scope == "sessions" {
			sessions++
		}
	}
	assert.Equal(t, 1, sessions)
}

func TestWorkerFileRetryReleasesStartupConsumers(t *testing.T) {
	for _, queued := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry queued=%v", queued), func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			database, lock := openTestWriteDB(t, cfg)
			var admitted bool
			var retries []filewatch.WatchBatch
			engineCfg := sync.EngineConfig{OnStartupReconciled: func(stats sync.SyncStats, err error) {
				admitted = err == nil && stats.ProcessingCompleteOrRetrying()
			}}
			if queued {
				engineCfg.OnRebuildDeferred = func(batch filewatch.WatchBatch) bool { retries = append(retries, batch); return true }
			}
			engine := sync.NewEngine(t.Context(), database, engineCfg)
			defer engine.Close()
			restore := stubLaunchSyncWorker(t, func(context.Context, config.Config, syncWorkerRequest, func(workerLine)) (workerResult, error) {
				return workerResult{Status: "failed", Failed: 1, OnlyFileFailures: true, DiscoveryComplete: true, FileRetry: filewatch.WatchBatch{Paths: []string{"failed"}}}, &workerReportedError{detail: "file failed"}
			})
			defer restore()
			stats, ran, err := runWorkerSyncPass(t.Context(), t.Context(), cfg, engine, database, lock, false, nil)
			require.Error(t, err)
			assert.True(t, ran)
			assert.False(t, stats.ProcessingComplete())
			assert.Equal(t, queued, admitted)
			assert.Equal(t, queued, stats.ProcessingCompleteOrRetrying())
			if queued {
				require.Len(t, retries, 1)
				assert.Equal(t, []string{"failed"}, retries[0].Paths)
				assert.False(t, retries[0].FullSync)
			}
		})
	}
}

func TestScopedWorkerDefersToolIndexAndAllowsWrites(t *testing.T) {
	t.Cleanup(db.SetToolSubstringBatchRowsForTest(4))
	ctx := t.Context()
	cfg := clitest.ConfigWithClaudeFixture(t)
	seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
	require.NoError(t, seed.UpsertSession(ctx, db.Session{ID: "saved", Project: "sample", Machine: "local", Agent: "claude", MessageCount: 1, UserMessageCount: 2}))
	require.NoError(t, seed.InsertMessages(ctx, []db.Message{{SessionID: "saved", Role: "assistant", Content: "message", SourceUUID: "message"}}))
	require.NoError(t, seed.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content) SELECT id,session_id,'Read','Read','needle input','needle result' FROM messages WHERE session_id='saved'`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index) VALUES('saved',0,'','stdout','success','needle event',12,0)`)
		if err != nil {
			return err
		}
		// Seed 4 padding rows (+1 existing = 5) to exceed the 4-row batch
		// set below so RepairMessageFTS commits a batch and pauses before
		// finishing.
		_, err = tx.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<4)
			INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
			SELECT m.id,m.session_id,'Read','Read','pad' FROM messages m,n WHERE m.session_id='saved'`)
		return err
	}))
	// An archive can reach a scoped upgrade without a completed tool index.
	require.NoError(t, seed.Update(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"tool_input_trigram_fts", "tool_result_trigram_fts", "tool_event_trigram_fts"} {
			for _, suffix := range []string{"_ai", "_ad", "_au"} {
				if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+table+suffix); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM stats WHERE key='tool_substring_index_ready'")
		return err
	}))
	require.NoError(t, seed.Close())
	clitest.PromoteScopedUpgrade(t, cfg.DBPath)
	database, lock, err := daemonctl.OpenWriteDBWith(ctx, cfg, func(ctx context.Context, cfg config.Config) (*archivedb.DB, error) {
		return daemonctl.OpenDBWithOpener(ctx, cfg, db.OpenDaemonWithProgress, nil)
	})
	require.NoError(t, err)
	t.Cleanup(func() { daemonctl.CloseWriteDB(database, lock) })
	engine := sync.NewEngine(ctx, database, workerEngineConfig(cfg))
	defer engine.Close()
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		var wire bytes.Buffer
		err := runSyncWorkerContext(ctx, cfg, request, &wire)
		result, readErr := readWorkerResult(&wire, nil)
		require.NoError(t, readErr)
		return result, err
	})
	defer restore()
	_, err = runWorkerWritePass(ctx, ctx, cfg, engine, database, lock, "startup", nil)
	require.NoError(t, err)
	reader, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	defer reader.Close()
	var state string
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT value FROM stats WHERE key='tool_substring_index_ready'").Scan(&state))
	require.NotEqual(t, "2:ready", state)
	require.True(t, database.SearchRepairPending())
	batchCommitted := make(chan struct{})
	hookErr := make(chan error, 1)
	resumeRepair := make(chan struct{})
	paused := false
	repairCtx, cancelRepair := context.WithCancel(ctx)
	database.SetRepairBatchHookForTest(func() {
		if paused {
			return
		}
		var progress string
		if err := reader.QueryRowContext(ctx, "SELECT value FROM stats WHERE key='tool_substring_index_ready'").Scan(&progress); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				select {
				case hookErr <- err:
				default:
				}
			}
			return
		}
		if !strings.HasPrefix(progress, "2:0:") || progress == "2:0:0" {
			return
		}
		paused = true
		close(batchCommitted)
		select {
		case <-resumeRepair:
		case <-repairCtx.Done():
		}
	})
	repairDone := make(chan error, 1)
	go func() { repairDone <- database.RepairMessageFTS(repairCtx) }()
	defer func() {
		cancelRepair()
		<-repairDone
		database.SetRepairBatchHookForTest(nil)
	}()
	select {
	case <-batchCommitted:
	case err := <-hookErr:
		require.NoError(t, err, "reading repair progress in batch hook")
	case err := <-repairDone:
		repairDone <- err
		require.FailNowf(t, "repair exited before committing a batch", "err=%v", err)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "repair did not commit a batch")
	}
	writeDone := make(chan error, 1)
	go func() { writeDone <- writeOneSession(ctx, database) }()
	select {
	case err := <-writeDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		cancelRepair()
		<-writeDone
		require.FailNow(t, "writeOneSession blocked while repair was paused between batches")
	}
	written, err := database.GetSession(ctx, "worker-pass-write")
	require.NoError(t, err)
	require.NotNil(t, written)
	require.True(t, database.SearchRepairPending(), "the session must be readable before repair finishes")
	require.NoError(t, database.SetSessionDataVersion(ctx, "saved", db.CurrentDataVersion()))
	close(resumeRepair)
	select {
	case err := <-repairDone:
		repairDone <- err
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "search repair did not finish")
	}
	assert.False(t, database.SearchRepairPending())
	filters := []db.ContentSearchFilter{
		{Pattern: "needle input", Sources: []string{"tool_input"}, IncludeOneShot: true, Limit: 10},
		{Pattern: "needle result", Sources: []string{"tool_result"}, IncludeOneShot: true, Limit: 10},
		{Pattern: "needle event", Sources: []string{"tool_result"}, IncludeOneShot: true, Limit: 10},
	}
	indexed := make([]any, 0, len(filters))
	for _, filter := range filters {
		result, err := database.SearchContent(ctx, filter)
		require.NoError(t, err)
		require.NotEmpty(t, result.Matches, filter.Pattern)
		indexed = append(indexed, result)
	}
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TABLE tool_input_trigram_fts;
			DROP TABLE tool_result_trigram_fts;
			DROP TABLE tool_event_trigram_fts;
			DELETE FROM stats WHERE key='tool_substring_index_ready'`)
		return err
	}))
	require.NoError(t, database.RebuildFTS(ctx))
	for i, filter := range filters {
		rebuilt, err := database.SearchContent(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, rebuilt, indexed[i])
	}
}

func TestWorkerQueuesFirstSyncIndexes(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed=%t", killed), func(t *testing.T) {
			ctx := t.Context()
			cfg := clitest.ConfigWithClaudeFixture(t)
			database, lock := openTestWriteDB(t, cfg)
			if !syncTestHasFTS5(t, database) {
				t.Skip("requires FTS5")
			}
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{})
			defer engine.Close()
			if !killed {
				// Exercise a normal sync after startup found no sessions.
				engine.RecordStartupReconciled(sync.SyncStats{}, nil)
			}
			restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
				var out bytes.Buffer
				require.NoError(t, runSyncWorkerContext(ctx, cfg, req, &out))
				if killed {
					return workerResult{}, errors.New("worker killed")
				}
				return decodeSingleResult(t, &out), nil
			})
			defer restore()
			_, err := workerWritePassLocked(ctx, ctx, cfg, engine, database, lock, "sync", nil)
			if killed {
				require.ErrorContains(t, err, "worker killed")
			} else {
				require.NoError(t, err)
				for _, mode := range []string{"sync", "audit"} {
					_, err = workerWritePassLocked(ctx, ctx, cfg, engine, database, lock, mode, nil)
					require.NoError(t, err)
					assertSyncIndexes(t, cfg.DBPath, 3, false, false)
				}
			}
			assert.True(t, database.SearchRepairPending())
			assertSyncIndexes(t, cfg.DBPath, 3, false, false)
			require.NoError(t, database.RepairMessageFTS(ctx))
			assertSyncIndexes(t, cfg.DBPath, 3, true, true)
		})
	}
}

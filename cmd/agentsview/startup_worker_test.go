package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
)

// engineWithDispatchHandler builds an engine over the fixture archive whose
// OnStartupReconciled is the real startup reconciliation handler, so opening
// dispatch (leaving collecting mode) is observable through openedDispatch.
func engineWithDispatchHandler(
	t *testing.T, cfg config.Config, openedDispatch chan<- struct{},
) *syncpkg.Engine {
	t.Helper()
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{
		AgentDirs: cfg.AgentDirs,
		Machine:   "local",
		OnStartupReconciled: newStartupReconciliationHandler(
			t.Context(),
			func(context.Context) error { return nil },
			func() {
				select {
				case openedDispatch <- struct{}{}:
				default:
				}
			},
		),
	})
	t.Cleanup(engine.Close)
	return engine
}

// TestStartupWorkerPathOpensWatcherDispatch reproduces the daemon side of the
// worker handshake: after the worker's out-of-process pass, the daemon runs the
// gap reconciliation and acknowledges startup, which must fire
// OnStartupReconciled and open watcher dispatch.
func TestStartupWorkerPathOpensWatcherDispatch(t *testing.T) {
	t.Parallel()
	cfg := clitest.ConfigWithClaudeFixture(t)
	opened := make(chan struct{}, 1)
	engine := engineWithDispatchHandler(t, cfg, opened)

	// Gap reconciliation over all watch roots (warm; here it also performs the
	// first sync since the fixture DB is empty), then acknowledge startup with
	// the worker's terminal result.
	gapErr := engine.ReconcileWatchRoots(t.Context(), reconcileRootPaths(cfg), true)
	require.NoError(t, gapErr)
	engine.RecordStartupReconciled(
		statsFromWorkerResult(workerResult{
			Status: "ok", Synced: 3, DiscoveryComplete: true,
		}),
		gapErr,
	)

	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "watcher dispatch did not open after worker handshake")
	}
}

type startupReconcilerFunc func(context.Context, []string, bool) error

func (f startupReconcilerFunc) ReconcileStartupWatchRoots(ctx context.Context, roots []string, full bool) error {
	return f(ctx, roots, full)
}

type yieldOnlyGapError struct{}

func (yieldOnlyGapError) Error() string                      { return "yielded" }
func (yieldOnlyGapError) ReconciliationRetryYieldOnly() bool { return true }

func TestCompleteWorkerStartupReconciliationLogsLifecycle(t *testing.T) {
	tests := []struct {
		name          string
		roots         []string
		err           error
		wantOutcome   string
		wantQueued    bool
		retryRetained bool
		wantErr       error
	}{
		{name: "no roots", wantOutcome: "completed"},
		{
			name:          "failed reconciliation",
			roots:         []string{"/sessions"},
			err:           errors.New("reconciliation failed"),
			wantOutcome:   "failed",
			wantQueued:    true,
			retryRetained: true,
			wantErr:       errors.New("reconciliation failed"),
		},
		{name: "yield retained", roots: []string{"/sessions"}, err: yieldOnlyGapError{}, wantOutcome: "completed", wantQueued: true, retryRetained: true},
		{name: "yield unavailable", roots: []string{"/sessions"}, err: yieldOnlyGapError{}, wantOutcome: "failed", wantQueued: true, wantErr: yieldOnlyGapError{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := testutil.CaptureLog(t)
			reconcileCalls := 0
			queued := false
			var recordedErr error
			completeWorkerStartupReconciliation(
				t.Context(), tc.roots, syncpkg.SyncStats{}, func(bool) {},
				startupReconcilerFunc(func(context.Context, []string, bool) error {
					reconcileCalls++
					return tc.err
				}),
				func(filewatch.WatchBatch) bool { queued = true; return tc.retryRetained },
				func(_ syncpkg.SyncStats, errorValue error) { recordedErr = errorValue },
			)

			output := logs.String()
			assert.Contains(t, output,
				"startup gap reconciliation started: roots="+strconv.Itoa(len(tc.roots)))
			assert.Contains(t, output, "startup gap reconciliation finished:")
			assert.Contains(t, output, "duration=")
			assert.Contains(t, output, "outcome="+tc.wantOutcome)
			assert.Equal(t, len(tc.roots) > 0, reconcileCalls > 0)
			assert.Equal(t, tc.wantQueued, queued)
			assert.Equal(t, tc.wantErr, recordedErr)
		})
	}
}

// TestStartupWorkerPathDefersMaintenanceUntilReconciled pins the worker-path
// maintenance gate: with a completed worker pass the daemon defers the gap
// reconciliation until after the HTTP server starts, so archive-wide startup
// maintenance must not acquire the sync mutex before that reconciliation.
// The gate opens only through RecordStartupReconciled.
func TestStartupWorkerPathDefersMaintenanceUntilReconciled(t *testing.T) {
	t.Parallel()
	cfg := clitest.ConfigWithClaudeFixture(t)
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{
		AgentDirs: cfg.AgentDirs,
		Machine:   "local",
		DeferStartupMaintenance: deferStartupMaintenance(
			false, true, // serve path: initial sync not skipped, worker ran
		),
	})
	t.Cleanup(engine.Close)

	maintenanceRan := make(chan struct{})
	go func() {
		_ = engine.RunStartupMaintenance(t.Context(), func() error {
			close(maintenanceRan)
			return nil
		})
	}()

	select {
	case <-maintenanceRan:
		require.FailNow(t, "startup maintenance must wait for the deferred gap reconciliation")
	case <-time.After(150 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the deferred gap reconciliation keeps maintenance waiting
	}

	gapErr := engine.ReconcileWatchRoots(t.Context(), reconcileRootPaths(cfg), true)
	require.NoError(t, gapErr)
	engine.RecordStartupReconciled(
		statsFromWorkerResult(workerResult{
			Status: "ok", Synced: 3, DiscoveryComplete: true,
		}),
		gapErr,
	)

	select {
	case <-maintenanceRan:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "maintenance never released after RecordStartupReconciled")
	}
}

// TestStartupWorkerFailureFallsBackInProcess asserts that a failed worker launch
// is surfaced (so runServe falls back), and the in-process initial sync still
// reconciles startup and opens dispatch.
func TestStartupWorkerFailureFallsBackInProcess(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)

	restore := stubLaunchSyncWorker(t, func(
		context.Context, config.Config, syncWorkerRequest, func(workerLine),
	) (workerResult, error) {
		return workerResult{}, errors.New("spawn boom")
	})
	defer restore()

	_, err := runStartupSyncViaWorker(
		t.Context(), cfg, runtimestate.NewStartupStateWriter(cfg.DataDir, time.Now),
	)
	require.Error(t, err, "worker failure must be surfaced so the daemon falls back")

	opened := make(chan struct{}, 1)
	engine := engineWithDispatchHandler(t, cfg, opened)
	stats := runInitialSync(t.Context(), engine, nil)
	assert.False(t, stats.Aborted)
	assert.Equal(t, 3, stats.Synced, "in-process fallback syncs the fixture archive")
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "in-process fallback did not open dispatch")
	}
}

func TestStartupWorkerPublishesEnrichedResyncProgress(t *testing.T) {
	cfg := config.Config{DataDir: t.TempDir()}
	now, _ := clitest.FakeClock(time.Date(2026, 7, 22, 22, 0, 0, 0, time.UTC))
	progress := runtimestate.NewStartupStateWriter(cfg.DataDir, now)
	progress.SetPhase("initial sync")

	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, request syncWorkerRequest, onLine func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		assert.Equal(t, "startup", mode)
		onLine(workerLine{Progress: &syncpkg.Progress{
			Phase:  syncpkg.PhasePreparingResync,
			Detail: "Preparing full resync",
			Resync: true,
		}})
		state := runtimestate.ReadStartupState(cfg.DataDir)
		require.NotNil(t, state)
		assert.Equal(t, "full resync", state.Phase)
		assert.Equal(t, "Preparing full resync", state.Detail)

		onLine(workerLine{Progress: &syncpkg.Progress{
			Phase:           syncpkg.PhaseSyncing,
			Detail:          "Syncing sessions into rebuilt database",
			Resync:          true,
			SessionsDone:    25,
			SessionsTotal:   100,
			MessagesIndexed: 800,
		}})
		state = runtimestate.ReadStartupState(cfg.DataDir)
		require.NotNil(t, state)
		assert.Equal(t, "full resync", state.Phase)
		assert.Equal(t, "Syncing sessions into rebuilt database: 25/100 sessions (25%) · 800 messages",
			state.Detail,
		)
		onLine(workerLine{Progress: &syncpkg.Progress{
			Phase: syncpkg.PhaseSyncing, Resync: true,
			Detail:       "Syncing sessions into rebuilt database",
			SessionsDone: 26, SessionsTotal: 100, MessagesIndexed: 810,
		}})
		assert.Equal(t, state.Detail, runtimestate.ReadStartupState(cfg.DataDir).Detail,
			"counter-only updates must remain throttled")

		// These one-shot transitions can all arrive within the counter throttle
		// window, immediately before a long archive copy or index build.
		for _, p := range []syncpkg.Progress{
			{Phase: syncpkg.PhaseFinalizing, Detail: "Finalizing sync: repairing subagent relationships"},
			{Phase: syncpkg.PhaseCopyingOrphans, Detail: "Copying archived sessions"},
			{Phase: syncpkg.PhaseFinalizing, Detail: "Rebuilding full-text search index"},
		} {
			p.Resync = true
			onLine(workerLine{Progress: &p})
			state = runtimestate.ReadStartupState(cfg.DataDir)
			require.NotNil(t, state)
			assert.Equal(t, p.Detail, state.Detail,
				"publish the actual stage before its work starts")
		}

		stats := syncpkg.SyncStats{}
		return workerResult{
			Status: "ok", DiscoveryComplete: true, Stats: &stats,
		}, nil
	})
	defer restore()

	_, err := runStartupSyncViaWorker(t.Context(), cfg, progress)
	require.NoError(t, err)
}

func TestStartupWorkerReportsDatabaseUpgradeBeforeSync(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	require.NoError(t, database.Close())
	// Reproduce the archive shape before reasoning effort and result indexes.
	archive, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	defer archive.Close()
	_, err = archive.ExecContext(t.Context(), `ALTER TABLE messages DROP COLUMN reasoning_effort;
		DROP INDEX idx_tool_result_events_summary; PRAGMA user_version = 96;`)
	require.NoError(t, err)

	logFile, err := os.Create(runtimestate.ServeLogPath(cfg.DataDir))
	require.NoError(t, err)
	defer logFile.Close()
	origStdout := os.Stdout
	os.Stdout = logFile
	defer func() { os.Stdout = origStdout }()
	// All transitions happen inside the detail throttle window.
	now, _ := clitest.FakeClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	progress := runtimestate.NewStartupStateWriter(cfg.DataDir, now)
	var details []string
	restore := stubLaunchSyncWorker(t, func(
		ctx context.Context, cfg config.Config, request syncWorkerRequest, onLine func(workerLine),
	) (workerResult, error) {
		var result workerResult
		err := runSyncWorkerStartup(ctx, cfg, request, func(line workerLine) {
			if line.Result != nil {
				result = *line.Result
			}
		}, func(p syncpkg.Progress) {
			onLine(workerLine{Progress: &p})
			if p.Phase != "opening_database" {
				// Release the probe before the worker swaps archive files.
				require.NoError(t, archive.Close())
				return
			}
			details = append(details, p.Detail)
			state := runtimestate.ReadStartupState(cfg.DataDir)
			require.NotNil(t, state)
			assert.Equal(t, "opening database", state.Phase)
			assert.Equal(t, p.Detail, state.Detail, "publish each stage immediately")
			output, err := os.ReadFile(logFile.Name())
			require.NoError(t, err)
			assert.Contains(t, string(output), p.Detail, "log the stage before doing its work")
			if p.Detail == "Updating database schema and indexes" {
				var count int
				require.NoError(t, archive.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
					WHERE name = 'idx_tool_result_events_summary'`).Scan(&count))
				assert.Zero(t, count, "announce index construction before it runs")
			}
		})
		return result, err
	})
	defer restore()
	result, err := runStartupSyncViaWorker(t.Context(), cfg, progress)
	require.NoError(t, err)
	assert.Equal(t, 3, result.Synced)
	assert.Contains(t, details, "Opening database")
	assert.Contains(t, details, "Database upgrade requires full resync")
	assert.Contains(t, details, "Updating database schema and indexes")
	assert.Contains(t, details, "Adding column messages.reasoning_effort")
	output, err := os.ReadFile(logFile.Name())
	require.NoError(t, err)
	assert.Contains(t, string(output), "Updating database schema and indexes completed in ")
	assert.Contains(t, string(output), "Adding column messages.reasoning_effort completed in ")
	assert.NotContains(t, string(output), "Database upgrade requires full resync completed",
		"announcing a required resync must not report that it completed")
	assert.NotContains(t, string(output), "Running initial sync",
		"a known full resync must not be presented as incremental sync")
}

// TestStartupWorkerOutcomeDiscriminatesSpawnFromRanFailed pins the Finding 1
// contract: a spawn failure asks the caller to fall back in process, while a
// worker that ran and reported failure is carried forward as an aborted result
// so the caller surfaces it without re-syncing.
func TestStartupWorkerOutcomeDiscriminatesSpawnFromRanFailed(t *testing.T) {
	ok := workerResult{Status: "ok", Synced: 3, DiscoveryComplete: true}

	tests := []struct {
		name        string
		result      workerResult
		err         error
		wantDone    bool
		wantAborted bool
		wantSynced  int
	}{
		{
			name:       "completed",
			result:     ok,
			err:        nil,
			wantDone:   true,
			wantSynced: 3,
		},
		{
			name:     "spawn failure falls back in process",
			result:   workerResult{},
			err:      fmt.Errorf("%w: exec: boom", errWorkerSpawn),
			wantDone: false,
		},
		{
			name:       "completed discovery with file failures",
			result:     workerResult{Status: "failed", Synced: 1, Failed: 1, OnlyFileFailures: true, DiscoveryComplete: true},
			err:        &workerReportedError{detail: "worker failed"},
			wantDone:   true,
			wantSynced: 1,
		},
		{
			name: "ran and failed carries aborted result",
			result: workerResult{
				Status: "aborted", Synced: 1, DiscoveryComplete: false,
			},
			err:         errors.New("startup worker pass reported aborted"),
			wantDone:    true,
			wantAborted: true,
			wantSynced:  1,
		},
		{
			name:        "ran and failed with unusable result is synthesized",
			result:      workerResult{},
			err:         errors.New("startup worker emitted 0 terminal results"),
			wantDone:    true,
			wantAborted: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, done := startupWorkerOutcome(tc.result, tc.err)
			assert.Equal(t, tc.wantDone, done)
			if !done {
				// A spawn failure discards the result and falls back in process.
				return
			}
			stats := statsFromWorkerResult(got)
			assert.Equal(t, tc.wantAborted, stats.Aborted)
			assert.Equal(t, tc.wantSynced, stats.Synced)
		})
	}
}

func TestFormatStartupWorkerIncompleteMessage(t *testing.T) {
	t.Parallel()
	syncErr := errors.New("startup worker: sync worker emitted 0 terminal results, want exactly 1")

	inPlace := formatStartupWorkerIncompleteMessage(syncErr, false)
	assert.Contains(t, inPlace, "already committed batches stay saved")
	assert.Contains(t, inPlace, "skipped on the next sync or restart")
	assert.Contains(t, inPlace, "not re-syncing in process")

	rebuild := formatStartupWorkerIncompleteMessage(syncErr, true)
	assert.Contains(t, rebuild, "temporary database")
	assert.Contains(t, rebuild, "restart from scratch")
	assert.Contains(t, rebuild, "not re-syncing in process")
}

// TestStartupWorkerRanFailedSurfacedWithoutResync exercises the Finding 1 daemon
// path end to end: the worker ran and returned a valid terminal result with a
// non-spawn error. The daemon must NOT fall back to the in-process initial sync
// (done stays true), and the gap reconciliation plus RecordStartupReconciled
// still open watcher dispatch, carrying the worker's aborted stats.
func TestStartupWorkerRanFailedSurfacedWithoutResync(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)

	restore := stubLaunchSyncWorker(t, func(
		context.Context, config.Config, syncWorkerRequest, func(workerLine),
	) (workerResult, error) {
		return workerResult{Status: "aborted", DiscoveryComplete: false},
			errors.New("startup worker pass reported aborted")
	})
	defer restore()

	result, syncErr := runStartupSyncViaWorker(
		t.Context(), cfg, runtimestate.NewStartupStateWriter(cfg.DataDir, time.Now),
	)
	require.Error(t, syncErr)
	require.NotErrorIs(t, syncErr, errWorkerSpawn,
		"ran-and-failed must be distinct from spawn failure")

	carried, done := startupWorkerOutcome(result, syncErr)
	require.True(t, done, "daemon must not re-run the in-process initial sync")
	stats := statsFromWorkerResult(carried)
	require.True(t, stats.Aborted, "carried stats must reflect the aborted pass")

	opened := make(chan struct{}, 1)
	engine := engineWithDispatchHandler(t, cfg, opened)
	gapErr := engine.ReconcileWatchRoots(t.Context(), reconcileRootPaths(cfg), true)
	engine.RecordStartupReconciled(stats, gapErr)

	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "dispatch did not open after ran-and-failed handshake")
	}
}

func TestStartupWorkerLostResultRetriesParentLinks(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	var initial bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &initial))
	seeded := dbtest.OpenTestDBAt(t, cfg.DBPath)
	for _, id := range []string{"startup-parent", "startup-child"} {
		require.NoError(t, seeded.UpsertSession(t.Context(), db.Session{
			ID: id, Agent: "zencoder", Project: "project", Machine: "local",
			RelationshipType: "continuation",
		}))
	}
	require.NoError(t, seeded.InsertMessages(t.Context(), []db.Message{{
		SessionID: "startup-parent", Ordinal: 0, Role: "assistant", Content: "spawn child",
		HasToolUse: true, ToolCalls: []db.ToolCall{{
			ToolUseID: "spawn", ToolName: "Task", SubagentSessionID: "startup-child",
		}},
	}}))
	require.NoError(t, seeded.Close())
	raw, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER fail_startup_link
		BEFORE UPDATE OF parent_session_id ON sessions WHEN NEW.id = 'startup-child'
		BEGIN SELECT RAISE(FAIL, 'injected startup link failure'); END`)
	require.NoError(t, err)
	restore := stubLaunchSyncWorker(t, func(
		ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine),
	) (workerResult, error) {
		mode := request.Mode
		require.Equal(t, "startup", mode)
		var wire bytes.Buffer
		require.Error(t, runSyncWorkerContext(ctx, cfg, request, &wire))
		require.True(t, statsFromWorkerResult(decodeSingleResult(t, &wire)).LinksPending)
		// Losing the terminal record also loses its pending-link flag. The
		// daemon must recover even without the worker's failure details.
		return readWorkerResult(&bytes.Buffer{}, nil)
	})
	defer restore()
	result, workerErr := runStartupSyncViaWorker(t.Context(), cfg, runtimestate.NewStartupStateWriter(cfg.DataDir, time.Now))
	require.ErrorContains(t, workerErr, "0 terminal results")
	carried, done := startupWorkerOutcome(result, workerErr)
	require.True(t, done)
	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_startup_link`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := syncpkg.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	defer engine.Close()
	child, err := database.GetSession(t.Context(), "startup-child")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.Nil(t, child.ParentSessionID)
	completeWorkerStartupReconciliation(t.Context(), reconcileRootPaths(cfg), statsFromWorkerResult(carried),
		engine.RetainSubagentLinkRetry, engine, func(filewatch.WatchBatch) bool { assert.Fail(t, "unchanged gap should succeed"); return false },
		engine.RecordStartupReconciled)
	child, err = database.GetSession(t.Context(), "startup-child")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, new("startup-parent"), child.ParentSessionID)
	assert.Equal(t, 1, engine.LastReconciliationResult().Metrics.GlobalLinkPasses,
		"startup must finish pending linking before opening watcher dispatch")
	assert.False(t, engine.PendingSubagentLinks(), "the gap repair must not be rearmed by startup acknowledgment")
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), reconcileRootPaths(cfg), false))
	assert.Zero(t, engine.LastReconciliationResult().Metrics.GlobalLinkPasses,
		"the successful repair must not cause repeated idle linking")
}

func TestStatsFromWorkerResultMapsDiscoveryOntoAborted(t *testing.T) {
	t.Parallel()
	complete := statsFromWorkerResult(workerResult{
		Status: "ok", Synced: 5, Skipped: 1, Failed: 0, DiscoveryComplete: true,
	})
	assert.False(t, complete.Aborted)
	assert.True(t, complete.AuthoritativeDiscoveryComplete())
	assert.Equal(t, 5, complete.Synced)

	incomplete := statsFromWorkerResult(workerResult{
		Status: "aborted", DiscoveryComplete: false,
	})
	assert.True(t, incomplete.Aborted)
	assert.False(t, incomplete.AuthoritativeDiscoveryComplete())
}

func TestSyncWorkerChildArgsForwardsStartupAndServeConfigFlags(t *testing.T) {
	t.Parallel()
	parent := []string{
		"serve", "--host", "0.0.0.0", "--port", "9999",
		"--background", "--pprof",
	}
	args := syncWorkerChildArgs(parent, syncWorkerRequest{Mode: "startup", Startup: true})

	require.Equal(t, "sync-worker", args[0])
	assert.Equal(t, []string{"--mode", "startup"}, args[1:3])
	assert.Contains(t, args, "--startup")
	assert.Contains(t, args, "--host=0.0.0.0", "serve config flag forwarded")
	assert.Contains(t, args, "--port=9999", "serve config flag forwarded")
	for _, a := range args {
		assert.NotContains(t, a, "background",
			"serve-only lifecycle flag must not reach the worker")
		assert.NotContains(t, a, "pprof",
			"serve-only lifecycle flag must not reach the worker")
	}
}

// TestSyncWorkerRealSpawnEmitsTerminalResult self-execs the built command in
// worker mode against an isolated fixture archive and validates the on-the-wire
// protocol: NDJSON lines, exactly one terminal result, exit 0.
func TestSyncWorkerRealSpawnEmitsTerminalResult(t *testing.T) {
	if testing.Short() {
		t.Skip("real-spawn worker test re-execs the binary; skipped in -short")
	}
	cfg := clitest.ConfigWithClaudeFixture(t)
	claudeDir := cfg.AgentDirs[parser.AgentClaude][0]

	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestSyncWorkerMainHelperProcess$",
		"--",
		"sync-worker", "--mode", "startup",
	)
	// Minimal, isolated env so no developer/CI agent directory is scanned.
	// os.UserHomeDir reads HOME on Unix but USERPROFILE on Windows, so the
	// isolated home must be exported under both names.
	home := t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"USERPROFILE=" + home,
		"AGENTSVIEW_SYNC_WORKER_MAIN_HELPER=1",
		"AGENTSVIEW_DATA_DIR=" + cfg.DataDir,
		"CLAUDE_PROJECTS_DIR=" + claudeDir,
	}
	cmd.Env = append(cmd.Env, testRuntimeRootEnv()...)
	// The Go runtime and SQLite need core system variables on Windows;
	// passing them through keeps the env minimal without breaking the child.
	for _, key := range []string{"SYSTEMROOT", "TEMP", "TMP"} {
		if value := os.Getenv(key); value != "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(),
		"worker must exit 0 on an authoritative pass; stderr:\n%s", stderr.String())

	var results []workerResult
	sawProgress := false
	sc := bufio.NewScanner(&stdout)
	for sc.Scan() {
		var line workerLine
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line),
			"every stdout line must be a workerLine JSON object; got %q", sc.Text())
		if line.Progress != nil {
			sawProgress = true
		}
		if line.Result != nil {
			results = append(results, *line.Result)
		}
	}
	require.NoError(t, sc.Err())
	assert.True(t, sawProgress, "worker must stream progress")
	require.Len(t, results, 1, "exactly one terminal result")
	assert.Equal(t, "ok", results[0].Status)
	assert.True(t, results[0].DiscoveryComplete)
	assert.Equal(t, 3, results[0].Synced)

	// Exercise the daemon's request argv through the actual CLI. All source
	// files are unchanged, so only the transferred retry can repair this edge.
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	for _, id := range []string{"audit-parent", "audit-child"} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: id, Agent: "zencoder", Project: "project", Machine: "local",
			RelationshipType: "continuation",
		}))
	}
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "audit-parent", Ordinal: 0, Role: "assistant", Content: "spawn child",
		HasToolUse: true, ToolCalls: []db.ToolCall{{
			ToolUseID: "spawn", ToolName: "Task", SubagentSessionID: "audit-child",
		}},
	}}))
	require.NoError(t, database.Close())
	for _, tc := range []struct {
		pending    bool
		wantLinks  int
		wantParent *string
	}{
		{pending: false},
		{pending: true, wantLinks: 1, wantParent: new("audit-parent")},
		{pending: false, wantParent: new("audit-parent")},
	} {
		args := append([]string{"-test.run=^TestSyncWorkerMainHelperProcess$", "--"},
			syncWorkerChildArgs(nil, syncWorkerRequest{Mode: "audit", LinksPending: tc.pending})...)
		audit := exec.CommandContext(t.Context(), os.Args[0], args...)
		audit.Env = cmd.Env
		stdout.Reset()
		stderr.Reset()
		audit.Stdout, audit.Stderr = &stdout, &stderr
		require.NoError(t, audit.Run(), "audit stderr:\n%s", stderr.String())
		result := decodeSingleResult(t, &stdout)
		require.NotNil(t, result.Stats)
		assert.Zero(t, result.Synced, "audit must repair without parsing changed sources")
		assert.Equal(t, tc.wantLinks, result.Stats.LinksUpdated)
		assert.False(t, result.Stats.LinksPending)
		database = dbtest.OpenTestDBAt(t, cfg.DBPath)
		child, err := database.GetSession(t.Context(), "audit-child")
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.Equal(t, tc.wantParent, child.ParentSessionID)
		require.NoError(t, database.Close())
	}
}

// TestSyncWorkerMainHelperProcess is the re-exec target for the real-spawn test.
// It runs the actual CLI (via main) so os.Args[0] behaves like the agentsview
// binary, then exits 0 to suppress the test framework's own stdout output.
func TestSyncWorkerMainHelperProcess(t *testing.T) {
	if os.Getenv("AGENTSVIEW_SYNC_WORKER_MAIN_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"agentsview"}, os.Args[i+1:]...)
			main()
			os.Exit(0)
		}
	}
	require.FailNow(t, "missing helper args")
}

func TestStartDeferredArchiveTaskAfterWaitsForStartupWorker(t *testing.T) {
	t.Run("waits until ready closes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ready := make(chan struct{})
			started := make(chan struct{}, 1)
			done := startDeferredArchiveTaskAfter(t.Context(), ready, nil, "test task", func(context.Context) error {
				started <- struct{}{}
				return nil
			})
			synctest.Wait()
			select {
			case <-started:
				require.FailNow(t, "deferred archive task started before startup worker completed")
			default:
			}
			close(ready)
			<-started
			<-done
		})
	})

	t.Run("stops cleanly on context cancel before ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			ready := make(chan struct{})
			ran := false
			done := startDeferredArchiveTaskAfter(ctx, ready, nil, "test task", func(context.Context) error {
				ran = true
				return nil
			})
			synctest.Wait()
			cancel()
			<-done
			assert.False(t, ran)
		})
	})
}

func TestUnavailableWatcherQueueRetainsUpgrade(t *testing.T) {
	t.Setenv("T3CODE_HOME", t.TempDir())
	original := newFileWatcher
	t.Cleanup(func() { newFileWatcher = original })
	newFileWatcher = func(time.Duration, time.Duration, filewatch.WatchCallback, []string, filewatch.WatcherOptions) (*filewatch.Watcher, error) {
		return nil, errors.New("unavailable")
	}
	watcher := startFileWatcher(config.Config{}, time.Second, nil, nil, filewatch.WatcherOptions{})
	assert.Nil(t, watcher.queueRetry)
	cfg := clitest.ConfigWithClaudeFixture(t)
	database, _ := openTestWriteDB(t, cfg)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	ingestion := &daemonIngestion{watchers: &ingestionWatchers{queueRetry: watcher.queueRetry}}
	ecfg := workerEngineConfig(cfg)
	ecfg.OnRebuildDeferred = ingestion.QueueWatchRetry
	engine := syncpkg.NewEngine(t.Context(), database, ecfg)
	t.Cleanup(engine.Close)
	result := workerResult{Status: "failed", DiscoveryComplete: true, Failed: 1, OnlyFileFailures: true, FileRetry: filewatch.WatchBatch{Paths: []string{"/unreadable"}}}
	stats := statsFromWorkerResult(result)
	assert.False(t, queueWorkerRetries(t.Context(), engine, database, result, &stats, &workerReportedError{detail: "unreadable"}, true))
	pending, err := database.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	assert.True(t, pending)
}

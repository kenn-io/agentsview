package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	gosync "sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

// reportEveryOperation makes every operation write its finished record. A
// positive threshold is not enough: a quick operation can measure zero
// elapsed time where the clock is coarse, as on Windows.
const reportEveryOperation = -time.Nanosecond

func operationLogRecords(t *testing.T, output string) []map[string]string {
	t.Helper()
	var records []map[string]string
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.HasPrefix(line, "sync operation: ") {
			continue
		}
		record := make(map[string]string)
		for field := range strings.FieldsSeq(strings.TrimPrefix(line, "sync operation: ")) {
			key, value, ok := strings.Cut(field, "=")
			require.True(t, ok, "operation fields must be key=value: %s", field)
			_, duplicate := record[key]
			require.False(t, duplicate, "duplicate operation field: %s", key)
			record[key] = value
		}
		require.Equal(t, strconv.Itoa(os.Getpid()), record["pid"])
		delete(record, "pid")
		for _, key := range []string{"elapsed", "lock_wait", "running", "active_running"} {
			value, ok := record[key]
			if !ok {
				continue
			}
			duration, err := time.ParseDuration(value)
			require.NoError(t, err)
			require.GreaterOrEqual(t, duration, time.Duration(0))
			record[key] = "duration"
		}
		records = append(records, record)
	}
	return records
}

func TestRecoveryDiagnosticsAccumulateAcrossPages(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sources     int
		wantSources string
		wantPages   string
	}{
		{name: "small", sources: 1, wantSources: "1", wantPages: "1"},
		{name: "multiple pages", sources: PageSizeForTest + 4, wantSources: strconv.Itoa(PageSizeForTest + 4), wantPages: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := openTestDB(t)
			root := filepath.Join(t.TempDir(), "projects")
			writeClaudeCorpus(t, root, tc.sources)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)
			engine.operationDiagnostics.reportAfter = reportEveryOperation
			logs := testutil.CaptureLog(t)

			require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(t.Context(), nil, true))

			records := operationLogRecords(t, logs.Take())
			require.NotEmpty(t, records, "recovery must log its operation and cumulative progress")
			id := records[0]["operation"]
			_, err := strconv.ParseUint(id, 10, 64)
			require.NoError(t, err)
			assert.Equal(t, []map[string]string{
				{
					"operation": id, "kind": "reconciliation", "agent": "all",
					"roots": "0", "paths": "0", "lost_events": "true", "full": "true",
					"state": "finished", "phase": "finalizing", "elapsed": "duration",
					"lock_wait": "duration", "running": "duration", "canceled": "false",
					"error": "false", "pass": "1", "pages": tc.wantPages, "sources_done": tc.wantSources,
					"sources_total": tc.wantSources, "total_known": "true", "updated": tc.wantSources,
					"unchanged": "0", "errors": "0", "deferred": "0",
				},
			}, records)
		})
	}
}

func TestReconciliationDiagnosticsIncludeNativeTitleFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      string
		wantPass  string
		wantPages string
	}{
		{name: "scoped", kind: "reconciliation", wantPass: "1", wantPages: "1"},
		{name: "grouped", kind: "grouped_reconciliation", wantPass: "2", wantPages: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, store := testjsonl.QoderTitleRoot(t)
			transcript := testjsonl.WriteQoderTranscript(t, root, testjsonl.QoderTitleID, "hello")
			testjsonl.SetQoderTitle(t, store, testjsonl.QoderTitleID, "First")
			roots := []string{t.TempDir(), t.TempDir()}
			paths := []string{
				transcript,
				writeClaudeProjectSession(t, roots[0], "project", "first"),
				writeClaudeProjectSession(t, roots[1], "project", "second"),
			}
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentQoder: {root}, parser.AgentClaude: roots},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)
			require.NoError(t, engine.SyncPathsContext(t.Context(), paths))
			require.NoError(t, os.WriteFile(store, []byte("not a database"), 0o600))
			engine.operationDiagnostics.reportAfter = reportEveryOperation
			logs := testutil.CaptureLog(t)

			if tc.name == "scoped" {
				stats, _, err := engine.ReconcileWatchRootsWithStats(t.Context(), roots, false, nil)
				require.NoError(t, err)
				require.Equal(t, 1, stats.Failed)
			} else {
				require.NoError(t, engine.ReconcileProviderRootsGrouped(t.Context(), []ProviderRootsGroup{
					{Agent: parser.AgentClaude, Roots: roots[:1]},
					{Agent: parser.AgentClaude, Roots: roots[1:]},
				}))
				require.Equal(t, 1, engine.LastSyncStats().Failed)
			}

			records := operationLogRecords(t, logs.Take())
			require.NotEmpty(t, records)
			id := records[0]["operation"]
			assert.Equal(t, []map[string]string{
				{
					"operation": id, "kind": tc.kind, "agent": "all",
					"roots": "2", "paths": "0", "lost_events": "false", "full": "false",
					"state": "finished", "phase": "finalizing", "elapsed": "duration",
					"lock_wait": "duration", "running": "duration", "canceled": "false",
					"error": "false", "pass": tc.wantPass, "pages": tc.wantPages,
					"sources_done": "2", "sources_total": "2", "total_known": "true",
					"updated": "0", "unchanged": "2", "errors": "1", "deferred": "0",
				},
			}, records)
		})
	}
}

func TestWatcherDiagnosticsPreservePostSyncError(t *testing.T) {
	database := openTestDB(t)
	root := filepath.Join(t.TempDir(), "projects")
	ids := writeClaudeCorpus(t, root, 1)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	engine.operationDiagnostics.reportAfter = reportEveryOperation
	logs := testutil.CaptureLog(t)
	sentinel := errors.New("post-sync work failed")
	_, err := engine.SyncWatchBatchThenRun(t.Context(), filewatch.WatchBatch{
		Paths: []string{filepath.Join(root, "project", ids[0]+".jsonl")},
	}, nil, func() error { return sentinel })
	require.ErrorIs(t, err, sentinel)
	records := operationLogRecords(t, logs.Take())
	require.NotEmpty(t, records)
	id := records[0]["operation"]
	assert.Equal(t, []map[string]string{
		{
			"operation": id, "kind": "watcher", "agent": "all",
			"roots": "0", "paths": "1", "lost_events": "false", "full": "false",
			"state": "finished", "phase": "post_sync", "elapsed": "duration",
			"lock_wait": "duration", "running": "duration", "canceled": "false",
			"error": "true", "pass": "0", "pages": "0", "sources_done": "0",
			"sources_total": "0", "total_known": "false", "updated": "1",
			"unchanged": "0", "errors": "0", "deferred": "0",
		},
	}, records)
}

func TestMaintenanceLockOwnersAppearInWaitingDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Engine, func() error) error
	}{
		{name: "blocking", run: (*Engine).RunExclusive},
		{name: "try lock", run: (*Engine).TryRunExclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := testutil.CaptureLog(t)
			engine := bareEngine(&Engine{})
			entered, release := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- tc.run(engine, func() error {
					close(entered)
					<-release
					return nil
				})
			}()
			t.Cleanup(func() {
				close(release)
				require.NoError(t, <-done)
			})
			<-entered
			waiter := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "reconciliation"})
			defer waiter.finish(t.Context(), nil)
			waiter.writeLog(t.Context(), "heartbeat", nil)
			records := operationLogRecords(t, logs.Take())
			require.Len(t, records, 1)
			ownerID, err := strconv.ParseUint(records[0]["active_operation"], 10, 64)
			require.NoError(t, err)
			require.NotZero(t, ownerID, "every engine lock owner must register an operation")
			// The compiler numbers the closure that called the lock helper.
			kind := records[0]["active_kind"]
			assert.True(t, strings.HasPrefix(kind, "sync.TestMaintenanceLockOwnersAppearInWaitingDiagnostics."), kind)
			assert.Equal(t, map[string]string{
				"operation": strconv.FormatUint(waiter.id, 10), "kind": "reconciliation", "agent": "all",
				"roots": "0", "paths": "0", "lost_events": "false", "full": "false",
				"state": "heartbeat", "phase": "waiting", "elapsed": "duration",
				"lock_wait": "duration", "running": "duration", "canceled": "false",
				"error": "false", "pass": "0", "pages": "0", "sources_done": "0",
				"sources_total": "0", "total_known": "false", "updated": "0",
				"unchanged": "0", "errors": "0", "deferred": "0",
				"active_operation": strconv.FormatUint(ownerID, 10), "active_kind": kind,
				"active_running": "duration",
			}, records[0])
		})
	}
}

func TestStartupBackfillLockOwner(t *testing.T) {
	logs := testutil.CaptureLog(t)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.ReleaseStartupMaintenance()
	database.Mu.Lock()
	done := make(chan error, 1)
	go func() { done <- engine.RunStartupProjectIdentityBackfill(t.Context()) }()
	defer func() {
		database.Mu.Unlock()
		require.NoError(t, <-done)
	}()
	require.Eventually(t, func() bool {
		owner := engine.syncMu.owner.Load()
		return owner != nil && owner.kind == "project_identity_backfill"
	}, 5*time.Second, time.Millisecond)
	waiter := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "reconciliation"})
	defer waiter.finish(t.Context(), nil)
	waiter.writeLog(t.Context(), "heartbeat", nil)
	assert.Contains(t, logs.Take(), "active_kind=project_identity_backfill")
}

func TestStartupBackfillLogsWithoutWaiter(t *testing.T) {
	logs := testutil.CaptureLog(t)
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.operationDiagnostics.reportAfter = reportEveryOperation
	engine.ReleaseStartupMaintenance()
	require.NoError(t, engine.RunStartupProjectIdentityBackfill(t.Context()))
	records := operationLogRecords(t, logs.Take())
	require.Len(t, records, 1)
	assert.Equal(t, "project_identity_backfill", records[0]["kind"])
	assert.Equal(t, "finished", records[0]["state"])
}

func TestWriteTurnLogsSuccessfulRemoteImport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := testutil.CaptureLog(t)
		engine := bareEngine(&Engine{})
		engine.syncMu.Lock()
		done := make(chan error, 1)
		go func() {
			release, err := HoldWriteTurn(WithWriteTurn(t.Context(), engine.HoldExclusiveCtx))
			if err == nil {
				time.Sleep(syncOperationHeartbeatInterval + time.Second)
				release()
			}
			done <- err
		}()
		synctest.Wait()
		time.Sleep(syncOperationHeartbeatInterval)
		synctest.Wait()
		engine.syncMu.Unlock()
		require.NoError(t, <-done)

		records := operationLogRecords(t, logs.Take())
		require.Len(t, records, 3)
		assert.Equal(t, "waiting", records[0]["phase"])
		assert.Contains(t, records[0]["active_kind"], "sync.TestWriteTurnLogsSuccessfulRemoteImport.")
		assert.Equal(t, "processing", records[1]["phase"])
		for i, state := range []string{"heartbeat", "heartbeat", "finished"} {
			assert.Equal(t, "remote_import", records[i]["kind"])
			assert.Equal(t, state, records[i]["state"])
			assert.Equal(t, "false", records[i]["canceled"])
		}
	})
}

func TestCodexRetryLogLockOwner(t *testing.T) {
	logs := testutil.CaptureLog(t)
	factory, ok := providers.FactoryByType(parser.AgentCodex)
	require.True(t, ok)
	engine := withTestSources(bareEngine(&Engine{}), &sessionwrite.SourceSet{
		ProviderFactories: map[parser.AgentType]parser.ProviderFactory{parser.AgentCodex: factory},
	})
	// Pause the job at its check for pending discovery, after it takes the lock.
	engine.discovery.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- engine.SyncCodexRetryLogs(t.Context()) }()
	t.Cleanup(func() {
		engine.discovery.mu.Unlock()
		require.NoError(t, <-done)
	})
	require.Eventually(t, func() bool {
		return engine.operationDiagnostics.active.Load() != nil
	}, 5*time.Second, time.Millisecond)
	waiter := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "reconciliation"})
	defer waiter.finish(t.Context(), nil)
	waiter.writeLog(t.Context(), "heartbeat", nil)
	records := operationLogRecords(t, logs.Take())
	require.Len(t, records, 1)
	assert.Equal(t, "codex_retry_logs", records[0]["active_kind"])
}

func TestQueuedMaintenanceRegistersAsNewLockOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := testutil.CaptureLog(t)
		engine := bareEngine(&Engine{})
		waiter := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "reconciliation"})
		defer waiter.finish(t.Context(), nil)
		engine.syncMu.Lock()
		waiter.writeLog(t.Context(), "heartbeat", nil)
		entered, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- engine.RunExclusive(func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		synctest.Wait()
		require.Equal(t, 1, engine.syncMu.waiting(), "maintenance must queue behind the holder")
		engine.syncMu.Unlock()
		<-entered
		waiter.writeLog(t.Context(), "heartbeat", nil)
		close(release)
		require.NoError(t, <-done)
		waiter.writeLog(t.Context(), "heartbeat", nil)

		records := operationLogRecords(t, logs.Take())
		require.Len(t, records, 3)
		first, second := records[0]["active_operation"], records[1]["active_operation"]
		require.NotEqual(t, "0", first)
		require.NotEqual(t, "0", second)
		assert.NotEqual(t, first, second, "the queued successor registers a new owner")
		assert.Equal(t, "0", records[2]["active_operation"], "release clears the successor's registration")
		assert.Equal(t, "none", records[2]["active_kind"])
	})
}

func TestEngineLockOwnershipSurvivesFailedTryAndClearsOnRelease(t *testing.T) {
	logs := testutil.CaptureLog(t)
	engine := bareEngine(&Engine{})
	waiter := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "reconciliation"})
	defer waiter.finish(t.Context(), nil)
	require.NoError(t, engine.RunExclusive(func() error {
		waiter.writeLog(t.Context(), "heartbeat", nil)
		assert.False(t, engine.syncMu.TryLock())
		waiter.writeLog(t.Context(), "heartbeat", nil)
		return nil
	}))
	waiter.writeLog(t.Context(), "heartbeat", nil)
	records := operationLogRecords(t, logs.Take())
	require.Len(t, records, 3)
	owner := records[0]["active_operation"]
	require.NotEmpty(t, owner)
	require.NotEqual(t, "0", owner)
	assert.Equal(t, owner, records[1]["active_operation"])
	assert.Equal(t, "0", records[2]["active_operation"])
	assert.Equal(t, "none", records[2]["active_kind"])
}

func TestSyncOperationHeartbeatReportsOwnerAndStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := testutil.CaptureLog(t)
		engine := bareEngine(&Engine{})
		owner := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "watcher"})
		engine.syncMu.Lock()
		owner.acquiredLock()
		synctest.Wait()
		logs.Take()

		time.Sleep(29 * time.Second)
		synctest.Wait()
		assert.Empty(t, logs.Take(), "short operations need no heartbeat")

		waiter := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "reconciliation"})
		synctest.Wait()
		logs.Take()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		records := operationLogRecords(t, logs.Take())
		var waiting []map[string]string
		for _, record := range records {
			if record["kind"] == "reconciliation" {
				waiting = append(waiting, record)
			}
		}
		assert.Equal(t, []map[string]string{{
			"operation": strconv.FormatUint(waiter.id, 10), "kind": "reconciliation", "agent": "all",
			"roots": "0", "paths": "0", "lost_events": "false", "full": "false",
			"state": "heartbeat", "phase": "waiting", "elapsed": "duration",
			"lock_wait": "duration", "running": "duration", "canceled": "false",
			"error": "false", "pass": "0", "pages": "0", "sources_done": "0",
			"sources_total": "0", "total_known": "false", "updated": "0",
			"unchanged": "0", "errors": "0", "deferred": "0",
			"active_operation": strconv.FormatUint(owner.id, 10), "active_kind": "watcher",
			"active_running": "duration",
		}}, waiting)

		owner.finish(t.Context(), nil)
		engine.syncMu.Unlock()
		engine.syncMu.Lock()
		waiter.acquiredLock()
		waiter.beginReconciliation()
		waiter.discovered(260, true)
		waiter.beginPage()
		waiter.pageProgress(Progress{Phase: PhaseSyncing, SessionsDone: 256})
		waiter.beginPage()
		waiter.pageProgress(Progress{Phase: PhaseSyncing, SessionsDone: 4})
		logs.Take()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		output := logs.Take()
		assert.Contains(t, output, "lock_wait=30s running=30s")
		assert.Contains(t, output, "sources_done=260 sources_total=260")
		assert.NotContains(t, output, "active_operation=")
		assert.NotContains(t, output, "kind=watcher")

		waiter.finish(t.Context(), nil)
		engine.syncMu.Unlock()
		logs.Take()
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Empty(t, logs.Take(), "finished operations must stop their observers")
	})
}

func TestSyncOperationYieldPreservesOwnershipTimingAndCounters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := testutil.CaptureLog(t)
		engine := bareEngine(&Engine{})
		ctx := t.Context()
		owner := engine.beginSyncOperation(ctx, syncOperationScope{kind: "grouped_reconciliation", roots: 2})
		engine.syncMu.Lock()
		owner.acquiredLock()
		owner.beginReconciliation()
		owner.recordStats(SyncStats{Synced: 2})
		synctest.Wait()
		logs.Take()

		// Yield the lock: ownership clears and the running clock stops.
		owner.beforeYield()
		engine.syncMu.Unlock()
		assert.Nil(t, engine.operationDiagnostics.active.Load(), "yield must clear the active operation")
		time.Sleep(30 * time.Second)
		synctest.Wait()
		output := logs.Take()
		records := operationLogRecords(t, output)
		var heartbeats []map[string]string
		for _, record := range records {
			if record["operation"] == strconv.FormatUint(owner.id, 10) && record["state"] == "heartbeat" {
				heartbeats = append(heartbeats, record)
			}
		}
		require.Len(t, heartbeats, 1, "one heartbeat during the yield")
		assert.Contains(t, output, "lock_wait=30s running=0s", "yield wait must count as lock_wait, not running")

		// While the lock is yielded, a waiting operation sees no holder.
		waiter := engine.beginSyncOperation(ctx, syncOperationScope{kind: "reconciliation"})
		synctest.Wait()
		logs.Take()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		records = operationLogRecords(t, logs.Take())
		var waiting []map[string]string
		for _, record := range records {
			if record["operation"] == strconv.FormatUint(waiter.id, 10) && record["state"] == "heartbeat" {
				waiting = append(waiting, record)
			}
		}
		require.Len(t, waiting, 1, "one heartbeat for the waiter")
		assert.Equal(t, "0", waiting[0]["active_operation"], "yielded lock has no active operation")
		assert.Equal(t, "none", waiting[0]["active_kind"], "yielded lock has no active kind")

		// The sync that takes the yielded lock registers itself and clears
		// ownership when it finishes.
		other := engine.beginSyncOperation(ctx, syncOperationScope{kind: "watcher"})
		engine.syncMu.Lock()
		other.acquiredLock()
		assert.Same(t, other, engine.operationDiagnostics.active.Load(), "taking the lock must register the new holder")
		other.finish(ctx, nil)
		engine.syncMu.Unlock()
		assert.Nil(t, engine.operationDiagnostics.active.Load(), "finishing must clear the active operation")
		logs.Take()

		// Reacquiring restores ownership, and later work reported through
		// the active operation still lands on this operation. Waiters see
		// the pass under its own identity again, not its calling function.
		engine.syncMu.Lock()
		owner.afterYield()
		assert.Same(t, owner, engine.operationDiagnostics.active.Load(), "reacquiring must restore the active operation")
		waiter.writeLog(ctx, "heartbeat", nil)
		records = operationLogRecords(t, logs.Take())
		require.Len(t, records, 1)
		assert.Equal(t, strconv.FormatUint(owner.id, 10), records[0]["active_operation"], "reacquired pass owns the lock again")
		assert.Equal(t, "grouped_reconciliation", records[0]["active_kind"], "reacquired pass reports its own kind")
		engine.operationDiagnostics.active.Load().recordStats(SyncStats{Synced: 3})
		owner.finish(ctx, nil)
		engine.syncMu.Unlock()
		output = logs.Take()
		records = operationLogRecords(t, output)
		var finished []map[string]string
		for _, record := range records {
			if record["operation"] == strconv.FormatUint(owner.id, 10) && record["state"] == "finished" {
				finished = append(finished, record)
			}
		}
		require.Len(t, finished, 1, "one finished record for the owner")
		assert.Contains(t, output, "lock_wait=1m0s running=0s", "finished record must include the yield wait, not count it as running")
		assert.Equal(t, "5", finished[0]["updated"], "counters recorded after the yield must accumulate")
		assert.NotContains(t, finished[0], "active_operation", "finished record of a lock holder names no active operation")

		waiter.finish(ctx, nil)
	})
}

func TestSyncOperationCancellationKeepsExclusiveWorkUnchanged(t *testing.T) {
	sentinel := errors.New("exclusive work failed")
	for _, tc := range []struct {
		name       string
		canceled   bool
		workError  error
		wantError  error
		wantCalled bool
		wantPhase  string
	}{
		{name: "canceled", canceled: true, wantError: context.Canceled, wantPhase: "waiting"},
		{name: "work error", workError: sentinel, wantError: sentinel, wantCalled: true, wantPhase: "processing"},
		{name: "success", wantCalled: true, wantPhase: "processing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := testutil.CaptureLog(t)
			engine := bareEngine(&Engine{})
			engine.operationDiagnostics.reportAfter = reportEveryOperation
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			called := false
			err := engine.RunExclusiveCtx(ctx, func() error {
				called = true
				return tc.workError
			})
			require.ErrorIs(t, err, tc.wantError)
			assert.Equal(t, tc.wantCalled, called)
			records := operationLogRecords(t, logs.Take())
			require.NotEmpty(t, records)
			id := records[0]["operation"]
			finished := map[string]string{
				"operation": id, "kind": "sync.TestSyncOperationCancellationKeepsExclusiveWorkUnchanged.func1", "agent": "all",
				"roots": "0", "paths": "0", "lost_events": "false", "full": "false",
				"state": "finished", "phase": tc.wantPhase, "elapsed": "duration",
				"lock_wait": "duration", "running": "duration", "canceled": strconv.FormatBool(tc.canceled),
				"error": strconv.FormatBool(tc.wantError != nil), "pass": "0", "pages": "0", "sources_done": "0",
				"sources_total": "0", "total_known": "false", "updated": "0",
				"unchanged": "0", "errors": "0", "deferred": "0",
			}
			if tc.canceled {
				finished["active_operation"], finished["active_kind"] = "0", "none"
				finished["active_running"] = "duration"
			}
			assert.Equal(t, []map[string]string{finished}, records)
		})
	}
}

type diagnosticCountFailureSpool struct {
	reconciliationSpoolStore
}

func (spool *diagnosticCountFailureSpool) Count(context.Context) (int, error) {
	return 0, errors.New("diagnostic source count unavailable")
}

func TestRecoveryDiagnosticCountFailureDoesNotAbortSync(t *testing.T) {
	database := openTestDB(t)
	root := filepath.Join(t.TempDir(), "projects")
	ids := writeClaudeCorpus(t, root, 1)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	engine.operationDiagnostics.reportAfter = reportEveryOperation
	factory := engine.reconciliationSpoolFactory
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := factory(ctx, path)
		if err != nil {
			return nil, err
		}
		return &diagnosticCountFailureSpool{reconciliationSpoolStore: spool}, nil
	}
	logs := testutil.CaptureLog(t)
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(t.Context(), nil, true))
	session, err := database.GetSession(t.Context(), ids[0])
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Contains(t, logs.Take(), "sources_done=1 sources_total=0 total_known=false updated=1")
}

func TestSyncOperationQuickOperationsWriteNothing(t *testing.T) {
	database := openTestDB(t)
	root := filepath.Join(t.TempDir(), "projects")
	ids := writeClaudeCorpus(t, root, 1)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	logs := testutil.CaptureLog(t)
	_, err := engine.SyncWatchBatchThenRun(t.Context(), filewatch.WatchBatch{
		Paths: []string{filepath.Join(root, "project", ids[0]+".jsonl")},
	}, nil, nil)
	require.NoError(t, err)
	require.NoError(t, engine.RunExclusiveCtx(t.Context(), func() error { return nil }))
	session, err := database.GetSession(t.Context(), ids[0])
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Empty(t, operationLogRecords(t, logs.Take()), "routine operations must not log")
}

func TestSyncOperationSlowOperationReportsOnlyHeartbeatAndFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := testutil.CaptureLog(t)
		engine := bareEngine(&Engine{})
		op := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "full_sync"})
		op.acquiredLock()
		time.Sleep(45 * time.Second)
		synctest.Wait()
		op.finish(t.Context(), nil)
		var states []string
		for _, record := range operationLogRecords(t, logs.Take()) {
			states = append(states, record["state"])
		}
		assert.Equal(t, []string{"heartbeat", "finished"}, states)
	})
}

func TestHandoffLiveReportsLiveWorkToItsOwnOperation(t *testing.T) {
	engine := bareEngine(&Engine{})
	engine.operationDiagnostics.reportAfter = reportEveryOperation
	logs := testutil.CaptureLog(t)
	pass := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "full_sync"})
	engine.syncMu.Lock()
	pass.acquiredLock()
	pass.recordStats(SyncStats{Synced: 2})
	done := make(chan struct{})
	go func() {
		defer close(done)
		live := engine.beginSyncOperation(t.Context(), syncOperationScope{kind: "watcher"})
		engine.syncMu.LockLive()
		live.acquiredLock()
		engine.operationDiagnostics.active.Load().recordStats(SyncStats{Synced: 7})
		live.finish(t.Context(), nil)
		engine.syncMu.Unlock()
	}()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(t.Context()))
	testutil.RequireReceiveWithin(t, done, 10*time.Second)
	assert.Same(t, pass, engine.operationDiagnostics.active.Load(), "the pass must own diagnostics again after the handoff")
	engine.operationDiagnostics.active.Load().recordStats(SyncStats{Synced: 1})
	pass.finish(t.Context(), nil)
	engine.syncMu.Unlock()
	updated := make(map[string]string)
	for _, record := range operationLogRecords(t, logs.Take()) {
		updated[record["kind"]] = record["updated"]
	}
	assert.Equal(t, map[string]string{"watcher": "7", "full_sync": "3"}, updated)
}

func TestHandoffLiveDrainKeepsWatcherWorkOutOfPass(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "drained")
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	engine.operationDiagnostics.reportAfter = reportEveryOperation
	logs := testutil.CaptureLog(t)
	sink := filewatch.NewEventSink(32, 4096)
	done := make(chan error, 1)
	sink.OfferFlush(&filewatch.FlushWork{Batch: filewatch.WatchBatch{Paths: []string{filepath.Join(root, "project", "drained.jsonl")}}, Done: done})
	ctx := context.WithValue(t.Context(), liveDrainKey{}, &liveDrain{sink: sink})
	pass := engine.beginSyncOperation(ctx, syncOperationScope{kind: "full_sync"})
	finishPass := gosync.OnceFunc(func() { pass.finish(ctx, nil) })
	engine.syncMu.Lock()
	// Release before engine.Close, whose final signal flush takes syncMu.
	defer engine.syncMu.Unlock()
	defer finishPass()
	pass.acquiredLock()
	pass.recordStats(SyncStats{Synced: 2})

	require.True(t, engine.handoffLive(ctx), "the queued watcher batch must drain in place")
	require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
	session, err := archive.GetSession(t.Context(), "drained")
	require.NoError(t, err)
	require.NotNil(t, session, "the drained batch must have synced its session")
	assert.Same(t, pass, engine.operationDiagnostics.active.Load(), "the pass must own diagnostics again after an in-place drain")
	engine.operationDiagnostics.active.Load().recordStats(SyncStats{Synced: 1})
	finishPass()

	records := operationLogRecords(t, logs.Take())
	require.Len(t, records, 1)
	assert.Equal(t, "full_sync", records[0]["kind"])
	assert.Equal(t, "3", records[0]["updated"], "the drained batch must not count toward the pass")
}

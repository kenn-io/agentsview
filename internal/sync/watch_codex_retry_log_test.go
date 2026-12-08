package sync_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexRetryLogSyncAndRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	env := setupTestEnv(t, WithCodexDirs([]string{root}))
	initial := checkpointCodexInitial()
	rollout := writeCheckpointCodexSession(t, env, initial)
	sessionID := "codex:" + checkpointTestUUID
	query := db.CodexRetryFilter{SessionID: sessionID}
	list := func() []db.CodexRetryEvent {
		t.Helper()
		events, err := env.db.ListCodexRetryEvents(ctx, query)
		require.NoError(t, err)
		return events
	}

	// A missing store does not block the first transcript sync.
	require.Equal(t, 1, env.engine.SyncAll(ctx, nil).Synced)
	assert.Empty(t, list())
	session, err := env.db.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)

	logPath := filepath.Join(home, parser.CodexRetryLogFilename)
	store := openCodexRetryTestStore(t, logPath)
	_, err = store.ExecContext(ctx, `CREATE TABLE logs (id INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	// A captured or older log database may be missing the expected columns.
	updated := initial + "\n" + testjsonl.CodexMsgJSON("user", "follow-up", "2024-01-01T10:01:00Z") + "\n"
	require.NoError(t, os.WriteFile(rollout, []byte(updated), 0o600))
	stats := env.engine.SyncAll(ctx, nil)
	assert.Equal(t, 1, stats.Synced)
	assert.Zero(t, stats.Failed)
	assert.Empty(t, list())
	_, err = store.ExecContext(ctx, `DROP TABLE logs; CREATE TABLE logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, ts_nanos INTEGER NOT NULL,
		level TEXT NOT NULL, target TEXT NOT NULL, feedback_log_body TEXT, thread_id TEXT
	)`)
	require.NoError(t, err)
	const capacity = "Selected model is at capacity."
	const transport = "Transport error."
	appendLog := func(seconds int64, reason string) {
		t.Helper()
		_, err := store.ExecContext(ctx, `INSERT INTO logs(ts, ts_nanos, level, target, feedback_log_body, thread_id)
			VALUES (?, 0, 'WARN', 'codex_core::responses_retry', ?, ?)`, seconds,
			`stream disconnected - retrying sampling request (1/5) retries=1 max_retries=5 wait=183ms sampling_error=`+reason, checkpointTestUUID)
		require.NoError(t, err)
	}
	const ts int64 = 1704103200
	appendLog(ts, capacity)
	// Neither a same-named file outside Codex home nor a logs-only event
	// may parse a modified rollout or discover new transcript files.
	unrelated := filepath.Join(t.TempDir(), parser.CodexRetryLogFilename)
	unrelatedStore := openCodexRetryTestStore(t, unrelated)
	createCodexRetryTestLogs(t, unrelatedStore)
	addCodexRetryTestLog(t, unrelatedStore, checkpointTestUUID, "outside Codex home")
	require.NoError(t, env.engine.SyncPathsContext(ctx, []string{unrelated}))
	assert.Empty(t, list())
	written := updated + testjsonl.CodexMsgJSON("user", "not read by log sync", "2024-01-01T10:02:00Z") + "\n"
	require.NoError(t, os.WriteFile(rollout, []byte(written), 0o600))
	before, err := env.db.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.NoError(t, sync.ApplyWatchBatch(ctx, env.engine, sync.WatchBatch{Paths: []string{logPath + "-wal"}}, nil))
	after, err := env.db.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, after)
	assert.Equal(t, before.MessageCount, after.MessageCount)
	got := list()
	require.Len(t, got, 1)
	assert.Equal(t, capacity, got[0].Reason)

	appendLog(ts+1, transport)
	plan, err := env.engine.PlanChangedPathsContext(ctx, []string{logPath, logPath + "-wal", logPath + "-shm"})
	require.NoError(t, err)
	assert.Empty(t, plan.Files)
	assert.Empty(t, plan.FallbackProviders)
	res, err := env.engine.SyncChangedPathPlanContext(ctx, plan, nil)
	require.NoError(t, err)
	assert.Zero(t, res.FilesProcessed)
	archived := list()
	require.Len(t, archived, 2)

	// A replacement log window can reuse the saved row ID. Keep the
	// original row and insert a different warning at the lost anchor.
	const replacementReason = "Replacement warning: model capacity exhausted."
	var anchor int64
	require.NoError(t, env.db.Reader().QueryRow(ctx, `SELECT row_id FROM codex_retry_cursors`).Scan(&anchor))
	_, err = store.ExecContext(ctx, `INSERT OR REPLACE INTO logs(id, ts, ts_nanos, level, target, feedback_log_body, thread_id)
		VALUES (?, ?, 0, 'WARN', 'codex_core::responses_retry', ?, ?)`, anchor, ts+2,
		`retries=1 max_retries=5 wait=183ms sampling_error=`+replacementReason, checkpointTestUUID)
	require.NoError(t, err)
	require.NoError(t, env.engine.SyncPathsContext(ctx, []string{logPath + "-wal"}))
	replacement := got[0]
	replacement.OccurredAt = time.Unix(ts+2, 0).UTC()
	replacement.Reason = replacementReason
	assert.ElementsMatch(t, append(archived, replacement), list())
	_, err = store.ExecContext(ctx, `DELETE FROM logs`)
	require.NoError(t, err)
	resyncStats := env.engine.ResyncAll(ctx, nil)
	assert.False(t, resyncStats.Aborted, "%+v", resyncStats)
	assert.Zero(t, resyncStats.Failed)
	assert.Len(t, list(), 3)

	groups, err := env.db.SummarizeCodexRetryEvents(ctx, db.CodexRetryFilter{
		Since: time.Unix(ts, 0), Until: time.Unix(ts+3, 0), ErrorText: "CAPACITY",
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []db.CodexRetryGroup{
		{Reason: capacity, Count: 1, TotalWaitNS: int64(183 * time.Millisecond)},
		{Reason: replacementReason, Count: 1, TotalWaitNS: int64(183 * time.Millisecond)},
	}, groups)

	require.NoError(t, env.db.DeleteSession(ctx, sessionID))
	assert.Empty(t, list())
	appendLog(ts+3, capacity)
	require.NoError(t, env.engine.SyncPathsContext(ctx, []string{logPath}))
	assert.Empty(t, list(), "permanent deletion must survive a later provider log event")
}

func TestCodexRetryLogNativeWatcherQuietsAfterWALClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	archive := dbtest.OpenTestDB(t)
	cwd := filepath.Join(home, "workspace")
	engine := sync.NewEngine(ctx, archive, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "local", IncludeCwdPrefixes: []string{cwd},
	})
	t.Cleanup(engine.Close)
	rollout := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+checkpointTestUUID+".jsonl")
	require.NoError(t, os.WriteFile(rollout, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(checkpointTestUUID, cwd, "codex_cli_rs", "2024-01-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "synthetic", "2024-01-01T10:00:01Z"),
	)), 0o600))
	path := filepath.Join(home, parser.CodexRetryLogFilename)
	store := openCodexRetryTestStore(t, path)
	createCodexRetryTestLogs(t, store)
	addCodexRetryTestLog(t, store, "019eb791-cf7d-75c1-8439-9ed74c122c0a", "waiting for rollout")
	addCodexRetryTestLog(t, store, checkpointTestUUID, "initial")
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	var lastBatch atomic.Pointer[time.Time]
	watcher, err := sync.NewWatcherWithCallback(50*time.Millisecond, 50*time.Millisecond,
		func(ctx context.Context, batch sync.WatchBatch) error {
			lastBatch.Store(new(time.Now()))
			return sync.ApplyWatchBatch(ctx, engine, batch, nil)
		}, nil, sync.WatcherOptions{})
	require.NoError(t, err)
	t.Cleanup(watcher.Stop)
	results := watcher.RegisterRoots([]sync.WatchRoot{{
		Path:   home,
		Exists: true,
		Scopes: []sync.WatchScope{{Agent: string(parser.AgentCodex), SyncDir: root}},
	}}, 10)
	require.Equal(t, []sync.RecursiveWatchResult{{Watched: 1}}, results)
	require.NoError(t, watcher.Start())

	const reason = "checkpointed at close"
	addCodexRetryTestLog(t, store, checkpointTestUUID, reason)
	require.NoError(t, store.Close())
	closedAt := time.Now()
	require.Eventually(t, func() bool {
		events, err := archive.ListCodexRetryEvents(ctx, db.CodexRetryFilter{SessionID: "codex:" + checkpointTestUUID})
		return err == nil && slices.ContainsFunc(events, func(event db.CodexRetryEvent) bool { return event.Reason == reason })
	}, 5*time.Second, 25*time.Millisecond, "native watcher must collect the checkpointed warning")

	// Allow the read's own notifications to drain, then require a quiet
	// window longer than the native backend's 500 ms FSEvents latency.
	const quiet = 1500 * time.Millisecond
	require.Eventually(t, func() bool {
		last := lastBatch.Load()
		return last != nil && time.Since(closedAt) >= quiet && time.Since(*last) >= quiet
	}, 5*time.Second, 25*time.Millisecond, "reader-created WAL events must stop waking the watcher")
}

func TestCodexRetryLogDisabledProvider(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	rollout := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+checkpointTestUUID+".jsonl")
	require.NoError(t, os.WriteFile(rollout, []byte(checkpointCodexInitial()), 0o600))
	logPath := filepath.Join(home, parser.CodexRetryLogFilename)
	store := openCodexRetryTestStore(t, logPath)
	createCodexRetryTestLogs(t, store)
	addCodexRetryTestLog(t, store, checkpointTestUUID, "historical warning")

	archive := dbtest.OpenTestDB(t)
	dirs := map[parser.AgentType][]string{parser.AgentCodex: {root}}
	disabled := []parser.AgentType{parser.AgentCodex}
	engine := sync.NewEngine(ctx, archive, sync.EngineConfig{
		AgentDirs: dirs, DisabledAgents: disabled, Machine: "local",
	})
	t.Cleanup(engine.Close)
	list := func() []db.CodexRetryEvent {
		t.Helper()
		events, err := archive.ListCodexRetryEvents(ctx, db.CodexRetryFilter{SessionID: "codex:" + checkpointTestUUID})
		require.NoError(t, err)
		return events
	}

	assert.Zero(t, engine.SyncAll(ctx, nil).Synced)
	assert.Empty(t, list(), "an initially disabled provider must not collect warnings")

	engine.ReconfigureSources(sync.SourceConfig{AgentDirs: dirs})
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	history := list()
	require.Len(t, history, 1)
	assert.Equal(t, "historical warning", history[0].Reason)

	plan, err := engine.PlanChangedPathsContext(ctx, []string{logPath + "-wal"})
	require.NoError(t, err)
	engine.ReconfigureSources(sync.SourceConfig{AgentDirs: dirs, DisabledAgents: disabled})
	addCodexRetryTestLog(t, store, checkpointTestUUID, "warning after the plan's provider was disabled")
	_, err = engine.SyncChangedPathPlanContext(ctx, plan, nil)
	require.NoError(t, err)
	assert.Equal(t, history, list(), "a stale plan must respect the current diagnostic store configuration")

	addCodexRetryTestLog(t, store, checkpointTestUUID, "warning before WAL sync")
	require.NoError(t, engine.SyncPathsContext(ctx, []string{logPath + "-wal"}))
	assert.Equal(t, history, list(), "a disabled provider must leave archived warnings unchanged on a WAL event")
	addCodexRetryTestLog(t, store, checkpointTestUUID, "warning before full sync")
	assert.Zero(t, engine.SyncAll(ctx, nil).Synced)
	assert.Equal(t, history, list(), "a disabled provider must leave archived warnings unchanged on full sync")
}

func TestCodexRetryLogWorkspaceAdmission(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	allowed, denied := filepath.Join(home, "client-a"), filepath.Join(home, "client-b")
	require.NoError(t, os.MkdirAll(root, 0o700))
	archive := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "local", IncludeCwdPrefixes: []string{allowed},
	}
	engine := sync.NewEngine(ctx, archive, cfg)
	t.Cleanup(engine.Close)
	writeRollout := func(thread, cwd string) string {
		t.Helper()
		path := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+thread+".jsonl")
		body := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(thread, cwd, "codex_cli_rs", "2024-01-01T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "synthetic", "2024-01-01T10:00:01Z"),
		)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	const (
		allowID = checkpointTestUUID
		denyID  = "019eb791-cf7d-75c1-8439-9ed74c122c02"
		lateID  = "019eb791-cf7d-75c1-8439-9ed74c122c03"
	)
	writeRollout(allowID, allowed)
	writeRollout(denyID, denied)
	logPath := filepath.Join(home, parser.CodexRetryLogFilename)
	store := openCodexRetryTestStore(t, logPath)
	createCodexRetryTestLogs(t, store)
	addCodexRetryTestLog(t, store, lateID, "late arrival")
	// The first page has no admitted rows; later pages must still import
	// allowed warnings without advancing the anchor past the late thread.
	_, err := store.ExecContext(ctx, `WITH RECURSIVE n(i) AS (
		SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 255
	) INSERT INTO logs(ts, ts_nanos, level, target, feedback_log_body, thread_id)
	SELECT 1704103200, i, 'WARN', 'codex_core::responses_retry',
	'retries=1 max_retries=5 wait=183ms sampling_error=excluded workspace', ? FROM n`, denyID)
	require.NoError(t, err)
	addCodexRetryTestLog(t, store, allowID, "allowed workspace")

	check := func(want []string) {
		t.Helper()
		events, err := archive.ListCodexRetryEvents(ctx, db.CodexRetryFilter{})
		require.NoError(t, err)
		var reasons []string
		for _, event := range events {
			reasons = append(reasons, event.Reason)
		}
		assert.ElementsMatch(t, want, reasons)
		var rows int
		require.NoError(t, archive.Reader().QueryRow(ctx, `SELECT count(*) FROM codex_retry_events`).Scan(&rows))
		assert.Equal(t, len(want), rows, "excluded diagnostic text must not be present in SQLite")
	}
	walOnly := func() {
		t.Helper()
		require.NoError(t, sync.ApplyWatchBatch(ctx, engine, sync.WatchBatch{Paths: []string{logPath + "-wal"}}, nil))
	}
	walOnly()
	check(nil) // The logs arrived before either rollout was admitted.
	stats := engine.SyncAll(ctx, nil)
	assert.Equal(t, 1, stats.Synced)
	assert.Zero(t, stats.Failed)
	check([]string{"allowed workspace"})
	for _, id := range []string{denyID, lateID} {
		session, err := archive.GetSession(ctx, "codex:"+id)
		require.NoError(t, err)
		assert.Nil(t, session)
	}

	addCodexRetryTestLog(t, store, denyID, "excluded WAL change")
	addCodexRetryTestLog(t, store, allowID, "allowed WAL change")
	walOnly()
	want := []string{"allowed workspace", "allowed WAL change"}
	check(want)
	// The late rollout arrives on its own, without another log notification.
	late := writeRollout(lateID, allowed)
	require.NoError(t, engine.SyncPathsContext(ctx, []string{late}))
	want = append(want, "late arrival")
	check(want)

	addCodexRetryTestLog(t, store, denyID, "excluded on rebuild")
	addCodexRetryTestLog(t, store, allowID, "allowed on rebuild")
	stats = engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "%+v", stats)
	assert.Zero(t, stats.Failed)
	want = append(want, "allowed on rebuild")
	check(want)

	// A narrower allowlist does not purge history, but a previously
	// archived thread still has to meet the current filter for new writes.
	_, err = store.ExecContext(ctx, "DELETE FROM logs")
	require.NoError(t, err)
	cfg.IncludeCwdPrefixes = []string{denied}
	narrow := sync.NewEngine(ctx, archive, cfg)
	t.Cleanup(narrow.Close)
	addCodexRetryTestLog(t, store, allowID, "now excluded")
	require.NoError(t, narrow.SyncPathsContext(ctx, []string{logPath + "-wal"}))
	check(want)
}

func TestCodexRetryLogPollRecoversAfterReadLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	env := setupTestEnv(t, WithCodexDirs([]string{root}))
	logPath := filepath.Join(filepath.Dir(root), parser.CodexRetryLogFilename)
	store, err := sql.Open("sqlite3", logPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	createCodexRetryTestLogs(t, store) // A rollback journal lets EXCLUSIVE block readers.
	groups := []sync.ProviderRootsGroup{{Agent: parser.AgentCodex, Roots: []string{root}}}
	poll := func() {
		t.Helper()
		require.NoError(t, env.engine.PollProviderRootsGrouped(ctx, groups, false))
	}
	poll()

	addCodexRetryTestLog(t, store, checkpointTestUUID, "synthetic lock test")
	conn, err := store.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, "BEGIN EXCLUSIVE")
	require.NoError(t, err)
	info, err := os.Stat(logPath)
	require.NoError(t, err)
	writeCheckpointCodexSession(t, env, checkpointCodexInitial())
	poll()
	session, err := env.db.GetSession(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.NotNil(t, session, "log contention cannot hold up transcript ingestion")
	events, err := env.db.ListCodexRetryEvents(ctx, db.CodexRetryFilter{})
	require.NoError(t, err)
	require.Empty(t, events)

	_, err = conn.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, err)
	after, err := os.Stat(logPath)
	require.NoError(t, err)
	require.Equal(t, info.ModTime(), after.ModTime())
	require.Equal(t, info.Size(), after.Size())
	poll()
	events, err = env.db.ListCodexRetryEvents(ctx, db.CodexRetryFilter{})
	require.NoError(t, err)
	require.Len(t, events, 1, "the next normal poll must recover the event without a new file change")
	assert.Equal(t, "synthetic lock test", events[0].Reason)
}

func TestCodexRetryLogArchiveVersionProtectsRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	path := filepath.Join(t.TempDir(), "archive.db")
	archive, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"}
	engine := sync.NewEngine(ctx, archive, cfg)
	t.Cleanup(engine.Close)
	rollout := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+checkpointTestUUID+".jsonl")
	require.NoError(t, os.WriteFile(rollout, []byte(checkpointCodexInitial()), 0o600))
	store := openCodexRetryTestStore(t, filepath.Join(home, parser.CodexRetryLogFilename))
	createCodexRetryTestLogs(t, store)
	addCodexRetryTestLog(t, store, checkpointTestUUID, "expired in Codex")
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	_, err = store.ExecContext(ctx, "DELETE FROM logs")
	require.NoError(t, err)

	var version int
	require.NoError(t, archive.Reader().QueryRow(ctx, "PRAGMA user_version").Scan(&version))
	assert.GreaterOrEqual(t, version, 211)

	// Reopen the current archive, then rebuild it after Codex has expired
	// the source row. Both the archived event and its cursor must survive.
	require.NoError(t, archive.Close())
	reopened, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	check := func() {
		t.Helper()
		var anchoredRows int
		require.NoError(t, reopened.Reader().QueryRow(ctx, `SELECT count(*) FROM codex_retry_cursors WHERE row_id = 1`).Scan(&anchoredRows))
		assert.Equal(t, 1, anchoredRows)
		events, err := reopened.ListCodexRetryEvents(ctx, db.CodexRetryFilter{})
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, "expired in Codex", events[0].Reason)
	}
	check()
	reopenedEngine := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(reopenedEngine.Close)
	stats := reopenedEngine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "%+v", stats)
	assert.Zero(t, stats.Failed)
	check()
}

func createCodexRetryTestLogs(t *testing.T, store *sql.DB) {
	t.Helper()
	_, err := store.ExecContext(t.Context(), `CREATE TABLE logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, ts_nanos INTEGER NOT NULL,
		level TEXT NOT NULL, target TEXT NOT NULL, feedback_log_body TEXT, thread_id TEXT
	)`)
	require.NoError(t, err)
}

func addCodexRetryTestLog(t *testing.T, store *sql.DB, thread, reason string) {
	t.Helper()
	_, err := store.ExecContext(t.Context(), `INSERT INTO logs(ts, ts_nanos, level, target, feedback_log_body, thread_id)
		VALUES (1704103200, 0, 'WARN', 'codex_core::responses_retry', ?, ?)`,
		"retries=1 max_retries=5 wait=183ms sampling_error="+reason, thread)
	require.NoError(t, err)
}

func openCodexRetryTestStore(t *testing.T, path string) *sql.DB {
	t.Helper()
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), "PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	return store
}

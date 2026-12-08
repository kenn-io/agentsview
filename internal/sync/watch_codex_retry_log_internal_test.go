package sync

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexRetryLogFramelessWALEventsDoNotRereadStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	store := filepath.Join(home, parser.CodexRetryLogFilename)
	source, err := sql.Open("sqlite3", store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	_, err = source.ExecContext(ctx, `CREATE TABLE logs (
		id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, ts_nanos INTEGER NOT NULL,
		level TEXT NOT NULL, target TEXT NOT NULL, feedback_log_body TEXT, thread_id TEXT
	); INSERT INTO logs (id, ts, ts_nanos, level, target) VALUES (1, 1704103200, 0, 'INFO', 'synthetic')`)
	require.NoError(t, err)
	archive := openTestDB(t)
	dirs := map[parser.AgentType][]string{parser.AgentCodex: {root}}
	engine := NewEngine(ctx, archive, EngineConfig{AgentDirs: dirs, Machine: "local"})
	t.Cleanup(engine.Close)
	wal := store + "-wal"
	require.NoError(t, engine.SyncPathsContext(ctx, []string{store}))
	checkCursor := func() {
		t.Helper()
		var row int64
		require.NoError(t, archive.Reader().QueryRow(ctx, `SELECT row_id FROM codex_retry_cursors`).Scan(&row))
		require.EqualValues(t, 1, row)
	}
	checkCursor()

	// An EXCLUSIVE rollback-journal lock leaves the content state unchanged,
	// but turns any attempted SQLite read into an observable pending retry.
	conn, err := source.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, "BEGIN EXCLUSIVE")
	require.NoError(t, err)
	for _, size := range []int{0, 32} {
		require.NoError(t, os.WriteFile(wal, make([]byte, size), 0o600))
		require.NoError(t, engine.SyncPathsContext(ctx, []string{wal}))
		assert.Empty(t, engine.pendingCodexRetryStores, "a %d-byte WAL must not reopen SQLite", size)
		require.NoError(t, os.Remove(wal))
		plan, err := engine.PlanChangedPathsContext(ctx, []string{wal})
		require.NoError(t, err)
		_, err = engine.SyncChangedPathPlanContext(ctx, plan, nil)
		require.NoError(t, err)
		assert.Empty(t, engine.pendingCodexRetryStores, "removing a %d-byte WAL must not reopen SQLite", size)
	}

	engine.ReconfigureSources(SourceConfig{AgentDirs: dirs, DisabledAgents: []parser.AgentType{parser.AgentCodex}})
	engine.ReconfigureSources(SourceConfig{AgentDirs: dirs})
	require.NoError(t, engine.SyncPathsContext(ctx, []string{wal}))
	assert.Len(t, engine.pendingCodexRetryStores, 1, "re-enabling must invalidate the completed snapshot")
	_, err = conn.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, err)
	require.NoError(t, engine.SyncPathsContext(ctx, []string{store}))
	require.Empty(t, engine.pendingCodexRetryStores)

	require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM codex_retry_cursors`)
		return err
	}))
	require.NoError(t, engine.SyncPathsContext(ctx, []string{wal}))
	checkCursor() // A cursor reset must replay the source even without a content change.
}

func TestCodexRetryLogAwaitingRolloutIgnoresFramelessWatchEvents(t *testing.T) {
	t.Parallel()
	for _, size := range []int{0, 32} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()
			checkAwaitingCodexRetryRollout(t, size)
		})
	}
}

func checkAwaitingCodexRetryRollout(t *testing.T, size int) {
	t.Helper()
	ctx := t.Context()
	home := t.TempDir()
	root, cwd := filepath.Join(home, "sessions"), filepath.Join(home, "workspace")
	require.NoError(t, os.MkdirAll(root, 0o700))
	store := filepath.Join(home, parser.CodexRetryLogFilename)
	wal, shm := store+"-wal", store+"-shm"
	const thread = "019eb791-cf7d-75c1-8439-9ed74c122c09"
	const reason = "late rollout warning"
	source, err := sql.Open("sqlite3", store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	_, err = source.ExecContext(ctx, `CREATE TABLE logs (
		id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, ts_nanos INTEGER NOT NULL,
		level TEXT NOT NULL, target TEXT NOT NULL, feedback_log_body TEXT, thread_id TEXT
	); INSERT INTO logs VALUES (1, 1704103200, 0, 'INFO', 'synthetic', NULL, NULL)`)
	require.NoError(t, err)
	archive := openTestDB(t)
	engine := NewEngine(ctx, archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "local", IncludeCwdPrefixes: []string{cwd},
	})
	t.Cleanup(engine.Close)
	watch := func(paths ...string) {
		t.Helper()
		require.NoError(t, ApplyWatchBatch(ctx, engine, WatchBatch{Paths: paths}, nil))
	}
	checkCursor := func(want int64) {
		t.Helper()
		var row int64
		require.NoError(t, archive.Reader().QueryRow(ctx, `SELECT row_id FROM codex_retry_cursors`).Scan(&row))
		require.Equal(t, want, row)
	}
	watch(wal) // A sidecar-only event must still discover an unobserved store.
	checkCursor(1)
	_, err = source.ExecContext(ctx, `INSERT INTO logs VALUES (2, 1704103201, 0, 'WARN',
		'codex_core::responses_retry', 'retries=1 max_retries=5 wait=183ms sampling_error=' || ?, ?)`, reason, thread)
	require.NoError(t, err)
	watch(store)
	checkCursor(1) // The warning is waiting for its rollout, not yet applied.

	// A rollback-journal EXCLUSIVE lock preserves the source fingerprint but
	// makes a real source SQLite read fail. The main-file notification below
	// is the positive control: it must hit the lock with the same files.
	conn, err := source.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, "BEGIN EXCLUSIVE")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(wal, make([]byte, size), 0o600))
	watch(wal, shm)
	assert.Empty(t, engine.pendingCodexRetryStores, "frameless sidecar creation must not open source SQLite")
	require.NoError(t, os.Remove(wal))
	watch(wal, shm)
	assert.Empty(t, engine.pendingCodexRetryStores, "frameless sidecar deletion must not open source SQLite")
	watch(wal, store)
	require.Contains(t, engine.pendingCodexRetryStores, cleanRootPath(store), "a main-file event must attempt the SQLite read")
	_, err = conn.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, err)

	// Only the rollout changes. The same source signature must remain
	// eligible for admission, even after a successful but unresolved read.
	groups := []ProviderRootsGroup{{Agent: parser.AgentCodex, Roots: []string{root}}}
	require.NoError(t, engine.PollProviderRootsGrouped(ctx, groups, false))
	require.Empty(t, engine.pendingCodexRetryStores)
	checkCursor(1)
	rollout := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+thread+".jsonl")
	require.NoError(t, os.WriteFile(rollout, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(thread, cwd, "codex_cli_rs", "2024-01-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "synthetic", "2024-01-01T10:00:01Z"),
	)), 0o600))
	watch(rollout)
	checkCursor(2)
	events, err := archive.ListCodexRetryEvents(ctx, db.CodexRetryFilter{SessionID: "codex:" + thread})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, reason, events[0].Reason)
}

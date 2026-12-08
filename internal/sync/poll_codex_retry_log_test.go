package sync

import (
	"database/sql"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestPollProviderRootsGroupedCodexRetryWALLifecycle(t *testing.T) {
	t.Parallel()
	requirePollChangeTimes(t)
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	const id = "019eb791-cf7d-75c1-8439-9ed74c122c05"
	rollout := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+id+".jsonl")
	require.NoError(t, os.WriteFile(rollout, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, "/workspace/project", "codex_cli_rs", "2024-01-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "synthetic", "2024-01-01T10:00:01Z"),
	)), 0o600))
	logPath := filepath.Join(home, parser.CodexRetryLogFilename)
	openWAL := func() *sql.DB {
		t.Helper()
		source, err := sql.Open("sqlite3", logPath)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, source.Close()) })
		var mode string
		require.NoError(t, source.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode))
		require.Equal(t, "wal", mode)
		return source
	}
	addLog := func(source *sql.DB, nanos int, reason string) {
		t.Helper()
		_, err := source.ExecContext(ctx, `INSERT INTO logs (ts, ts_nanos, level, target, feedback_log_body, thread_id)
			VALUES (1704103200, ?, 'WARN', 'codex_core::responses_retry', ?, ?)`, nanos,
			"stream disconnected - retrying sampling request (1/5 in 183ms)... retries=1 max_retries=5 sampling_error="+reason, id)
		require.NoError(t, err)
	}
	source := openWAL()
	_, err := source.ExecContext(ctx, `CREATE TABLE logs (
		id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, ts_nanos INTEGER NOT NULL,
		level TEXT NOT NULL, target TEXT NOT NULL, feedback_log_body TEXT, thread_id TEXT
	)`)
	require.NoError(t, err)
	addLog(source, 1, "while WAL is open")
	require.FileExists(t, logPath+"-wal")

	f := newPollScanFixture(t, map[parser.AgentType][]string{parser.AgentCodex: {root}})
	group := ProviderRootsGroup{Agent: parser.AgentCodex, Roots: []string{root}}
	checkEvents := func(want ...string) {
		t.Helper()
		events, err := f.database.ListCodexRetryEvents(ctx, db.CodexRetryFilter{SessionID: "codex:" + id})
		require.NoError(t, err)
		reasons := make([]string, 0, len(events))
		for _, event := range events {
			reasons = append(reasons, event.Reason)
		}
		assert.ElementsMatch(t, want, reasons)
	}
	f.poll(t, group)
	require.EqualValues(t, 1, f.reconciled.Load(), "first poll establishes the snapshot")
	checkEvents("while WAL is open")
	f.poll(t, group)
	require.EqualValues(t, 1, f.reconciled.Load(), "nothing changes while the WAL remains open")

	// The last writer checkpoints an unseen warning and removes its own WAL.
	addLog(source, 2, "checkpointed at close")
	require.NoError(t, source.Close())
	require.NoFileExists(t, logPath+"-wal")
	require.FileExists(t, logPath)
	f.poll(t, group)
	assert.EqualValues(t, 1, f.reconciled.Load(), "SQLite WAL cleanup must not reconcile rollouts")
	checkEvents("while WAL is open", "checkpointed at close")

	source = openWAL()
	addLog(source, 3, "in the recreated WAL")
	require.FileExists(t, logPath+"-wal")
	f.poll(t, group)
	assert.EqualValues(t, 1, f.reconciled.Load(), "WAL recreation is also diagnostics-only")
	checkEvents("while WAL is open", "checkpointed at close", "in the recreated WAL")
	require.NoError(t, source.Close())
	require.NoError(t, os.Remove(logPath))
	f.poll(t, group)
	beforeRemoval := f.reconciled.Load()
	assert.EqualValues(t, 1, beforeRemoval, "removing the diagnostics store keeps the rollout present")
	checkEvents("while WAL is open", "checkpointed at close", "in the recreated WAL")
	require.Nil(t, f.session(t, "codex:"+id).SourceMissingAt)

	require.NoError(t, os.Remove(rollout))
	f.poll(t, group)
	assert.Equal(t, beforeRemoval+1, f.reconciled.Load(), "a real rollout disappearance still reconciles")
	assert.NotNil(t, f.session(t, "codex:"+id).SourceMissingAt)
}

func TestScanPollRootsCoalescesCodexRetryLogChanges(t *testing.T) {
	t.Parallel()
	requirePollChangeTimes(t)
	for _, rollouts := range []int{0, 512} {
		t.Run(fmt.Sprintf("%d rollouts", rollouts), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			home := t.TempDir()
			root := filepath.Join(home, "sessions")
			require.NoError(t, os.MkdirAll(root, 0o700))
			for i := range rollouts {
				require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("rollout-%03d.jsonl", i)), nil, 0o600))
			}
			store := filepath.Join(home, parser.CodexRetryLogFilename)
			wal := store + "-wal"
			for _, path := range []string{store, wal} {
				require.NoError(t, os.WriteFile(path, []byte("before"), 0o600))
			}
			f := newPollScanFixture(t, map[parser.AgentType][]string{parser.AgentCodex: {root}})
			plan, ok := f.engine.pollScanPlan(ctx, parser.AgentCodex, root)
			require.True(t, ok)
			seed := maphash.MakeSeed()
			retryLogs := f.engine.pollRetryLogPaths(seed, parser.AgentCodex, root)
			maxRows := rollouts + 2
			before, err := scanPollRoots(ctx, seed, plan, nil, maxRows, 1, retryLogs)
			require.NoError(t, err)
			require.Len(t, before.rows, maxRows)
			require.NoError(t, os.Remove(wal))

			// Even with no main-file change, the disappearance requests a read.
			closed, err := scanPollRoots(ctx, seed, plan, before.rows, maxRows, 1, retryLogs)
			require.NoError(t, err)
			assert.False(t, closed.vanished)
			assert.Equal(t, []string{store}, closed.changed)

			// A checkpoint changes both inputs but still fits a one-change budget.
			require.NoError(t, os.WriteFile(store, []byte("after checkpoint"), 0o600))
			checkpointed, err := scanPollRoots(ctx, seed, plan, before.rows, maxRows, 1, retryLogs)
			require.NoError(t, err)
			assert.False(t, checkpointed.vanished)
			assert.Equal(t, []string{store}, checkpointed.changed)
		})
	}
}

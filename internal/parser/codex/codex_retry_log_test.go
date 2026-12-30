package codex

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestReadCodexRetryLogWAL(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "codex#logs.sqlite")
	store, err := sql.Open("sqlite3", "file:"+parser.SqliteURIPath(path)+"?_journal_mode=WAL")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `CREATE TABLE logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, ts_nanos INTEGER NOT NULL,
		level TEXT NOT NULL, target TEXT NOT NULL, feedback_log_body TEXT, thread_id TEXT
	)`)
	require.NoError(t, err)
	const thread = "00000000-0000-4000-8000-000000000001"
	const turn = "00000000-0000-4000-8000-000000000002"
	const otherTurn = "00000000-0000-4000-8000-000000000003"
	const capacity = `session_loop{thread_id=` + thread + `}:turn{turn.id="` + turn + `"}: stream disconnected - retrying sampling request (1/5 in 331.995495834s)... retries=1 max_retries=5 sampling_error=Selected model is at capacity.`
	const transport = `turn{turn_id=` + turn + `}: stream disconnected - retrying sampling request (2/5 in 183ms)... retries=2 max_retries=5 sampling_error=Transport error` + "\n" + `turn_id=` + otherTurn
	for _, tc := range []struct{ level, target, body string }{
		{"WARN", "codex_core::responses_retry", capacity},
		{"WARN", "codex_core::responses_retry", transport},
		{"INFO", "codex_core::responses_retry", capacity},
		{"WARN", "codex_core::different", capacity},
		{"WARN", "codex_core::responses_retry", `stream disconnected - retrying sampling request (2/5 in ?)... retries=2 max_retries=5 sampling_error=malformed`},
		// Shape reported in #3656: the turn field follows the message.
		{"WARN", "codex_core::responses_retry", `stream disconnected - retrying sampling request (3/5 in 1.5µs)... turn_id=` + otherTurn + ` retries=3 max_retries=5 sampling_error=Selected model is at capacity. Please try a different model.`},
	} {
		_, err := store.ExecContext(t.Context(), `INSERT INTO logs(ts, ts_nanos, level, target, feedback_log_body, thread_id) VALUES (1700000000, 123, ?, ?, ?, ?)`, tc.level, tc.target, tc.body, thread)
		require.NoError(t, err)
	}
	require.FileExists(t, path+"-wal")
	var cursor parser.CodexRetryLogCursor
	var got []parser.CodexRetryLogEvent
	collect := func(_ context.Context, events []parser.CodexRetryLogEvent, next parser.CodexRetryLogCursor) error {
		cursor = next
		got = append(got, events...)
		return nil
	}
	require.NoError(t, ReadCodexRetryLog(t.Context(), path, cursor, collect))
	require.Len(t, got, 3)
	assert.Equal(t, thread, got[0].ThreadID)
	assert.Equal(t, turn, got[0].TurnID)
	assert.Equal(t, turn, got[1].TurnID, "turn ID embedded inside reason cannot change ownership")
	assert.Equal(t, time.Unix(1700000000, 123).UTC(), got[0].OccurredAt)
	assert.Equal(t, 1, got[0].Retries)
	assert.Equal(t, 5, got[0].MaxRetries)
	assert.Equal(t, 331995495834*time.Nanosecond, got[0].Wait)
	assert.Equal(t, "Selected model is at capacity.", got[0].Reason)
	assert.Equal(t, 183*time.Millisecond, got[1].Wait)
	assert.Equal(t, "Transport error\nturn_id="+otherTurn, got[1].Reason)
	assert.NotEqual(t, got[0].Key, got[1].Key)
	assert.Equal(t, otherTurn, got[2].TurnID)
	assert.Equal(t, 3, got[2].Retries)
	assert.Equal(t, 1500*time.Nanosecond, got[2].Wait)
	assert.Equal(t, "Selected model is at capacity. Please try a different model.", got[2].Reason)
	assert.EqualValues(t, 6, cursor.ID, "irrelevant/malformed rows are not reread")
	require.NoError(t, ReadCodexRetryLog(t.Context(), path, cursor, collect))
	assert.Len(t, got, 3)
}

func TestReadCodexRetryLogResumesAtCommittedPage(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), CodexRetryLogFilename)
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `CREATE TABLE logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, ts_nanos INTEGER NOT NULL,
		level TEXT NOT NULL, target TEXT NOT NULL, feedback_log_body TEXT, thread_id TEXT
	);
	WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n < 300)
	INSERT INTO logs(ts, ts_nanos, level, target, feedback_log_body, thread_id)
	SELECT 1700000000, n, 'WARN', 'codex_core::responses_retry',
		'stream disconnected - retrying sampling request (1/5 in 183ms)... retries=1 max_retries=5 sampling_error=Transport error.',
		'00000000-0000-4000-8000-000000000001' FROM seq;`)
	require.NoError(t, err)
	var committed parser.CodexRetryLogCursor
	stop := errors.New("archive write interrupted")
	err = ReadCodexRetryLog(t.Context(), path, committed, func(_ context.Context, events []parser.CodexRetryLogEvent, next parser.CodexRetryLogCursor) error {
		if committed.ID != 0 {
			return stop
		}
		require.Len(t, events, 256)
		assert.EqualValues(t, 256, next.ID)
		committed = next
		return nil
	})
	require.ErrorIs(t, err, stop)
	require.NoError(t, ReadCodexRetryLog(t.Context(), path, committed, func(_ context.Context, events []parser.CodexRetryLogEvent, next parser.CodexRetryLogCursor) error {
		require.Len(t, events, 44)
		assert.Equal(t, 257, events[0].OccurredAt.Nanosecond())
		committed = next
		return nil
	}))
	assert.EqualValues(t, 300, committed.ID)
}

func TestReadCodexRetryLogMissingAndEmpty(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), CodexRetryLogFilename)
	called := false
	consume := func(context.Context, []parser.CodexRetryLogEvent, parser.CodexRetryLogCursor) error {
		called = true
		return nil
	}
	require.NoError(t, ReadCodexRetryLog(t.Context(), path, parser.CodexRetryLogCursor{}, consume))
	assert.NoFileExists(t, path)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, ReadCodexRetryLog(t.Context(), path, parser.CodexRetryLogCursor{}, consume))
	assert.False(t, called)
}

func TestReadCodexRetryLogLocked(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), CodexRetryLogFilename)
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	conn, err := store.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE logs (id INTEGER PRIMARY KEY, ts INTEGER, ts_nanos INTEGER)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `BEGIN EXCLUSIVE`)
	require.NoError(t, err)
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(t.Context()), `ROLLBACK`) }()
	called := false
	err = ReadCodexRetryLog(t.Context(), path, parser.CodexRetryLogCursor{}, func(context.Context, []parser.CodexRetryLogEvent, parser.CodexRetryLogCursor) error {
		called = true
		return nil
	})
	require.ErrorContains(t, err, "locked")
	assert.False(t, called, "a locked source cannot move the archive cursor")
}

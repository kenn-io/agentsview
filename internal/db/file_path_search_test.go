package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecentFileActivityMessageUpdatePlan(t *testing.T) {
	t.Parallel()
	w := testDB(t).Writer()
	ctx := t.Context()
	// Stale statistics can make a session look cheaper than a message.
	_, err := w.Exec(ctx, `ANALYZE;
		DELETE FROM sqlite_stat1 WHERE tbl = 'tool_calls';
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
			('tool_calls', 'idx_tool_calls_session', '400000 2'),
			('tool_calls', 'idx_tool_calls_message', '400000 10');
		ANALYZE sqlite_schema;`)
	require.NoError(t, err)
	var root int
	require.NoError(t, w.QueryRow(ctx, "SELECT rootpage FROM sqlite_schema WHERE name = 'idx_tool_calls_message'").Scan(&root))
	// EXPLAIN QUERY PLAN omits triggers. Inspect the indexes opened by the update.
	rows, err := w.Query(ctx, "EXPLAIN UPDATE messages SET timestamp = ? WHERE id = ?", "2026-06-24T12:00:00Z", 1)
	require.NoError(t, err)
	defer rows.Close()
	var indexes []int
	for rows.Next() {
		var op string
		var page int
		var unused any
		require.NoError(t, rows.Scan(&unused, &op, &unused, &page, &unused, &unused, &unused, &unused))
		if op == "OpenRead" {
			indexes = append(indexes, page)
		}
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, indexes, root, "message update should use idx_tool_calls_message")
}

// seedEdit inserts a session (project, deleted_at NULL), a message (ordinal,
// timestamp), and one Edit tool_call (filePath, callIndex) using the real
// insert paths.
func seedEdit(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	// UpsertSession is idempotent; call for every seedEdit so the same
	// sessionID can accumulate multiple messages across calls.
	s := Session{
		ID:           sessionID,
		Project:      project,
		Machine:      defaultMachine,
		Agent:        defaultAgent,
		MessageCount: 1,
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "seedEdit upsertSession %s", sessionID)

	msg := Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       "[Edit: " + filePath + "]",
		ContentLength: 10,
		Timestamp:     ts,
		HasToolUse:    true,
		ToolCalls: []ToolCall{
			{
				SessionID: sessionID,
				ToolName:  "Edit",
				Category:  "Edit",
				FilePath:  filePath,
				CallIndex: callIndex,
			},
		},
	}
	require.NoError(t, d.InsertMessages(t.Context(), []Message{msg}), "seedEdit insertMessages %s/%d", sessionID, ordinal)
}

// seedEditTrashed is like seedEdit but marks the session as deleted.
func seedEditTrashed(
	t *testing.T, d *DB,
	project, sessionID string,
	ordinal, callIndex int,
	filePath, ts string,
) {
	t.Helper()
	seedEdit(t, d, project, sessionID, ordinal, callIndex, filePath, ts)
	_, err := d.Writer().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = ? WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339), sessionID,
	)
	require.NoError(t, err, "seedEditTrashed mark deleted %s", sessionID)
}

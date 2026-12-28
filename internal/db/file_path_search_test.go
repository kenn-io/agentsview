package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestRecentFileActivityMessageUpdatePlan(t *testing.T) {
	t.Parallel()
	w := coretest.Open(t).Writer()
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

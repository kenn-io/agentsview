//go:build chtest

package clickhouse

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestIntervalPushPrecision(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "interval", Agent: "claude", Machine: fixtureMachine, MessageCount: 1}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{SessionID: "interval", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Bash", ToolUseID: "x", StartedAt: "2026-01-01T00:00:00.123456789Z", PairingUnresolved: true}, {ToolName: "Bash", ToolUseID: "y", StartedAt: "2026-01-01T00:00:01Z"}}}}))
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	rows, err := store.conn.QueryContext(ctx, `SELECT started_at,pairing_unresolved FROM tool_calls WHERE session_id='interval' ORDER BY call_index`)
	require.NoError(t, err)
	defer rows.Close()
	for i, want := range []string{"2026-01-01T00:00:00.123456789Z", "2026-01-01T00:00:01Z"} {
		require.True(t, rows.Next())
		var start time.Time
		var unresolved bool
		require.NoError(t, rows.Scan(&start, &unresolved))
		require.Equal(t, want, start.UTC().Format(time.RFC3339Nano))
		require.Equal(t, i == 0, unresolved)
	}
	require.NoError(t, rows.Err())
}

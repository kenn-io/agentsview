//go:build pgtest

package postgres

import (
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"path/filepath"
	"testing"
)

func TestIntervalPushRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const schema = pgPushTestSchema
	pg, err := Open(ctx, testPGSchemaURL(t, schema), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	local, err := db.Open(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: "interval", Agent: "claude", Machine: "machine", MessageCount: 1}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{SessionID: "interval", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Bash", ToolUseID: "x", StartedAt: "2026-01-01T00:00:00.123456Z", PairingUnresolved: true}}}}))
	syncer := &Sync{pg: pg, local: local, machine: "machine", schema: schema, schemaDone: true}
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	var start string
	var unresolved bool
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT started_at,pairing_unresolved FROM tool_calls WHERE session_id='interval'`).Scan(&start, &unresolved))
	require.Equal(t, "2026-01-01T00:00:00.123456Z", start)
	require.True(t, unresolved)
}

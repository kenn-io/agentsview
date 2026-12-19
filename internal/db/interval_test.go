package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIntervalPersistenceAndFingerprint(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "interval", Agent: "claude"}))
	msgs := []Message{{SessionID: "interval", Ordinal: 0, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "x", ToolName: "Bash", Category: "Bash", StartedAt: "2026-01-01T00:00:00.123Z"}}}}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	loaded, err := d.GetAllMessages(ctx, "interval")
	require.NoError(t, err)
	require.Equal(t, msgs[0].ToolCalls[0].StartedAt, loaded[0].ToolCalls[0].StartedAt)
	first, err := d.ToolCallFingerprint(ctx, "interval")
	require.NoError(t, err)
	batch, err := d.ToolCallFingerprints(ctx, []string{"interval"})
	require.NoError(t, err)
	require.Equal(t, first, batch["interval"])
	for _, sql := range []string{`UPDATE tool_calls SET started_at='2026-01-01T00:00:00.456Z'`} {
		_, err = d.getWriter().Exec(ctx, sql)
		require.NoError(t, err)
		next, err := d.ToolCallFingerprint(ctx, "interval")
		require.NoError(t, err)
		require.NotEqual(t, first, next)
		first = next
	}
}

func TestIntervalStagedDigest(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "interval-stage", "project")
	insertMessages(t, d, Message{SessionID: "interval-stage", Ordinal: 0, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Bash", ToolUseID: "x"}}})
	tx, err := d.getWriter().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	before, err := stagedSessionContentDigestTx(ctx, tx, "interval-stage")
	require.NoError(t, err)
	for _, sql := range []string{`UPDATE tool_calls SET started_at='2026-01-01T00:00:00.123Z'`} {
		_, err = tx.ExecContext(ctx, sql)
		require.NoError(t, err)
		after, err := stagedSessionContentDigestTx(ctx, tx, "interval-stage")
		require.NoError(t, err)
		require.NotEqual(t, before, after)
		before = after
	}
}

func TestIntervalOrphanLegacyColumns(t *testing.T) {
	source, dest := testDB(t), testDB(t)
	ctx := t.Context()
	insertSession(t, source, "legacy-interval", "project")
	insertMessages(t, source, Message{SessionID: "legacy-interval", Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Bash", ToolUseID: "x"}}})
	for _, column := range []string{"started_at"} {
		_, err := source.getWriter().ExecContext(ctx, "ALTER TABLE tool_calls DROP COLUMN "+column)
		require.NoError(t, err)
	}
	_, err := dest.CopyOrphanedDataFrom(ctx, source.Path())
	require.NoError(t, err)
	msgs, err := dest.GetAllMessages(ctx, "legacy-interval")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Empty(t, msgs[0].ToolCalls[0].StartedAt)
}

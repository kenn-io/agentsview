package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func conversationProjectionState(t *testing.T, d *DB) (rows int, active bool) {
	t.Helper()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_messages`).Scan(&rows); err != nil {
			return err
		}
		return tx.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key='conversation_export_initialized')`).Scan(&active)
	}))
	return rows, active
}

func TestConversationExportReopenKeepsColdArchiveCold(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	path := d.Path()
	require.NoError(t, d.Close())
	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	rows, active := conversationProjectionState(t, d)
	assert.Zero(t, rows, "opening an archive does not build the projection")
	assert.False(t, active)
}

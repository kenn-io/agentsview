package main

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestConversationPruneJobScansChurn(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First"}}))
	_, err := d.ExportConversationChanges(ctx, db.ConversationExportOptions{})
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", []db.Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Second"}}))
	require.NoError(t, conversationPruneJob(d, nil).Run(ctx))
	var count int
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM archive_metadata WHERE key = 'conversation_churn_scan'`).Scan(&count)
	}))
	require.Equal(t, 1, count)
}

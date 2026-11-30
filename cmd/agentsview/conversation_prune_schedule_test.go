package main

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

type closedChurnWriter struct{ expiredClosed bool }

func (f closedChurnWriter) PruneExpiredConversationTombstones(context.Context, time.Time, time.Duration) (int64, error) {
	if f.expiredClosed {
		return 7, db.ErrWriterClosed
	}
	return 7, nil
}

func (closedChurnWriter) PruneChurnedConversationTombstones(context.Context) (int64, error) {
	return 0, db.ErrWriterClosed
}

func TestConversationPruneJobLogsExpiredWhenChurnWriterCloses(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	for _, expiredClosed := range []bool{false, true} {
		output.Reset()
		require.NoError(t, conversationPruneJob(closedChurnWriter{expiredClosed}, nil).Run(t.Context()))
		require.Contains(t, output.String(), "pruned 7 expired and 0 churned tombstones")
	}
}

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

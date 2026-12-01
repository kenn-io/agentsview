package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestConversationPruneJobClosedWriter(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	_, err := d.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.NoError(t, err)
	require.NoError(t, d.CloseWriter())
	t.Cleanup(func() { require.NoError(t, d.ReopenWriter()) })

	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	require.NoError(t, conversationPruneJob(d, nil).Run(t.Context()))
	require.Empty(t, output.String())
}

func TestConversationPruneJobLogsExpiredBeforeChurnError(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	messages := []db.Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First"}}
	require.NoError(t, d.InsertMessages(ctx, messages))
	_, err := d.ExportConversationChanges(ctx, db.ConversationExportOptions{})
	require.NoError(t, err)
	messages[0].Content = "Second"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", messages))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		var head int64
		if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision'`).Scan(&head); err != nil {
			return err
		}
		mark := fmt.Sprintf("%d %d", head, time.Now().Add(-2*db.ConversationTombstoneRetention).Unix())
		_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('conversation_prune_mark',?),('conversation_churn_scan','invalid')`, mark)
		return err
	}))

	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	err = conversationPruneJob(d, nil).Run(ctx)
	require.ErrorContains(t, err, "invalid conversation churn scan")
	require.Contains(t, output.String(), "pruned 1 expired and 0 churned tombstones")
}

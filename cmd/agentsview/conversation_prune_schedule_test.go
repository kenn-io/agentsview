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
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestConversationPruneJobClosedWriter(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	_, err := d.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	require.NoError(t, d.CloseWriter())
	t.Cleanup(func() { require.NoError(t, d.ReopenWriter()) })

	require.NoError(t, conversationPruneJob(d, nil).Run(t.Context()))
}

func TestConversationPruneJobLogsExpiredBeforeChurnError(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	messages := []db.Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First"}}
	require.NoError(t, d.InsertMessages(ctx, messages))
	_, err := d.ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	messages[0].Content = "Second"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", messages))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		var head int64
		if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision'`).Scan(&head); err != nil {
			return err
		}
		mark := fmt.Sprintf("%d %d", head, time.Now().Add(-2*conversationdb.ConversationTombstoneRetention).Unix())
		_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('conversation_prune_mark',?),('conversation_churn_scan','{"version":2,"head":1}')`, mark)
		return err
	}))

	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	err = conversationPruneJob(d, nil).Run(ctx)
	require.ErrorContains(t, err, "unsupported conversation churn scan version")
	require.Contains(t, output.String(), "pruned 1 expired and 0 churned tombstones")
}

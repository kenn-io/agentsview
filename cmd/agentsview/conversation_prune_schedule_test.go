package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

type closedChurnWriter struct{ expiredErr, churnErr error }

func (f closedChurnWriter) PruneExpiredConversationTombstones(context.Context, time.Time, time.Duration) (int64, error) {
	return 7, f.expiredErr
}

func (f closedChurnWriter) PruneChurnedConversationTombstones(context.Context) (int64, error) {
	return 3, f.churnErr
}

func TestConversationPruneJobLogsExpiredWhenChurnWriterCloses(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	otherErr := errors.New("prune failed")
	for _, tc := range []struct {
		name    string
		writer  closedChurnWriter
		wantErr error
		log     string
	}{
		{"expired closed", closedChurnWriter{expiredErr: db.ErrWriterClosed}, nil, "pruned 7 expired and 0 churned"},
		{"churn closed", closedChurnWriter{churnErr: db.ErrWriterClosed}, nil, "pruned 7 expired and 3 churned"},
		{"expired error", closedChurnWriter{expiredErr: otherErr}, otherErr, "pruned 7 expired and 0 churned"},
		{"churn error", closedChurnWriter{churnErr: otherErr}, otherErr, "pruned 7 expired and 3 churned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output.Reset()
			err := conversationPruneJob(tc.writer, nil).Run(t.Context())
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			require.Contains(t, output.String(), tc.log)
		})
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

package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

type closedChurnWriter struct{ expiredErr, churnErr error }

func (f closedChurnWriter) PruneExpiredConversationTombstones(context.Context, time.Time, time.Duration) (int64, error) {
	return 7, f.expiredErr
}

func (f closedChurnWriter) PruneChurnedConversationTombstones(context.Context) (int64, error) {
	return 3, f.churnErr
}

func TestConversationPruneJobLogsCountsOnErrors(t *testing.T) {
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

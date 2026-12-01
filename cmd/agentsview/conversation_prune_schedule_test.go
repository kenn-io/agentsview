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

type closedChurnWriter struct {
	expired, churned         int64
	expiredErr, churnErr     error
	expiredCalls, churnCalls int
}

func (f *closedChurnWriter) PruneExpiredConversationTombstones(context.Context, time.Time, time.Duration) (int64, error) {
	f.expiredCalls++
	return f.expired, f.expiredErr
}

func (f *closedChurnWriter) PruneChurnedConversationTombstones(context.Context) (int64, error) {
	f.churnCalls++
	return f.churned, f.churnErr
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
		{"expired closed", closedChurnWriter{expired: 7, expiredErr: db.ErrWriterClosed}, nil, "pruned 7 expired and 0 churned"},
		{"churn closed", closedChurnWriter{expired: 7, churned: 3, churnErr: db.ErrWriterClosed}, nil, "pruned 7 expired and 3 churned"},
		{"expired error", closedChurnWriter{expired: 7, expiredErr: otherErr}, otherErr, "pruned 7 expired and 0 churned"},
		{"churn error", closedChurnWriter{expired: 7, churned: 3, churnErr: otherErr}, otherErr, "pruned 7 expired and 3 churned"},
		{"expired closed without changes", closedChurnWriter{expiredErr: db.ErrWriterClosed}, nil, ""},
		{"churn closed without changes", closedChurnWriter{churnErr: db.ErrWriterClosed}, nil, ""},
		{"error without changes", closedChurnWriter{churnErr: otherErr}, otherErr, "pruned 0 expired and 0 churned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output.Reset()
			writer := tc.writer
			err := conversationPruneJob(&writer, nil).Run(t.Context())
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if tc.log == "" {
				require.Empty(t, output.String())
			} else {
				require.Contains(t, output.String(), tc.log)
			}
			require.Equal(t, 1, writer.expiredCalls)
			if writer.expiredErr == nil {
				require.Equal(t, 1, writer.churnCalls)
			} else {
				require.Zero(t, writer.churnCalls)
			}
		})
	}
}

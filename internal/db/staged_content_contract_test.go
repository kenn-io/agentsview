package db_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestStagedPublishWithinSQLiteVariableLimit(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "project-a")
	conn, err := d.Writer().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, 999)
		return nil
	}))
	require.NoError(t, conn.Close())

	staged := coretest.NewScratchStagedResults(t)
	calls := make([]db.ToolCall, 501)
	for i := range calls {
		calls[i] = db.ToolCall{
			ToolUseID: fmt.Sprintf("call-%d", i), ToolName: "exec_command", Category: "Bash",
		}
	}
	msgs := []db.Message{{SessionID: "s1", Ordinal: 0, Role: "assistant", ToolCalls: calls}}
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "s1", msgs, staged, nil, nil))
	stored, err := d.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Len(t, stored[0].ToolCalls, len(calls))
	for i, call := range stored[0].ToolCalls {
		require.Equal(t, calls[i].ToolUseID, call.ToolUseID)
	}
}

type cancellingStagedResults struct {
	*coretest.ScratchStagedResults
	cancel      context.CancelFunc
	phase       string
	receivedErr error
}

func (s *cancellingStagedResults) ResolveSummary(
	ctx context.Context, q db.SessionExportQuerier, key string,
) (string, int, error) {
	if s.phase == "summary" {
		s.cancel()
		s.receivedErr = ctx.Err()
		return "", 0, ctx.Err()
	}
	return s.ScratchStagedResults.ResolveSummary(ctx, q, key)
}

func (s *cancellingStagedResults) InsertEventsTx(
	ctx context.Context, tx db.StagedWriteTx, id string,
	positions map[string]db.StagedToolCallPosition,
) error {
	if s.phase == "events" {
		s.cancel()
		s.receivedErr = ctx.Err()
		if s.receivedErr != nil {
			return s.receivedErr
		}
	}
	return s.ScratchStagedResults.InsertEventsTx(ctx, tx, id, positions)
}

func TestStagedPublishCancellationPreservesTranscript(t *testing.T) {
	for _, phase := range []string{"summary", "events"} {
		t.Run(phase, func(t *testing.T) {
			d := coretest.Open(t)
			coretest.InsertSession(t, d, "s1", "project")
			coretest.InsertMessages(t, d, db.Message{
				SessionID: "s1", Ordinal: 0, Role: "user", Content: "original",
			})
			scratch := coretest.NewScratchStagedResults(t)
			scratch.AddEvent(t, "call", "replacement output")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			staged := &cancellingStagedResults{
				ScratchStagedResults: scratch, cancel: cancel, phase: phase,
			}
			msgs := []db.Message{{
				SessionID: "s1", Ordinal: 0, Role: "assistant", Content: "replacement",
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call", ToolName: "exec_command", Category: "Bash",
				}},
			}, {
				SessionID: "s1", Ordinal: 1, Role: "user", Content: "continue",
			}}
			err := d.ReplaceSessionContentStaged(ctx, "s1", msgs, staged, nil, func(map[string]db.StagedToolVerdict) (db.SessionSignalUpdate, []db.SecretFinding, error) {
				return db.SessionSignalUpdate{}, nil, nil
			})
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, staged.receivedErr, context.Canceled, "cancellation must reach the staging operation")
			stored, err := d.GetAllMessages(t.Context(), "s1")
			require.NoError(t, err)
			require.Len(t, stored, 1)
			require.Equal(t, "original", stored[0].Content)
		})
	}
}

func TestDetachStagedConnAfterCancellationKeepsWriter(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	scratch := coretest.NewScratchStagedResults(t)
	conn, err := d.Writer().Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
		CREATE TEMP TABLE writer_probe(value TEXT);
		INSERT INTO writer_probe VALUES ('same connection')`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "ATTACH DATABASE ? AS "+db.StagedAttachNameForTest, scratch.Path())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	db.DetachStagedConnForTest(ctx, conn)
	var value string
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT value FROM writer_probe").Scan(&value))
	require.Equal(t, "same connection", value)
	// A new attachment succeeds only if cancellation did not leave the old one attached.
	_, err = conn.ExecContext(t.Context(), "ATTACH DATABASE ? AS "+db.StagedAttachNameForTest, scratch.Path())
	require.NoError(t, err)
	db.DetachStagedConnForTest(t.Context(), conn)
}

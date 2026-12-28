package db_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestToolObservationsFullReplaceWritesWithCalls(t *testing.T) {
	for _, route := range []string{"single", "batch", "batch-transcripts", "observations-transcripts"} {
		t.Run(route, func(t *testing.T) {
			d := coretest.Open(t)
			coretest.InsertSession(t, d, "s1", "project-a")
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER reject_observation_update BEFORE UPDATE OF observed_outcome ON tool_calls BEGIN SELECT RAISE(ABORT, 'observations must accompany inserts'); END`)
				return err
			}))
			messages := []db.Message{{SessionID: "s1", Ordinal: 3, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", ObservedOutcome: new("content")}}}}
			update := db.SessionSignalUpdate{ToolObservations: []db.ToolObservation{{MessageOrdinal: 3, Outcome: "empty", Repeat: "none", SequenceEnding: new("abandoned")}}}
			switch route {
			case "observations-transcripts":
				_, err := d.Writer().Exec(t.Context(), "DROP TRIGGER reject_observation_update")
				require.NoError(t, err)
				require.NoError(t, d.ReplaceSessionContent(t.Context(), "s1", messages, update, nil))
				d.SetArchiveContent(config.ArchiveContentTranscripts)
				require.NoError(t, d.UpdateSessionSignals(t.Context(), "s1", db.SessionSignalUpdate{}))
			case "single":
				require.NoError(t, d.ReplaceSessionContent(t.Context(), "s1", messages, update, nil))
			default:
				if route == "batch-transcripts" {
					d.SetArchiveContent(config.ArchiveContentTranscripts)
				}
				session, err := d.GetSessionFull(t.Context(), "s1")
				require.NoError(t, err)
				result, err := d.WriteSessionBatchContext(t.Context(), []db.SessionBatchWrite{{Session: *session, Messages: messages, Signals: update, ReplaceMessages: true}})
				require.NoError(t, err)
				require.Empty(t, result.Errors)
				require.Equal(t, 1, result.WrittenSessions)
			}
			stored, err := d.GetAllMessages(t.Context(), "s1")
			require.NoError(t, err)
			require.Len(t, stored, 1)
			if route == "batch-transcripts" || route == "observations-transcripts" {
				assert.Nil(t, stored[0].ToolCalls[0].ObservedOutcome)
			} else {
				assert.Equal(t, new("empty"), stored[0].ToolCalls[0].ObservedOutcome)
				assert.Equal(t, new("abandoned"), stored[0].ToolCalls[0].SequenceEnding)
			}
		})
	}
}

func TestToolObservationDeltaPointUpdatesAndRollback(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.SeedToolRateFixture(t, d)
	before, err := d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	delta := db.SignalDelta{Update: db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}, ToolObservations: []db.ToolObservationDelta{{MessageOrdinal: 2, SequenceEnding: new("open")}, {MessageOrdinal: 4, Outcome: new("content"), Repeat: new("none")}}}
	require.Error(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		require.NoError(t, db.ApplySignalDeltaTxForTest(t.Context(), tx, "recovered", delta))
		return errors.New("rollback fixture")
	}))
	after, err := d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return db.ApplySignalDeltaTxForTest(t.Context(), tx, "recovered", delta) }))
	after, err = d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, "empty", *after[0].ToolCalls[0].ObservedOutcome)
	assert.Equal(t, "open", *after[0].ToolCalls[0].SequenceEnding)
	assert.Equal(t, "content", *after[1].ToolCalls[0].ObservedOutcome)
	assert.Equal(t, before[2], after[2])
}

package db

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func seedToolRateFixture(t *testing.T, d *DB) {
	t.Helper()
	data, err := os.ReadFile("coretest/testdata/tool_effectiveness.json")
	require.NoError(t, err)
	var cases []SessionBatchWrite
	require.NoError(t, json.Unmarshal(data, &cases))
	var messages []Message
	for _, fixture := range cases {
		id := fixture.Session.ID
		insertSession(t, d, id, fixture.Session.Project, func(s *Session) {
			s.StartedAt = fixture.Session.StartedAt
			s.UserMessageCount = fixture.Session.UserMessageCount
		})
		for _, call := range fixture.Messages {
			m := asstMsgAt(id, call.Ordinal, "tool", call.Timestamp)
			m.Model = call.Model
			m.ToolCalls = []ToolCall{{SessionID: id, ToolName: call.ToolCalls[0].ToolName, Category: call.ToolCalls[0].Category}}
			messages = append(messages, m)
		}
	}
	insertMessages(t, d, messages...)
	facts := map[string][]ToolObservation{
		"recovered": {{MessageOrdinal: 2, Outcome: "empty", Repeat: "none", SequenceEnding: new("recovered")}, {MessageOrdinal: 4, Outcome: "empty", Repeat: "identical"}, {MessageOrdinal: 5, Outcome: "content", Repeat: "none"}},
		"abandoned": {{Outcome: "empty", Repeat: "none", SequenceEnding: new("abandoned")}},
		"open":      {{Outcome: "empty", Repeat: "none", SequenceEnding: new("open")}},
		"unknown":   {{Outcome: "empty", Repeat: "none", SequenceEnding: new("unknown")}, {MessageOrdinal: 1, Outcome: "unknown", Repeat: "near_identical"}},
	}
	for id, observations := range facts {
		updateSignals(t, d, id, SessionSignalUpdate{ToolObservations: observations, QualitySignals: QualitySignals{Version: CurrentQualitySignalVersion}})
	}
}

func TestToolObservationsFullReplaceWritesWithCalls(t *testing.T) {
	for _, route := range []string{"single", "batch", "batch-transcripts", "observations-transcripts"} {
		t.Run(route, func(t *testing.T) {
			d := testDB(t)
			insertSession(t, d, "s1", "project-a")
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER reject_observation_update BEFORE UPDATE OF observed_outcome ON tool_calls BEGIN SELECT RAISE(ABORT, 'observations must accompany inserts'); END`)
				return err
			}))
			messages := []Message{{SessionID: "s1", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Grep", Category: "Grep", ObservedOutcome: new("content")}}}}
			update := SessionSignalUpdate{ToolObservations: []ToolObservation{{MessageOrdinal: 3, Outcome: "empty", Repeat: "none", SequenceEnding: new("abandoned")}}}
			switch route {
			case "observations-transcripts":
				_, err := d.Writer().Exec(t.Context(), "DROP TRIGGER reject_observation_update")
				require.NoError(t, err)
				require.NoError(t, d.ReplaceSessionContent(t.Context(), "s1", messages, update, nil))
				d.SetArchiveContent(config.ArchiveContentTranscripts)
				require.NoError(t, d.UpdateSessionSignals(t.Context(), "s1", SessionSignalUpdate{}))
			case "single":
				require.NoError(t, d.ReplaceSessionContent(t.Context(), "s1", messages, update, nil))
			default:
				if route == "batch-transcripts" {
					d.SetArchiveContent(config.ArchiveContentTranscripts)
				}
				session, err := d.GetSessionFull(t.Context(), "s1")
				require.NoError(t, err)
				result, err := d.WriteSessionBatchContext(t.Context(), []SessionBatchWrite{{Session: *session, Messages: messages, Signals: update, ReplaceMessages: true}})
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
	d := testDB(t)
	seedToolRateFixture(t, d)
	before, err := d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	delta := SignalDelta{Update: SessionSignalUpdate{QualitySignals: QualitySignals{Version: CurrentQualitySignalVersion}}, ToolObservations: []ToolObservationDelta{{MessageOrdinal: 2, SequenceEnding: new("open")}, {MessageOrdinal: 4, Outcome: new("content"), Repeat: new("none")}}}
	require.Error(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		require.NoError(t, applySignalDeltaTx(t.Context(), tx, "recovered", delta))
		return errors.New("rollback fixture")
	}))
	after, err := d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return applySignalDeltaTx(t.Context(), tx, "recovered", delta) }))
	after, err = d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, "empty", *after[0].ToolCalls[0].ObservedOutcome)
	assert.Equal(t, "open", *after[0].ToolCalls[0].SequenceEnding)
	assert.Equal(t, "content", *after[1].ToolCalls[0].ObservedOutcome)
	assert.Equal(t, before[2], after[2])
}

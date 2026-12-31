package ingest_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
)

func TestToolObservationsUseCallCoordinatesAndCompletion(t *testing.T) {
	messages := []db.Message{
		{Ordinal: 2, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", InputJSON: `{"pattern":"alpha"}`, ResultContent: "No matches found"}}},
		{Ordinal: 4, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", InputJSON: `{"pattern":"beta"}`, ResultContent: "No matches found"}, {ToolName: "Read", Category: "Read", ResultContent: "content"}}},
		{Ordinal: 5, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ResultContent: "content"}}},
		{Ordinal: 6, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", ResultContent: "No matches found"}}},
	}
	for _, tc := range []struct {
		status *string
		ending string
	}{{nil, "open"}, {new("clean"), "abandoned"}, {new("awaiting_user"), "abandoned"}, {new("interrupted"), "open"}} {
		update := ingest.ComputeSignalsFromMessages(db.Session{TerminationStatus: tc.status}, messages)
		require.Len(t, update.ToolObservations, 5)
		assert.Equal(t, 2, update.ToolObservations[0].MessageOrdinal)
		assert.Equal(t, 4, update.ToolObservations[1].MessageOrdinal)
		assert.Equal(t, 4, update.ToolObservations[2].MessageOrdinal)
		assert.Equal(t, 1, update.ToolObservations[2].CallIndex)
		assert.Equal(t, 6, update.ToolObservations[4].MessageOrdinal)
		assert.Equal(t, new(tc.ending), update.ToolObservations[4].SequenceEnding)
	}
}

func TestMultiFilePatchAttempts(t *testing.T) {
	var messages []db.Message
	for i, id := range []string{"first", "second", "third"} {
		msg := db.Message{Ordinal: i, Role: "assistant"}
		for _, path := range []string{"a", "b", "c", "d", "e", "f"} {
			msg.ToolCalls = append(msg.ToolCalls, db.ToolCall{ToolName: "apply_patch", Category: "Edit", ToolUseID: id, InputJSON: "patch", FilePath: path})
		}
		messages = append(messages, msg)
	}
	one := ingest.ComputeSignalsFromMessages(db.Session{}, messages[:1])
	assert.Zero(t, one.ToolRetryCount)
	require.Len(t, one.ToolObservations, 1)
	all := ingest.ComputeSignalsFromMessages(db.Session{}, messages)
	assert.Equal(t, 2, all.ToolRetryCount)
	require.Len(t, all.ToolObservations, 3)
	for _, obs := range all.ToolObservations[1:] {
		assert.Equal(t, "identical", obs.Repeat)
	}
}

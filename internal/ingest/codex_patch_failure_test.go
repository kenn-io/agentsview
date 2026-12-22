package ingest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
)

func TestCodexPatchFailureStreakPreservesEditChurn(t *testing.T) {
	var messages []db.Message
	for i := range 3 {
		messages = append(messages,
			db.Message{Ordinal: 2 * i, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "exec", Category: "Bash", InputJSON: "script", ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: "failed"}}}}},
			db.Message{Ordinal: 2*i + 1, Role: "assistant", SourceSubtype: parser.SourceSubtypeCodexPatchEvent, ToolCalls: []db.ToolCall{{ToolName: "apply_patch", Category: "Edit", FilePath: "a.go", ResultContent: "updated a.go", ResultEvents: []db.ToolResultEvent{{Status: "completed", Content: "updated a.go"}}}}},
		)
	}
	termination := string(parser.TerminationClean)
	session := db.Session{Agent: "codex", MessageCount: len(messages), TerminationStatus: &termination}
	got := ComputeSignalsFromMessages(session, messages)
	assert.Equal(t, 3, got.ToolFailureSignalCount)
	assert.Equal(t, 3, got.ConsecutiveFailureMax)
	assert.Equal(t, 3, got.FinalFailureStreak)
	assert.Equal(t, "errored", got.Outcome)
	assert.Equal(t, 2, got.ToolRetryCount)
	assert.Equal(t, 1, got.EditChurnCount)
	assert.Len(t, got.ToolObservations, 3)
	if assert.NotEmpty(t, got.ToolObservations) && assert.NotNil(t, got.ToolObservations[0].SequenceEnding) {
		assert.Equal(t, "abandoned", *got.ToolObservations[0].SequenceEnding)
	}

	initial := messages[:4]
	state := signals.SeedIncrementalState(ExtractToolCallRows(initial), nil, "", "", nil, nil, 0, 0, 0)
	before := ComputeSignalsFromMessages(session, initial)
	_, delta, ok := state.FoldToolHealth(ExtractToolCallRows(messages[4:]), nil, signals.ToolHealthRow{FailureCount: before.ToolFailureSignalCount, RetryCount: before.ToolRetryCount, EditChurnCount: before.EditChurnCount})
	require.True(t, ok)
	assert.Equal(t, 3, delta.ConsecutiveFailureMax)
	assert.Equal(t, 3, delta.FinalFailureStreak)
	assert.Equal(t, 1, delta.EditChurnCount)
}

func TestCommandOutcomesWithReusedID(t *testing.T) {
	rows := []signals.ToolCallRow{
		{ToolUseID: "cmd", ToolName: "exec", EventStatus: "errored"},
		{ToolUseID: "cmd", ToolName: "exec", CallIndex: 1, EventStatus: "completed", ResultContent: "ok"},
	}
	got := ComputeToolObservations(db.Session{}, rows)
	require.Len(t, got, 2)
	assert.Equal(t, "errored", got[0].Outcome)
	assert.Equal(t, "content", got[1].Outcome)
}

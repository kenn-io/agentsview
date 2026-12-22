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

func TestPairMultiFilePatchResult(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		calls := []db.ToolCall{{ToolUseID: "p", Category: "Edit", FilePath: "a"}, {ToolUseID: "p", Category: "Edit", FilePath: "b"}}
		messages := []db.Message{{ToolCalls: calls}, {Role: "user", ToolResults: []db.ToolResult{{ToolUseID: "p", Source: "function_call_output", ContentRaw: `"done"`, ContentLength: 4}}}}
		_, err := PairAndFilterContext(t.Context(), messages, map[string]bool{"Edit": blocked})
		require.NoError(t, err)
		require.Len(t, calls[0].ResultEvents, 1)
		assert.Equal(t, 4, calls[0].ResultContentLength)
		assert.Equal(t, !blocked, calls[0].ResultContent == "done")
		assert.Empty(t, calls[1].ResultEvents)
		assert.Zero(t, calls[1].ResultContentLength)
	}
}

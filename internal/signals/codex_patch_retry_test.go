package signals

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCodexPatchRowsDoNotInterruptRetries(t *testing.T) {
	calls := []ToolCallRow{
		{ToolName: "exec", InputJSON: "patch script", MessageOrdinal: 0, EventStatus: "completed"},
		{ToolName: "apply_patch", InputJSON: "patch", MessageOrdinal: 1, SourceSubtype: parser.SourceSubtypeCodexPatchEvent},
		{ToolName: "exec", InputJSON: "patch script", MessageOrdinal: 2, EventStatus: "errored"},
		{ToolName: "apply_patch", InputJSON: "patch", MessageOrdinal: 3, SourceSubtype: parser.SourceSubtypeCodexPatchEvent},
		{ToolName: "exec", InputJSON: "patch script", MessageOrdinal: 4, EventStatus: "errored"},
		{ToolName: "apply_patch", InputJSON: "patch", MessageOrdinal: 5, SourceSubtype: parser.SourceSubtypeCodexPatchEvent},
	}
	assert.Equal(t, 2, ComputeToolHealth(calls).RetryCount)
	assert.Equal(t, []ToolRun{{ToolName: "exec", Count: 3, First: CallPos{MessageOrdinal: 0}, Last: CallPos{MessageOrdinal: 4}}}, RetryRuns(calls))

	for _, cut := range []int{2, 4} {
		t.Run(string(rune('0'+cut)), func(t *testing.T) {
			state := SeedIncrementalState(calls[:cut], nil, "", "", nil, nil, 0, 0, 0)
			_, got, ok := state.FoldToolHealth(calls[cut:], nil, ToolHealthRow{})
			require.True(t, ok)
			assert.Equal(t, 2, got.RetryCount)
		})
	}
}

func TestCodexCloudMultiFilePatchRetries(t *testing.T) {
	var calls []ToolCallRow
	for i, status := range []string{"error", "error", "completed"} {
		id := fmt.Sprintf("patch%d", i)
		calls = append(calls,
			ToolCallRow{ToolName: "apply_patch", ToolUseID: id + "#1", InputJSON: `{"path":"a.go"}`, MessageOrdinal: i, EventStatus: status},
			ToolCallRow{ToolName: "apply_patch", ToolUseID: id + "#2", InputJSON: `{"path":"b.go"}`, MessageOrdinal: i, CallIndex: 1, EventStatus: status})
	}

	assert.Equal(t, 2, ComputeToolHealth(calls).RetryCount)
}

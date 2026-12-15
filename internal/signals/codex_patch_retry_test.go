package signals

import (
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

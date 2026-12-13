package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCodexPatchRowsDoNotInterruptRetryFinding(t *testing.T) {
	var msgs []RawMessage
	var calls []RawToolCall
	for i := range 3 {
		status := "errored"
		if i == 0 {
			status = "completed"
		}
		msgs = append(msgs, RawMessage{Ordinal: 2 * i, Role: "assistant"}, RawMessage{Ordinal: 2*i + 1, Role: "assistant", SourceSubtype: parser.SourceSubtypeCodexPatchEvent})
		calls = append(calls,
			RawToolCall{MessageOrdinal: 2 * i, ToolName: "exec", InputJSON: "patch script", EventStatus: status},
			RawToolCall{MessageOrdinal: 2*i + 1, ToolName: "apply_patch", InputJSON: "patch"},
		)
	}
	in := BuildSessionInput("s1", Dims{Agent: "codex"}, false, msgs, calls, BuildOptions{})
	assert.Equal(t, parser.SourceSubtypeCodexPatchEvent, in.Patterns.Calls[1].SourceSubtype)
	got := DetectPatterns("s1", false, in.Patterns)
	require.Len(t, got, 1)
	assert.Equal(t, "pattern.retry_loop", got[0].Detector)
}

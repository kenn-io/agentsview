package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
)

func TestFailedCodexPatchesTriggerRunawayLoop(t *testing.T) {
	var calls []RawToolCall
	for i := range 12 {
		calls = append(calls, RawToolCall{
			MessageOrdinal: i, ToolName: "apply_patch", InputJSON: "patch",
			EventStatus: "completed", LastEventSource: "custom_tool_call_output",
			LastEventContent: "Exit code: 1\nWall time: 0.1 seconds\nOutput:\nFailed to write file a",
		})
	}
	in := BuildSessionInput("s1", Dims{Agent: "codex"}, false, nil, calls, BuildOptions{})
	got := DetectPatterns("s1", false, in.Patterns)
	var detectors []string
	for _, finding := range got {
		detectors = append(detectors, finding.Detector)
	}
	assert.Contains(t, detectors, PatternDetector(PatternRunawayLoop))
}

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

func TestCodexPatchRowsPreserveRunawayAndEditChurn(t *testing.T) {
	var calls []signals.ToolCallRow
	for i := range 12 {
		if i%2 == 0 {
			calls = append(calls, signals.ToolCallRow{MessageOrdinal: i, ToolName: "exec", Category: "Bash", InputJSON: `{"cmd":"go test ./..."}`, EventStatus: "errored"})
			continue
		}
		calls = append(calls, signals.ToolCallRow{MessageOrdinal: i, ToolName: "exec", Category: "Bash", InputJSON: "patch script", EventStatus: "completed"})
		for j, file := range []string{"a.go", "b.go"} {
			calls = append(calls, signals.ToolCallRow{MessageOrdinal: i, CallIndex: j + 1, ToolName: "apply_patch", Category: "Edit", FilePath: file, SourceSubtype: parser.SourceSubtypeCodexPatchEvent})
		}
	}
	got := DetectPatterns("s1", false, PatternInput{Calls: calls})
	var runaway, churn int
	for _, finding := range got {
		switch finding.Detector {
		case PatternDetector(PatternRunawayLoop):
			runaway++
			assert.Contains(t, finding.Text, "12 tool calls")
		case PatternDetector(PatternEditChurn):
			churn++
		}
	}
	assert.Equal(t, 1, runaway)
	assert.Equal(t, 2, churn)
}

package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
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

func TestSkillEventCarriersExcludedFromFriction(t *testing.T) {
	// Include a real shell call on each side of the compact boundary. Because
	// mid-task compaction requires two distinct shared tool names across the
	// boundary, retaining the hidden skill_event carriers would raise a false
	// mid-task compaction warning.
	msgs := []RawMessage{
		{Ordinal: 0, Role: "user", IsSystem: true, SourceSubtype: parser.SourceSubtypeSkillEvent},
		{Ordinal: 1, Role: "assistant"},
		{Ordinal: 2, Role: "user", IsSystem: true, IsCompactBoundary: true},
		{Ordinal: 3, Role: "user", IsSystem: true, SourceSubtype: parser.SourceSubtypeSkillEvent},
		{Ordinal: 4, Role: "assistant"},
		{Ordinal: 5, Role: "user", Content: "Check inbox"},
		{Ordinal: 6, Role: "assistant", Content: "Done"},
	}
	calls := []RawToolCall{
		{MessageOrdinal: 0, ToolName: "skill", Category: "Tool"},
		{MessageOrdinal: 1, ToolName: "bash", Category: "Bash", InputJSON: `{"command":"ls"}`, EventStatus: "completed"},
		{MessageOrdinal: 3, ToolName: "skill", Category: "Tool"},
		{MessageOrdinal: 4, ToolName: "bash", Category: "Bash", InputJSON: `{"command":"pwd"}`, EventStatus: "completed"},
	}
	in := BuildSessionInput("s1", Dims{Agent: "copilot"}, false, msgs, calls, BuildOptions{})
	require.Len(t, in.Patterns.Calls, 2)
	assert.Equal(t, 1, in.Patterns.Calls[0].MessageOrdinal)
	assert.Equal(t, "bash", in.Patterns.Calls[0].ToolName)
	assert.Equal(t, 4, in.Patterns.Calls[1].MessageOrdinal)
	assert.Equal(t, "bash", in.Patterns.Calls[1].ToolName)
	assert.Zero(t, in.Patterns.MidTaskCompactions)
	assert.Empty(t, DetectPatterns("s1", false, in.Patterns))

	var toolNames []string
	for _, m := range in.Messages {
		if m.Role == "tool" {
			toolNames = append(toolNames, m.ToolName)
		}
	}
	assert.Equal(t, []string{"bash", "bash"}, toolNames)
}

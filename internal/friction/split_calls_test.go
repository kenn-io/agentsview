package friction_test

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/friction"
)

func TestSessionInputMidTaskIgnoresRowsSplitFromOneCall(t *testing.T) {
	var calls []friction.RawToolCall
	for _, ordinal := range []int{0, 2} {
		id := string(rune('a' + ordinal))
		calls = append(calls,
			friction.RawToolCall{MessageOrdinal: ordinal, ToolUseID: id, ToolName: "exec", Category: "Bash"},
			friction.RawToolCall{MessageOrdinal: ordinal, CallIndex: 1, ToolUseID: id, ToolName: "apply_patch", Category: "Edit"},
		)
	}
	msgs := []friction.RawMessage{{Ordinal: 1, Role: "user", IsCompactBoundary: true}}

	in := friction.BuildSessionInput("s", friction.Dims{Agent: "codex"}, false, msgs, calls, friction.BuildOptions{})

	assert.Zero(t, in.Patterns.MidTaskCompactions)
}

func TestIterationRunawayCountsSplitRowsAsOneCall(t *testing.T) {
	var calls []friction.RawToolCall
	for i := range friction.IterationRunawayMinToolCalls - 1 {
		id := strconv.Itoa(i)
		calls = append(calls,
			friction.RawToolCall{MessageOrdinal: i + 1, ToolUseID: id, ToolName: "exec", Category: "Bash"},
			friction.RawToolCall{MessageOrdinal: i + 1, CallIndex: 1, ToolUseID: id, ToolName: "apply_patch", Category: "Edit"},
		)
	}
	msgs := []friction.RawMessage{{Ordinal: 0, Role: "user"}}
	detect := func() []friction.Signal {
		in := friction.BuildSessionInput("s", friction.Dims{Agent: "codex"}, false, msgs, calls, friction.BuildOptions{})
		var found []friction.Signal
		for _, s := range friction.DetectPatterns("s", false, in.Patterns) {
			if s.Label == friction.PatternIterationRunaway {
				found = append(found, s)
			}
		}
		return found
	}

	assert.Empty(t, detect())

	calls = append(calls, friction.RawToolCall{
		MessageOrdinal: friction.IterationRunawayMinToolCalls, CallIndex: 2,
		ToolUseID: "last", ToolName: "exec", Category: "Bash",
	})
	found := detect()
	require.Len(t, found, 1)
	assert.Contains(t, found[0].Text, fmt.Sprintf("%d tool calls", friction.IterationRunawayMinToolCalls))
}

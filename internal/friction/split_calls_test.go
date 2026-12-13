package friction_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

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

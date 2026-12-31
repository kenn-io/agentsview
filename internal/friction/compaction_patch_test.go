package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCodexPatchCompactionWindows(t *testing.T) {
	for _, tt := range []struct {
		name    string
		before  []string
		patches int
		after   []string
		want    int
	}{
		{"single file false positive", []string{"exec", "apply_patch"}, 1, nil, 0},
		{"patch rows displace provider calls", []string{"exec", "read"}, 5, []string{"read"}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msgs := []RawMessage{{Ordinal: 1, Role: "assistant"}, {Ordinal: 2, IsSystem: true, IsCompactBoundary: true}, {Ordinal: 3, Role: "assistant"}, {Ordinal: 4, Role: "assistant", SourceSubtype: parser.SourceSubtypeCodexPatchEvent}, {Ordinal: 5, Role: "assistant"}}
			var calls []RawToolCall
			for i, name := range tt.before {
				calls = append(calls, RawToolCall{MessageOrdinal: 1, CallIndex: i, ToolName: name})
			}
			calls = append(calls, RawToolCall{MessageOrdinal: 3, ToolName: "exec"})
			for i := range tt.patches {
				calls = append(calls, RawToolCall{MessageOrdinal: 4, CallIndex: i, ToolName: "apply_patch", Category: "Edit", FilePath: "a.go"})
			}
			for i, name := range tt.after {
				calls = append(calls, RawToolCall{MessageOrdinal: 5, CallIndex: i, ToolName: name})
			}
			in := BuildSessionInput("s", Dims{Agent: "codex"}, false, msgs, calls, BuildOptions{})
			assert.Equal(t, tt.want, in.Patterns.MidTaskCompactions)
			assert.Len(t, in.Patterns.Calls, len(calls))
		})
	}
}

package sessionwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCodexForkReviewStagedFindingsOnlyPublishedCalls(t *testing.T) {
	t.Parallel()
	s, err := NewCodexStagingSink(t.Context(), t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{ToolUseID: "discarded", ToolName: "exec_command", Category: "Bash"}}})
	s.AppendToolResultEvent(t.Context(), "discarded", nil, parser.ParsedToolResultEvent{ToolUseID: "discarded", Source: "function_call_output", Content: "AKIA7QHWN2DKR4FYPLJM"})
	require.NoError(t, s.Err())
	assert.Empty(t, s.Findings("child", map[string]db.StagedToolCallPosition{}))
}

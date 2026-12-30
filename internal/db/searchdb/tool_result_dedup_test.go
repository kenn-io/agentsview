package searchdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestSearchSessionFindsDedupedResultContent covers the in-session find bar,
// which reads the column in SQL instead of loading tool calls.
func TestSearchSessionFindsDedupedResultContent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s-find", "proj")
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{
		SessionID:  "s-find",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "running a tool",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			SessionID:           "s-find",
			ToolName:            "Bash",
			Category:            "Bash",
			ToolUseID:           "call_find",
			ResultContent:       "needle in the output",
			ResultContentLength: len("needle in the output"),
			ResultEvents: []db.ToolResultEvent{
				{ToolUseID: "call_find", Source: "tool_execution", Status: "started"},
				{
					ToolUseID:     "call_find",
					Source:        "tool_execution",
					Status:        "completed",
					Content:       "needle in the output",
					ContentLength: len("needle in the output"),
				},
			},
		}},
	}}))

	ordinals, err := d.SearchSession(t.Context(), "s-find", "needle")
	require.NoError(t, err)
	assert.Equal(t, []int{0}, ordinals)
}

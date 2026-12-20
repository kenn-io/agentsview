package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchContentSources(t *testing.T) {
	ts, d := newTestToolset(t)
	for _, id := range []string{"demo", "other"} {
		dbtest.SeedSession(t, d, id, "project", func(s *db.Session) {
			s.MessageCount = 3
			s.UserMessageCount = 2
			s.StartedAt = new("2024-06-15T10:00:00Z")
			s.EndedAt = new("2024-06-15T11:59:00Z")
		})
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
			dbtest.UserMsg(id, 0, "BUILD_ID"),
			toolCallMsg(id, 1, db.ToolCall{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"grep BUILD_ID build.env"}`, ToolUseID: "one", ResultEvents: []db.ToolResultEvent{{ToolUseID: "one", Source: "stdout", Status: "completed", Content: "BUILD_ID=one", ContentLength: len("BUILD_ID=one")}}}),
			toolCallMsg(id, 2, db.ToolCall{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"grep BUILD_ID build.env"}`, ToolUseID: "two", ResultEvents: []db.ToolResultEvent{{ToolUseID: "two", Source: "stdout", Status: "completed", Content: "BUILD_ID=two", ContentLength: len("BUILD_ID=two")}}}),
		}))
	}
	for _, mode := range []string{"substring", "regex"} {
		t.Run(mode, func(t *testing.T) {
			in := searchContentIn{SessionID: "demo", Pattern: new("BUILD_ID"), Mode: mode, Tool: "Bash", Sources: []string{"tool_result"}, Limit: 1, IncludeActive: true, IncludeOneShot: true, IncludeAutomated: true}
			_, first, err := ts.searchContent(t.Context(), nil, in)
			require.NoError(t, err)
			require.Len(t, first.Matches, 1)
			assert.Equal(t, "demo", first.Matches[0].SessionID)
			assert.Equal(t, "tool_result", first.Matches[0].Location)
			require.NotNil(t, first.NextCursor)
			in.Cursor = *first.NextCursor
			in.ActivityCutoff = first.ActivityCutoff
			_, second, err := ts.searchContent(t.Context(), nil, in)
			require.NoError(t, err)
			require.Len(t, second.Matches, 1)
			assert.Equal(t, "demo", second.Matches[0].SessionID)
			assert.Equal(t, "tool_result", second.Matches[0].Location)
			assert.NotEqual(t, first.Matches[0].Ordinal, second.Matches[0].Ordinal)
			assert.Nil(t, second.NextCursor)
		})
	}
	_, baseline, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "demo", Pattern: new("BUILD_ID"), Tool: "Bash", IncludeActive: true, IncludeOneShot: true, IncludeAutomated: true})
	require.NoError(t, err)
	var locations []string
	for _, match := range baseline.Matches {
		locations = append(locations, match.Location)
	}
	assert.Contains(t, locations, "tool_input")
	assert.Contains(t, locations, "tool_result")
	_, _, err = ts.searchContent(t.Context(), nil, searchContentIn{Pattern: new("BUILD_ID"), Failed: true, Sources: []string{"tool_input"}})
	require.ErrorContains(t, err, `failed and tool filters cannot search source "tool_input"`)
}

func TestSearchContentSourcesThinkingListing(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSessionWithMessages(t, d, "thinking", "project", []db.Message{
		{SessionID: "thinking", Ordinal: 0, Role: "assistant", Content: "answer", ThinkingText: "reasoning", HasThinking: true},
	})
	_, out, err := ts.searchContent(t.Context(), nil, searchContentIn{SessionID: "thinking", Sources: []string{"thinking"}})
	require.NoError(t, err)
	require.Len(t, out.Matches, 1)
	assert.Equal(t, "thinking", out.Matches[0].Location)
	assert.Equal(t, "reasoning", out.Matches[0].Snippet)
}

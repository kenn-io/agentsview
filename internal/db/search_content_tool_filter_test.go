package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Image text records no result status, so only the tool filter reaches it,
// through the owning call or result event.
func TestSearchContentToolFilterImageText(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedUnitSession(t, d, "images", nil, []Message{
		{Ordinal: 0, Role: "user", Content: "look at the screenshots"},
		{Ordinal: 1, Role: "assistant", Content: "reading", ToolCalls: []ToolCall{
			{ToolName: "Bash", Category: "Bash", ToolUseID: "bash", InputJSON: `{}`, ResultContent: "ran"},
			{
				ToolName: "Read", Category: "Read", ToolUseID: "read", InputJSON: `{}`,
				ResultEvents: []ToolResultEvent{{ToolUseID: "read", Source: "stdout", Status: "errored", Content: "read"}},
			},
		}},
	})
	_, err := d.getWriter().ExecContext(t.Context(), `
		INSERT INTO image_text_cache(image_hash,processor,provider,model,revision,text,succeeded)
		VALUES ('hash','processor','provider','model','revision','TS2322 in a screenshot',1);
		INSERT INTO image_text_occurrences(session_id,call_id,image_index,image_hash)
		SELECT session_id,id,0,'hash' FROM tool_calls WHERE tool_use_id = 'bash';
		INSERT INTO image_text_occurrences(session_id,event_id,image_index,image_hash)
		SELECT session_id,id,0,'hash' FROM tool_result_events WHERE tool_use_id = 'read'`)
	require.NoError(t, err)

	for _, mode := range []string{"substring", "regex"} {
		count := func(f ContentSearchFilter) int {
			t.Helper()
			f.Pattern, f.Mode, f.Limit = "in a screenshot", mode, 50
			page, err := d.SearchContent(t.Context(), f)
			require.NoError(t, err)
			return len(page.Matches)
		}
		assert.Equal(t, 2, count(ContentSearchFilter{Sources: []string{"tool_result"}}), mode)
		assert.Equal(t, 1, count(ContentSearchFilter{Tool: "Bash"}), mode+": call-owned image")
		assert.Equal(t, 1, count(ContentSearchFilter{Tool: "Read"}), mode+": event-owned image")
		assert.Zero(t, count(ContentSearchFilter{Tool: "Edit"}), mode)
		assert.Zero(t, count(ContentSearchFilter{FailedOnly: true}), mode+": image text has no status")
	}
}

func TestOperationFilterValidation(t *testing.T) {
	for _, tc := range []struct {
		filter  ContentSearchFilter
		message string
	}{
		{ContentSearchFilter{Operation: "delete"}, `invalid operation "delete"`},
		{ContentSearchFilter{Operation: "write", FailedOnly: true}, "operation searches tool input"},
		{ContentSearchFilter{Operation: "read", Mode: "fts"}, "need substring, regex, or literal mode"},
		{ContentSearchFilter{Operation: "write", Sources: []string{"messages"}}, `cannot search source "messages"`},
	} {
		err := ApplyToolFilters(&tc.filter)
		var input *SearchInputError
		require.ErrorAs(t, err, &input)
		require.ErrorContains(t, err, tc.message)
	}
}

func TestSearchContentQuotedToolResult(t *testing.T) {
	d := testDB(t)
	seedUnitSession(t, d, "demo", nil, []Message{
		{Role: "assistant", Content: "running", ToolCalls: []ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "bash", InputJSON: "{}",
			ResultEvents: []ToolResultEvent{{ToolUseID: "bash", Source: "stdout", Status: "errored", Content: "connection reset by peer"}},
		}}},
	})
	for _, f := range []ContentSearchFilter{
		{Sources: []string{"tool_result"}},
		{Tool: "Bash", FailedOnly: true},
	} {
		f.Pattern = `"connection reset"`
		page, err := d.SearchContent(t.Context(), f)
		require.NoError(t, err)
		assert.Len(t, page.Matches, 1, "%+v", f)
	}
}

package db

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchContentToolFilters(t *testing.T) {
	d := testDB(t)
	event := func(id, status, content string) []ToolResultEvent {
		return []ToolResultEvent{{ToolUseID: id, Source: "stdout", Status: status, Content: content}}
	}
	seedUnitSession(t, d, "tools", nil, []Message{
		{Ordinal: 0, Role: "user", Content: "fix the build"},
		{
			Ordinal: 1, Role: "assistant", Content: "trying",
			ToolCalls: []ToolCall{
				{
					ToolName: "Bash", Category: "Bash", ToolUseID: "bash-failed", InputJSON: `{"command":"tsc"}`,
					ResultEvents: event("bash-failed", "errored", "main.ts: error TS2322 bash failed"),
				},
				{
					ToolName: "Bash", Category: "Bash", ToolUseID: "bash-ok", InputJSON: `{"command":"grep"}`,
					ResultEvents: event("bash-ok", "completed", "notes mention TS2322 bash ok"),
				},
				{
					ToolName: "Read", Category: "Read", ToolUseID: "read-failed", InputJSON: `{"path":"a.ts"}`,
					ResultEvents: event("read-failed", "errored", "TS2322 read failed"),
				},
				{
					ToolName: "Bash", Category: "Bash", ToolUseID: "bash-legacy", InputJSON: `{"command":"make"}`,
					ResultContent: "TS2322 bash legacy result",
				},
				{ToolName: "Edit", Category: "Edit", ToolUseID: "edit", InputJSON: `{"note":"TS2322 edit input"}`},
			},
		},
	})

	for _, mode := range []string{"substring", "regex"} {
		t.Run(mode, func(t *testing.T) {
			search := func(f ContentSearchFilter) []string {
				t.Helper()
				f.Pattern, f.Mode, f.Limit = "TS2322", mode, 50
				page, err := d.SearchContent(t.Context(), f)
				require.NoError(t, err)
				var got []string
				for _, m := range page.Matches {
					_, after, _ := strings.Cut(m.Snippet, "TS2322 ")
					got = append(got, m.Location+": "+after)
				}
				slices.Sort(got)
				return got
			}
			assert.Equal(t, []string{
				"tool_result: bash failed",
				"tool_result: read failed",
			}, search(ContentSearchFilter{FailedOnly: true}), "statusless legacy results never count as failed")
			assert.Equal(t, []string{
				"tool_result: bash failed",
			}, search(ContentSearchFilter{FailedOnly: true, Tool: "Bash"}))
			assert.Equal(t, []string{
				"tool_result: bash failed",
				"tool_result: bash legacy result",
				"tool_result: bash ok",
			}, search(ContentSearchFilter{Tool: "Bash"}))
			assert.Equal(t, []string{
				"tool_input: edit input\"}",
			}, search(ContentSearchFilter{Tool: "Edit"}))
		})
	}

	for name, f := range map[string]ContentSearchFilter{
		"failed messages":   {FailedOnly: true, Sources: []string{"messages"}},
		"failed tool input": {FailedOnly: true, Sources: []string{"tool_input"}},
		"tool messages":     {Tool: "Bash", Sources: []string{"tool_result", "messages"}},
		"fts":               {FailedOnly: true, Mode: "fts"},
		"semantic":          {Tool: "Bash", Mode: "semantic"},
	} {
		t.Run(name, func(t *testing.T) {
			f.Pattern = "TS2322"
			_, err := d.SearchContent(t.Context(), f)
			_, ok := errors.AsType[*SearchInputError](err)
			assert.True(t, ok, "want a search input error, got %v", err)
		})
	}
}

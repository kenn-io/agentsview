package dbtest

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

const toolFilterProject = "tool-filters"

// SeedToolFilters writes failed, successful, and statusless tool results from
// several tools for AssertToolFilters.
func SeedToolFilters(t *testing.T, d *db.DB) {
	t.Helper()
	const id = "tool-filters"
	SeedSession(t, d, id, toolFilterProject, func(s *db.Session) {
		s.UserMessageCount = 2
		s.MessageCount = 4
		s.StartedAt = new("2024-06-15T10:00:00Z")
		s.EndedAt = new("2024-06-15T11:00:00Z")
	})
	event := func(useID, status, content string) []db.ToolResultEvent {
		return []db.ToolResultEvent{{ToolUseID: useID, Source: "stdout", Status: status, Content: content, ContentLength: len(content)}}
	}
	call := func(tool, useID, input string) db.ToolCall {
		return db.ToolCall{ToolName: tool, Category: tool, ToolUseID: useID, InputJSON: input}
	}
	// The next message reuses the ID at the same call index.
	earlier := call("Edit", "bash-failed", `{}`)
	earlier.ResultContent = "TS2322 edit earlier message"
	earlier.ResultContentLength = len(earlier.ResultContent)
	bashFailed := call("Bash", "bash-failed", `{"command":"tsc"}`)
	bashFailed.ResultEvents = event("bash-failed", "errored", "main.ts: error TS2322 bash failed")
	bashOK := call("Bash", "bash-ok", `{"command":"grep"}`)
	bashOK.ResultEvents = event("bash-ok", "completed", "notes mention TS2322 bash ok")
	readFailed := call("Read", "read-failed", `{"path":"a.ts"}`)
	readFailed.ResultEvents = event("read-failed", "errored", "TS2322 read failed")
	emptyID := call("Bash", "", `{"command":"npm test"}`)
	emptyID.ResultEvents = event("", "errored", "TS2322 bash empty id")
	emptyID.ResultContent = "TS2322 bash summary replaced by event"
	emptyID.ResultContentLength = len(emptyID.ResultContent)
	// The Read event must not hide the Edit result with the same ID.
	reusedEdit := call("Edit", "reused", `{"note":"other"}`)
	reusedEdit.ResultContent = "TS2322 edit legacy result"
	reusedEdit.ResultContentLength = len(reusedEdit.ResultContent)
	reusedRead := call("Read", "reused", `{"path":"b.ts"}`)
	reusedRead.ResultEvents = event("reused", "errored", "TS2322 read reused id")
	// A different empty-ID call still needs its legacy result.
	legacy := call("Bash", "", `{"command":"make"}`)
	legacy.ResultContent = "TS2322 bash legacy result"
	legacy.ResultContentLength = len(legacy.ResultContent)
	legacy.ResultEvents = []db.ToolResultEvent{{Source: "tool_execution", Status: "started"}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "fix the build"},
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: "editing", HasToolUse: true, ToolCalls: []db.ToolCall{earlier}},
		{SessionID: id, Ordinal: 2, Role: "assistant", Content: "trying", HasToolUse: true, ToolCalls: []db.ToolCall{
			bashFailed, bashOK, readFailed, emptyID, reusedEdit, reusedRead, legacy,
			call("Edit", "edit", `{"note":"TS2322 edit input"}`),
		}},
		{SessionID: id, Ordinal: 3, Role: "user", Content: "thanks"},
	}))
}

// AssertToolFilters checks the failed and tool content-search filters.
func AssertToolFilters(t *testing.T, store db.Store) {
	t.Helper()
	for _, mode := range []string{"substring", "regex"} {
		for _, session := range []string{"", "tool-filters"} {
			t.Run(mode+"/"+session, func(t *testing.T) {
				search := func(f db.ContentSearchFilter) []string {
					t.Helper()
					f.Pattern, f.Mode, f.Project, f.SessionID, f.Limit = "TS2322", mode, toolFilterProject, session, 50
					page, err := store.SearchContent(t.Context(), f)
					require.NoError(t, err)
					var got []string
					for _, m := range page.Matches {
						if f.Tool != "" {
							assert.Equal(t, f.Tool, m.ToolName, "tool for %q", m.Snippet)
						}
						_, after, _ := strings.Cut(m.Snippet, "TS2322 ")
						got = append(got, m.Location+": "+after)
					}
					slices.Sort(got)
					return got
				}
				assert.Equal(t, []string{
					"tool_result: bash empty id",
					"tool_result: bash failed",
					"tool_result: read failed",
					"tool_result: read reused id",
				}, search(db.ContentSearchFilter{FailedOnly: true}), "successful and statusless results are not failed")
				assert.Equal(t, []string{
					"tool_result: bash empty id",
					"tool_result: bash failed",
				}, search(db.ContentSearchFilter{FailedOnly: true, Tool: "Bash"}))
				assert.Equal(t, []string{
					"tool_result: bash empty id",
					"tool_result: bash failed",
					"tool_result: bash legacy result",
					"tool_result: bash ok",
				}, search(db.ContentSearchFilter{Tool: "Bash"}))
				assert.Equal(t, []string{
					"tool_input: edit input\"}",
					"tool_result: edit earlier message",
					"tool_result: edit legacy result",
				}, search(db.ContentSearchFilter{Tool: "Edit"}), "a reused call ID does not lend its result to another tool")
				assert.Equal(t, []string{
					"tool_result: read failed",
					"tool_result: read reused id",
				}, search(db.ContentSearchFilter{Tool: "Read"}))
			})
		}
	}
	for name, f := range map[string]db.ContentSearchFilter{
		"failed messages":   {FailedOnly: true, Sources: []string{"messages"}},
		"failed tool input": {FailedOnly: true, Sources: []string{"tool_input"}},
		"tool messages":     {Tool: "Bash", Sources: []string{"tool_result", "messages"}},
		"fts":               {FailedOnly: true, Mode: "fts"},
		"semantic":          {Tool: "Bash", Mode: "semantic"},
	} {
		t.Run(name, func(t *testing.T) {
			f.Pattern = "TS2322"
			_, err := store.SearchContent(t.Context(), f)
			_, ok := errors.AsType[*db.SearchInputError](err)
			assert.True(t, ok, "want a search input error, got %v", err)
		})
	}
}

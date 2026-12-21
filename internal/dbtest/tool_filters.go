package dbtest

import (
	"encoding/json/v2"
	"errors"
	"fmt"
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
		s.MessageCount = 3
		s.StartedAt = new("2024-06-15T10:00:00Z")
		s.EndedAt = new("2024-06-15T11:00:00Z")
	})
	event := func(useID, status, content string) []db.ToolResultEvent {
		return []db.ToolResultEvent{{ToolUseID: useID, Source: "stdout", Status: status, Content: content, ContentLength: len(content)}}
	}
	call := func(tool, useID, input string) db.ToolCall {
		return db.ToolCall{ToolName: tool, Category: tool, ToolUseID: useID, InputJSON: input}
	}
	bashFailed := call("Bash", "bash-failed", `{"command":"tsc"}`)
	bashFailed.ResultEvents = event("bash-failed", "errored", "main.ts: error TS2322 bash failed")
	bashOK := call("Bash", "bash-ok", `{"command":"grep"}`)
	bashOK.ResultEvents = event("bash-ok", "completed", "notes mention TS2322 bash ok")
	readFailed := call("Read", "read-failed", `{"path":"a.ts"}`)
	readFailed.ResultEvents = event("read-failed", "errored", "TS2322 read failed")
	emptyID := call("Bash", "", `{"command":"npm test"}`)
	emptyID.ResultEvents = event("", "errored", "TS2322 bash empty id")
	// Codex can reuse a call ID; the event belongs to the Read call.
	reusedEdit := call("Edit", "reused", `{"note":"other"}`)
	reusedRead := call("Read", "reused", `{"path":"b.ts"}`)
	reusedRead.ResultEvents = event("reused", "errored", "TS2322 read reused id")
	legacy := call("Bash", "bash-legacy", `{"command":"make"}`)
	legacy.ResultContent = "TS2322 bash legacy result"
	legacy.ResultContentLength = len(legacy.ResultContent)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "fix the build"},
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: "trying", HasToolUse: true, ToolCalls: []db.ToolCall{
			bashFailed, bashOK, readFailed, emptyID, reusedEdit, reusedRead, legacy,
			call("Edit", "edit", `{"note":"TS2322 edit input"}`),
		}},
		{SessionID: id, Ordinal: 2, Role: "user", Content: "thanks"},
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

// SeedOperationFilters records reads, writes, and shell calls with the same text.
func SeedOperationFilters(t *testing.T, d *db.DB) {
	t.Helper()
	seedArchivedOperationFilters(t, d)
	SeedSession(t, d, "operation-encoding", "operation-encoding", WithMessageCount(3), func(s *db.Session) { s.UserMessageCount = 2 })
	var encodedCalls []db.ToolCall
	for _, input := range []string{`{"content":"\u0061bc"}`, `{"content":"xabcx"}`, `{"content":"ABC"}`, `{"content":"zzz"}`, `{"content":"alpha beta"}`} {
		encodedCalls = append(encodedCalls, db.ToolCall{ToolName: "Write", Category: "Write", InputJSON: input})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "operation-encoding", []db.Message{
		{SessionID: "operation-encoding", Ordinal: 0, Role: "user", Content: "write files"},
		{SessionID: "operation-encoding", Ordinal: 1, Role: "assistant", Content: "writes", HasToolUse: true, ToolCalls: encodedCalls},
		{SessionID: "operation-encoding", Ordinal: 2, Role: "user", Content: "thanks"},
	}))
	SeedSession(t, d, "operations", "operations", func(s *db.Session) {
		s.UserMessageCount = 2
		s.MessageCount = 3
		s.StartedAt = new("2024-06-15T10:00:00Z")
		s.EndedAt = new("2024-06-15T11:00:00Z")
	})
	calls := []db.ToolCall{}
	for i, category := range []string{"Read", "Bash", "Edit", "Edit", "Bash", "Edit", "Edit"} {
		input := `{"text":"model_reasoning_effort"}`
		if i == 5 || i == 6 {
			input = `{"text":"unrelated"}`
		}
		name := category
		if i == 3 || i == 6 {
			name = "apply_patch"
		}
		calls = append(calls, db.ToolCall{ToolName: name, Category: category, ToolUseID: fmt.Sprint(i), FilePath: fmt.Sprintf("file%d.toml", i), InputJSON: input, ResultContent: "model_reasoning_effort", ObservedOutcome: new("success")})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "operations", []db.Message{{SessionID: "operations", Ordinal: 0, Role: "user", Content: "change settings"}, {SessionID: "operations", Ordinal: 1, Role: "assistant", Content: "tools", HasToolUse: true, ToolCalls: calls}, {SessionID: "operations", Ordinal: 2, Role: "user", Content: "thanks"}}))
}

// AssertOperationFilters exercises category filtering before pagination.
func AssertOperationFilters(t *testing.T, store db.Store) {
	t.Helper()
	assertArchivedOperationFilters(t, store)
	for _, tc := range []struct {
		mode, pattern string
		count         int
	}{
		{"substring", "abc", 3},
		{"regex", "abc", 2},
		{"regex", "ABC", 1},
		{"regex", "(?i)abc", 3},
		{"substring", `"alpha beta"`, 1},
		{"regex", `"alpha beta"`, 0},
	} {
		for _, session := range []string{"", "operation-encoding"} {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "operation-encoding", SessionID: session, Operation: "write", Mode: tc.mode, Pattern: tc.pattern})
			require.NoError(t, err)
			assert.Len(t, page.Matches, tc.count, "%s %s %s", session, tc.mode, tc.pattern)
		}
	}
	for _, mode := range []string{"substring", "regex"} {
		for _, session := range []string{"", "operations"} {
			f := db.ContentSearchFilter{Pattern: "model_reasoning_effort", Mode: mode, Project: "operations", SessionID: session, Limit: 50, Sources: []string{"tool_input"}}
			page, err := store.SearchContent(t.Context(), f)
			require.NoError(t, err)
			assert.Len(t, page.Matches, 5)
			f.Operation = "write"
			f.Limit = 1
			var matches []db.ContentMatch
			for {
				page, err = store.SearchContent(t.Context(), f)
				require.NoError(t, err)
				matches = append(matches, page.Matches...)
				if page.NextCursor == 0 {
					break
				}
				f.Cursor = page.NextCursor
			}
			require.Len(t, matches, 2)
			assert.ElementsMatch(t, []string{"Edit", "apply_patch"}, []string{matches[0].ToolName, matches[1].ToolName})
			for _, m := range matches {
				assert.Equal(t, map[string]string{"Edit": "file2.toml", "apply_patch": "file3.toml"}[m.ToolName], m.FilePath)
				assert.Equal(t, "success", m.Outcome)
			}
			f.Operation = "read"
			f.Cursor = 0
			f.Limit = 50
			page, err = store.SearchContent(t.Context(), f)
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, "Read", page.Matches[0].ToolName)
		}
	}
}

// Seed full recorded inputs without source transcripts, as in retained archives.
func seedArchivedOperationFilters(t *testing.T, d *db.DB) {
	t.Helper()
	for _, shape := range []string{"raw", "json"} {
		id := "archived-operations-" + shape
		SeedSession(t, d, id, "archived-operations", WithMessageCount(3), func(s *db.Session) { s.UserMessageCount = 2 })
		patch := "*** Begin Patch\n*** Update File: first.txt\n*** Move to: renamed.txt\n@@\n+unique-setting\n*** Add File: sibling.txt\n+other-value\n*** Update File: first.txt\n@@\n+repeated-section\n*** End Patch"
		if shape == "json" {
			encoded, err := json.Marshal(map[string]string{"patch": patch})
			require.NoError(t, err)
			patch = string(encoded)
		}
		var calls []db.ToolCall
		for _, path := range []string{"sibling.txt", "first.txt", "renamed.txt"} {
			calls = append(calls, db.ToolCall{ToolName: "apply_patch", Category: "Edit", FilePath: path, InputJSON: patch, ObservedOutcome: new("success")})
		}
		calls = append(calls, db.ToolCall{ToolName: "read_files", Category: "Read", InputJSON: `{"files":[{"path":"first-read.txt"},{"path":"second-read.txt"}]}`})
		recorded := `{"path":"old.txt","kind":{"type":"move","move_path":"new.txt"},"diff":"recorded-change"}`
		calls = append(calls, db.ToolCall{ToolName: "apply_patch", Category: "Edit", FilePath: "old.txt", InputJSON: recorded, ObservedOutcome: new("success")})
		input, err := json.Marshal(map[string]string{"file_path": `C:\workspace\target.txt`, "new_string": "model_reasoning_effort = \"high\"\nsecond line", "source": "folder/file"})
		require.NoError(t, err)
		calls = append(calls, db.ToolCall{ToolName: "Edit", Category: "Edit", FilePath: `C:\workspace\target.txt`, InputJSON: string(input), ObservedOutcome: new("failure")})
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "edit files"}, {SessionID: id, Ordinal: 1, Role: "assistant", Content: "recorded edits", HasToolUse: true, ToolCalls: calls}, {SessionID: id, Ordinal: 2, Role: "user", Content: "thanks"}}))
	}
}

func assertArchivedOperationFilters(t *testing.T, store db.Store) {
	t.Helper()
	for _, shape := range []string{"raw", "json"} {
		for _, mode := range []string{"", "substring", "regex"} {
			for _, pattern := range []string{"unique-setting", "repeated-section", "sibling.txt"} {
				f := db.ContentSearchFilter{SessionID: "archived-operations-" + shape, Operation: "write", Pattern: pattern, Mode: mode, Limit: 1}
				var paths []string
				for {
					page, err := store.SearchContent(t.Context(), f)
					require.NoError(t, err)
					for _, m := range page.Matches {
						paths = append(paths, m.FilePath)
						assert.Equal(t, "success", m.Outcome)
						assert.Equal(t, "apply_patch", m.ToolName)
						if pattern != "sibling.txt" {
							assert.NotContains(t, m.Snippet, "other-value")
						}
					}
					if page.NextCursor == 0 {
						break
					}
					require.Greater(t, page.NextCursor, f.Cursor)
					f.Cursor = page.NextCursor
				}
				want := []string{"first.txt", "renamed.txt"}
				if pattern == "repeated-section" {
					want = []string{"first.txt"}
				}
				if pattern == "sibling.txt" {
					want = []string{"sibling.txt"}
				}
				assert.ElementsMatch(t, want, paths, "%s %s %s", shape, mode, pattern)
			}
		}
		read, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: "archived-operations-" + shape, Operation: "read", Pattern: "second-read.txt"})
		require.NoError(t, err)
		require.Len(t, read.Matches, 1)
		assert.Empty(t, read.Matches[0].FilePath)
		for _, pattern := range []string{"recorded-change", "new.txt"} {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: "archived-operations-" + shape, Operation: "write", Pattern: pattern})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, "old.txt", page.Matches[0].FilePath)
		}
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: "archived-operations-" + shape, Operation: "write", Pattern: `high"\nsecond`})
		require.NoError(t, err)
		assert.Empty(t, page.Matches)
		for _, pattern := range []string{`C:\workspace\target.txt`, `model_reasoning_effort = "high"`, "high\"\nsecond", `"`, `\`, "\n", "/", "folder/file"} {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: "archived-operations-" + shape, Operation: "write", Tool: "Edit", Pattern: pattern})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1, "%q", pattern)
			assert.Equal(t, `C:\workspace\target.txt`, page.Matches[0].FilePath)
			assert.Equal(t, "failure", page.Matches[0].Outcome)
		}
	}
}

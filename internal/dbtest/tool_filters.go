package dbtest

import (
	"encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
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
	seedCodeModePatches(t, d)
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
		calls = append(calls, db.ToolCall{ToolName: name, Category: category, ToolUseID: strconv.Itoa(i), FilePath: "file" + strconv.Itoa(i) + ".toml", InputJSON: input, ResultContent: "model_reasoning_effort", ObservedOutcome: new("success")})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "operations", []db.Message{{SessionID: "operations", Ordinal: 0, Role: "user", Content: "change settings"}, {SessionID: "operations", Ordinal: 1, Role: "assistant", Content: "tools", HasToolUse: true, ToolCalls: calls}, {SessionID: "operations", Ordinal: 2, Role: "user", Content: "thanks"}}))
}

// AssertOperationFilters exercises category filtering before pagination.
func AssertOperationFilters(t *testing.T, store db.Store) {
	t.Helper()
	assertArchivedOperationFilters(t, store)
	assertCodeModePatches(t, store)
	for _, mode := range []string{"substring", "regex"} {
		for _, session := range []string{"", "operations"} {
			f := db.ContentSearchFilter{Pattern: "model_reasoning_effort", Mode: mode, Project: "operations", SessionID: session, Limit: 50, Sources: []string{"tool_input"}}
			if session == "" {
				page, err := store.SearchContent(t.Context(), f)
				require.NoError(t, err)
				assert.Len(t, page.Matches, 5)
			}
			f.Operation = "write"
			f.Limit = 1
			var matches []db.ContentMatch
			for {
				page, err := store.SearchContent(t.Context(), f)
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
			if session != "" {
				continue
			}
			f.Operation = "read"
			f.Cursor = 0
			f.Limit = 50
			page, err := store.SearchContent(t.Context(), f)
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, "Read", page.Matches[0].ToolName)
		}
	}
}

// Seed full recorded inputs without source transcripts, as in retained archives.
func seedArchivedOperationFilters(t *testing.T, d *db.DB) {
	t.Helper()
	SeedSession(t, d, "quoted-operations", "quoted-operations", WithMessageCount(2), func(s *db.Session) { s.UserMessageCount = 2 })
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "quoted-operations", []db.Message{
		{SessionID: "quoted-operations", Ordinal: 0, Role: "user", Content: "edit settings"},
		{SessionID: "quoted-operations", Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{
			{ToolName: "Edit", Category: "Edit", FilePath: "edit.toml", InputJSON: `{"new_string":"model_reasoning_effort = \"high\""}`},
			{ToolName: "Edit", Category: "Edit", FilePath: "phrase.txt", InputJSON: `{"new_string":"alpha beta"}`},
			{ToolName: "read_files", Category: "Read", InputJSON: `{"files":[{"path":"C:\\Users\\x\\a.txt"}]}`},
			{ToolName: "apply_patch", Category: "Edit", FilePath: "patch.toml", InputJSON: `{"path":"patch.toml","kind":"update","diff":"+model_reasoning_effort = \"high\""}`},
		}},
	}))
	for _, shape := range []string{"raw", "json"} {
		id := "archived-operations-" + shape
		SeedSession(t, d, id, "archived-operations", WithMessageCount(3), func(s *db.Session) { s.UserMessageCount = 2 })
		patch := "*** Begin Patch\n*** Update File: first.txt\n*** Move to: renamed.txt\n@@\n+unique-setting\n+setting = \"enabled\"\n*** Add File: sibling.txt\n+other-value\n*** Update File: first.txt\n@@\n+repeated-section\n*** End Patch"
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
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "edit files"}, {SessionID: id, Ordinal: 1, Role: "assistant", Content: "recorded edits", HasToolUse: true, ToolCalls: calls}, {SessionID: id, Ordinal: 2, Role: "user", Content: "thanks"}}))
	}
}

func assertArchivedOperationFilters(t *testing.T, store db.Store) {
	t.Helper()
	for _, tc := range []struct{ operation, pattern string }{
		{"write", `"alpha beta"`},
		{"read", `C:\Users\x\a.txt`},
	} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "quoted-operations", Operation: tc.operation, Pattern: tc.pattern})
		require.NoError(t, err)
		assert.Len(t, page.Matches, 1, tc.pattern)
	}
	for _, mode := range []string{"substring", "regex"} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "quoted-operations", Operation: "write", Pattern: `model_reasoning_effort = "high"`, Mode: mode, Limit: 50})
		require.NoError(t, err)
		var paths []string
		for _, match := range page.Matches {
			paths = append(paths, match.FilePath)
		}
		assert.ElementsMatch(t, []string{"edit.toml", "patch.toml"}, paths, mode)
	}
	for _, mode := range []string{"substring", "regex"} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "archived-operations", Operation: "write", Pattern: `setting = "enabled"`, Mode: mode, Limit: 50})
		require.NoError(t, err)
		assert.Len(t, page.Matches, 4, mode)
	}
	for _, shape := range []string{"raw", "json"} {
		for _, mode := range []string{"substring", "regex"} {
			for _, pattern := range []string{"unique-setting", `setting = "enabled"`, "repeated-section", "sibling.txt"} {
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
	}
}

// seedOperationSession records one assistant turn of tool calls after a prompt.
func seedOperationSession(t *testing.T, d *db.DB, id string, assistant ...db.Message) {
	t.Helper()
	SeedSession(t, d, id, id, func(s *db.Session) {
		s.UserMessageCount = 2
		s.MessageCount = 3
		s.StartedAt = new("2024-06-15T10:00:00Z")
		s.EndedAt = new("2024-06-15T11:00:00Z")
	})
	msgs := []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "edit files"}}
	for i, m := range assistant {
		m.SessionID, m.Ordinal, m.Role, m.HasToolUse = id, i+1, "assistant", len(m.ToolCalls) > 0
		msgs = append(msgs, m)
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, msgs))
}

// seedCodeModePatches records patches that code-mode exec scripts apply, one
// with and one without the patch event Codex writes after it, and an edit
// whose stored input spells a letter as a JSON escape.
func seedCodeModePatches(t *testing.T, d *db.DB) {
	t.Helper()
	patchFor := func(marker string, files ...string) string {
		text := "*** Begin Patch\n"
		for _, file := range files {
			text += "*** Update File: " + file + "\n@@\n+shared-value " + marker + "\n"
		}
		return "await tools.exec_command({cmd: 'echo shell-only'}); await tools.apply_patch(`" + text + "*** End Patch`)"
	}
	patch := func(files ...string) string { return patchFor("only", files...) }
	exec := func(script string) db.Message {
		return db.Message{ToolCalls: []db.ToolCall{{ToolName: "exec", Category: "Bash", InputJSON: script, ObservedOutcome: new("success")}}}
	}
	seedOperationSession(t, d, "code-mode", exec(patch("first.txt", "second.txt")))
	// The event names its file by absolute path, comes after another message,
	// and records only one of the script's two patches.
	event := db.Message{SourceSubtype: parser.SourceSubtypeCodexPatchEvent, ToolCalls: []db.ToolCall{{ToolName: "apply_patch", Category: "Edit", FilePath: "/work/event.txt", InputJSON: `{"path":"/work/event.txt","kind":"update","diff":"+shared-value event-only"}`, ObservedOutcome: new("success")}}}
	seedOperationSession(t, d, "code-mode-event", exec(patch("event.txt", "other.txt")), db.Message{Content: "still running"}, event)
	// A later exec's patch event does not record an earlier exec's patch to the same file.
	later := db.Message{SourceSubtype: parser.SourceSubtypeCodexPatchEvent, ToolCalls: []db.ToolCall{{ToolName: "apply_patch", Category: "Edit", FilePath: "/work/same.txt", InputJSON: `{"path":"/work/same.txt","kind":"update","diff":"+shared-value newer"}`, ObservedOutcome: new("success")}}}
	seedOperationSession(t, d, "code-mode-older", exec(patchFor("older", "same.txt")), exec(patchFor("newer", "same.txt")), later)
	seedOperationSession(t, d, "escaped-input", db.Message{ToolCalls: []db.ToolCall{{ToolName: "Edit", Category: "Edit", FilePath: "esc.txt", InputJSON: `{"new_string":"\u0061bc-escaped"}`}}})
}

func assertCodeModePatches(t *testing.T, store db.Store) {
	t.Helper()
	search := func(session, pattern string, cursor int) db.ContentSearchPage {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: session, Operation: "write", Pattern: pattern, Limit: 1, Cursor: cursor})
		require.NoError(t, err)
		return page
	}
	first := search("code-mode", "shared-value", 0)
	require.Len(t, first.Matches, 1)
	assert.Equal(t, "first.txt", first.Matches[0].FilePath)
	require.NotZero(t, first.NextCursor)
	second := search("code-mode", "shared-value", first.NextCursor)
	require.Len(t, second.Matches, 1)
	assert.Equal(t, "second.txt", second.Matches[0].FilePath)
	assert.Empty(t, search("code-mode", "shell-only", 0).Matches)
	// A file a patch event recorded matches once, through the event.
	recorded, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: "code-mode-event", Operation: "write", Pattern: "shared-value", Limit: 10})
	require.NoError(t, err)
	found := map[string]string{}
	for _, m := range recorded.Matches {
		found[m.FilePath] = m.ToolName
	}
	assert.Len(t, recorded.Matches, 2)
	assert.Equal(t, map[string]string{"/work/event.txt": "apply_patch", "other.txt": "exec"}, found)
	older, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: "code-mode-older", Operation: "write", Pattern: "shared-value", Limit: 10})
	require.NoError(t, err)
	var snippets []string
	for _, m := range older.Matches {
		snippets = append(snippets, m.ToolName+":"+strconv.FormatBool(strings.Contains(m.Snippet, "older")))
	}
	assert.ElementsMatch(t, []string{"exec:true", "apply_patch:false"}, snippets)
	// The pattern matches the decoded input, not the stored escape.
	escaped := search("escaped-input", "abc-escaped", 0)
	require.Len(t, escaped.Matches, 1)
	assert.Equal(t, "esc.txt", escaped.Matches[0].FilePath)
}

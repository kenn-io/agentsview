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

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

const toolFilterProject = "tool-filters"

// SeedToolFilters writes failed, successful, and statusless tool results from
// several tools for AssertToolFilters.
func SeedToolFilters(t *testing.T, d *archivedb.DB) {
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
func AssertToolFilters(t *testing.T, store archivedb.Store) {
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

// SeedOperationFilters records reads, writes, and shell calls with the same text.
func SeedOperationFilters(t *testing.T, d *archivedb.DB) {
	t.Helper()
	SeedSession(t, d, "operation-escapes", "operation-escapes", WithMessageCount(1), func(s *db.Session) { s.UserMessageCount = 2 })
	escapeCalls := []db.ToolCall{
		{ToolName: "Write", Category: "Write", InputJSON: `{"content":"xabcx"}`, FilePath: "lower"},
		{ToolName: "Write", Category: "Write", InputJSON: `{"content":"ABC"}`, FilePath: "upper"},
		{ToolName: "Write", Category: "Write", InputJSON: `{"content":"\u0061bc"}`, FilePath: "escaped"},
		{ToolName: "Write", Category: "Write", InputJSON: `{"content":"zzz"}`, FilePath: "other"},
		{ToolName: "Write", Category: "Write", InputJSON: `{"content":"prefix/path\nsuffix"}`, FilePath: "line"},
		{ToolName: "Edit", Category: "Edit", InputJSON: `{"old_string":"alpha","new_string":"beta"}`, FilePath: "separate"},
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "operation-escapes", []db.Message{{SessionID: "operation-escapes", Ordinal: 0, Role: "assistant", HasToolUse: true, ToolCalls: escapeCalls}}))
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
func AssertOperationFilters(t *testing.T, store archivedb.Store) {
	t.Helper()
	for _, tc := range []struct {
		pattern, mode string
		paths         []string
	}{
		{"abc", "substring", []string{"lower", "upper", "escaped"}},
		{"abc", "regex", []string{"lower", "escaped"}},
		{"ABC", "regex", []string{"upper"}},
		{"(?i)abc", "regex", []string{"lower", "upper", "escaped"}},
		{"abc|prefix/path", "regex", []string{"lower", "escaped", "line"}},
		{"abc|zz", "regex", []string{"lower", "escaped", "other"}},
		{"prefix/path", "substring", []string{"line"}},
		{"path\nsuffix", "substring", []string{"line"}},
		{"alpha\nbeta", "substring", nil},
		{`alpha\s+beta`, "regex", nil},
	} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "operation-escapes", Operation: "write", Pattern: tc.pattern, Mode: tc.mode, Limit: 50})
		require.NoError(t, err)
		var paths []string
		for _, m := range page.Matches {
			paths = append(paths, m.FilePath)
		}
		assert.ElementsMatch(t, tc.paths, paths, tc.pattern+" "+tc.mode)
	}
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
func seedArchivedOperationFilters(t *testing.T, d *archivedb.DB) {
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

func assertArchivedOperationFilters(t *testing.T, store archivedb.Store) {
	t.Helper()
	for _, tc := range []struct{ operation, pattern string }{
		{"write", `"alpha beta"`},
		{"read", `C:\Users\x\a.txt`},
	} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "quoted-operations", Operation: tc.operation, Pattern: tc.pattern})
		require.NoError(t, err)
		assert.Len(t, page.Matches, 1, tc.pattern)
	}
	for _, mode := range []string{"substring", "regex", "literal"} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "quoted-operations", Operation: "write", Pattern: `model_reasoning_effort = "high"`, Mode: mode, Limit: 50})
		require.NoError(t, err)
		var paths []string
		for _, match := range page.Matches {
			paths = append(paths, match.FilePath)
		}
		assert.ElementsMatch(t, []string{"edit.toml", "patch.toml"}, paths, mode)
	}
	for _, mode := range []string{"substring", "regex", "literal"} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Project: "archived-operations", Operation: "write", Pattern: `setting = "enabled"`, Mode: mode, Limit: 50})
		require.NoError(t, err)
		assert.Len(t, page.Matches, 4, mode)
	}
	for _, shape := range []string{"raw", "json"} {
		for _, mode := range []string{"substring", "regex", "literal"} {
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
	}
}

// seedOperationSession records one assistant turn of tool calls after a prompt.
func seedOperationSession(t *testing.T, d *archivedb.DB, id string, assistant ...db.Message) {
	t.Helper()
	SeedSession(t, d, id, id, func(s *db.Session) {
		s.UserMessageCount = 2
		s.MessageCount = 3
		s.StartedAt = new("2024-06-15T10:00:00Z")
		s.EndedAt = new("2024-06-15T11:00:00Z")
	})
	msgs := []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "edit files"}}
	for i, m := range assistant {
		m.SessionID, m.Ordinal, m.Role, m.HasToolUse = id, i+1, "assistant", true
		msgs = append(msgs, m)
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, msgs))
}

// seedCodeModePatches records the patch event Codex writes after a code-mode
// exec script applies a patch.
func seedCodeModePatches(t *testing.T, d *archivedb.DB) {
	t.Helper()
	script := "await tools.apply_patch(`*** Begin Patch\n*** Update File: event.txt\n@@\n+shared-value event-only\n*** End Patch`)"
	exec := db.Message{ToolCalls: []db.ToolCall{{ToolName: "exec", Category: "Bash", InputJSON: script, ObservedOutcome: new("success")}}}
	event := db.Message{SourceSubtype: parser.SourceSubtypeCodexPatchEvent, ToolCalls: []db.ToolCall{{ToolName: "apply_patch", Category: "Edit", FilePath: "/work/event.txt", InputJSON: `{"path":"/work/event.txt","kind":"update","diff":"+shared-value event-only"}`, ObservedOutcome: new("success")}}}
	seedOperationSession(t, d, "code-mode-event", exec, event)
	seedOperationSession(t, d, "escaped-slash", db.Message{ToolCalls: []db.ToolCall{{ToolName: "Edit", Category: "Edit", FilePath: "esc.txt", InputJSON: `{"new_string":"\/path\/file.go"}`}}})
}

func assertCodeModePatches(t *testing.T, store archivedb.Store) {
	t.Helper()
	search := func(session, pattern string) db.ContentSearchPage {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{SessionID: session, Operation: "write", Pattern: pattern, Limit: 10})
		require.NoError(t, err)
		return page
	}
	require.Len(t, search("escaped-slash", "/path/file.go").Matches, 1)
	// The recorded patch event is the one write match, and the exec call that
	// ran the patch is not.
	recorded := search("code-mode-event", "shared-value")
	require.Len(t, recorded.Matches, 1)
	assert.Equal(t, "apply_patch", recorded.Matches[0].ToolName)
	assert.Equal(t, "/work/event.txt", recorded.Matches[0].FilePath)
}

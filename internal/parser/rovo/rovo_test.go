package rovo

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

const rovoFixtureID = "3b5c2a10-6d4e-4f7a-9b1c-2d3e4f5a6b7c"

func TestParseRovoSessionFixture(t *testing.T) {
	t.Parallel()
	path := filepath.Join("..", "testdata", "rovo", rovoFixtureID, rovoSessionFile)
	sess, msgs, err := parseRovoSession(t.Context(), path, "laptop")
	require.NoError(t, err)
	require.NotNil(t, sess)

	assert.Equal(t, "rovo:"+rovoFixtureID, sess.ID)
	assert.Equal(t, parser.AgentRovo, sess.Agent)
	assert.Equal(t, "laptop", sess.Machine)
	assert.Equal(t, "/home/dev/workspace/fetchkit", sess.Cwd)
	assert.Equal(t, "Fetch retry limit", sess.SessionName)
	assert.Equal(t, "Add a retry limit to fetchWithRetry", sess.FirstMessage)
	assert.Equal(t, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), sess.StartedAt)
	assert.Equal(t, time.Date(2026, 12, 1, 9, 1, 39, 0, time.UTC), sess.EndedAt)
	assert.Equal(t, 2, sess.UserMessageCount)
	assert.Equal(t, 410, sess.TotalOutputTokens)
	assert.Equal(t, 16400, sess.PeakContextTokens)

	type want struct {
		role     parser.RoleType
		system   bool
		content  string
		calls    []string
		results  []string
		statuses []string
	}
	wants := []want{
		{role: parser.RoleUser, content: "Add a retry limit to fetchWithRetry"},
		{role: parser.RoleUser, system: true, content: "<system-reminder>\nTodo list is empty.\n</system-reminder>"},
		{role: parser.RoleAssistant, content: "[Thinking]\nThe helper lives in src/fetch.ts.\n[/Thinking]\nI'll open the fetch helper first.\n[Read: src/fetch.ts]", calls: []string{"open_files"}},
		{role: parser.RoleUser, results: []string{"toolu_open_1"}, statuses: []string{"completed"}},
		{role: parser.RoleUser, system: true, content: "<system-reminder>\nTodo list is empty.\n</system-reminder>"},
		{role: parser.RoleAssistant, content: "[Edit: src/fetch.ts]", calls: []string{"find_and_replace_code"}},
		{role: parser.RoleUser, results: []string{"toolu_edit_1"}, statuses: []string{"errored"}},
		{role: parser.RoleAssistant, content: "[Edit: src/fetch.ts]", calls: []string{"find_and_replace_code"}},
		{role: parser.RoleUser, results: []string{"toolu_edit_2"}, statuses: []string{"completed"}},
		{role: parser.RoleAssistant, content: "fetchWithRetry now stops after three attempts."},
		{role: parser.RoleUser, content: "Also log each retry"},
		{role: parser.RoleAssistant, content: "[Bash]\n$ npm test -- fetch", calls: []string{"bash"}},
		{role: parser.RoleUser, results: []string{"toolu_bash_1"}, statuses: []string{"completed"}},
		{role: parser.RoleAssistant, content: "Each retry is now logged and the fetch tests pass."},
	}
	require.Len(t, msgs, len(wants))
	assert.Equal(t, len(wants), sess.MessageCount)
	for i, w := range wants {
		m := msgs[i]
		assert.Equal(t, i, m.Ordinal, "msgs[%d].Ordinal", i)
		assert.Equal(t, w.role, m.Role, "msgs[%d].Role", i)
		assert.Equal(t, w.system, m.IsSystem, "msgs[%d].IsSystem", i)
		assert.Equal(t, w.content, m.Content, "msgs[%d].Content", i)
		var calls, results, statuses []string
		for _, call := range m.ToolCalls {
			calls = append(calls, call.ToolName)
		}
		for _, result := range m.ToolResults {
			results = append(results, result.ToolUseID)
			statuses = append(statuses, result.Status)
		}
		assert.Equal(t, w.calls, calls, "msgs[%d] tool calls", i)
		assert.Equal(t, w.results, results, "msgs[%d] tool results", i)
		assert.Equal(t, w.statuses, statuses, "msgs[%d] tool result statuses", i)
	}

	open := msgs[2]
	assert.True(t, open.HasThinking)
	assert.True(t, open.HasToolUse)
	assert.Equal(t, "The helper lives in src/fetch.ts.", open.ThinkingText)
	assert.Equal(t, "claude-sonnet-4-5-20250929", open.Model)
	assert.Equal(t, "tool_call", open.StopReason)
	assert.Equal(t, "toolu_open_1", open.ToolCalls[0].ToolUseID)
	assert.Equal(t, "Read", open.ToolCalls[0].Category)
	assert.JSONEq(t,
		`{"input_tokens":1000,"cache_read_input_tokens":8000,"cache_creation_input_tokens":3000,"output_tokens":90}`,
		string(open.TokenUsage))
	assert.Equal(t, 12000, open.ContextTokens)
	assert.Equal(t, 90, open.OutputTokens)

	// Some providers' tool arguments arrive as a JSON-encoded string.
	edit := msgs[5].ToolCalls[0]
	assert.Equal(t, "Edit", edit.Category)
	assert.JSONEq(t, `{"file_path":"src/fetch.ts","find":"for (;;) {"}`, edit.InputJSON)
	assert.Equal(t, edit.Rendering, msgs[5].Content)

	// Validation errors and some tool results are JSON values, kept as text.
	assert.JSONEq(t,
		`[{"type":"missing","loc":["replace"],"msg":"Field required","input":{"file_path":"src/fetch.ts","find":"for (;;) {"}}]`,
		msgs[6].ToolResults[0].DecodedContent())
	assert.JSONEq(t, `{"status":"replaced","file_path":"src/fetch.ts"}`, msgs[8].ToolResults[0].DecodedContent())
	assert.Equal(t, "tool_result", msgs[8].ToolResults[0].Source)
	assert.Equal(t, "PASS src/fetch.test.ts", msgs[12].ToolResults[0].DecodedContent())
	assert.Equal(t, "stop", msgs[13].StopReason)
}

func TestParseRovoSessionShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		doc   string
		check func(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage)
	}{
		{
			// Rovo Dev releases before pydantic-ai 1.0 wrote request_tokens and
			// response_tokens, no request timestamps, and no embedded title.
			name: "legacy usage and timestamps",
			doc: `{"id":"s","timestamp":1754035200,"prompts":["Summarize the README"],"workspace_path":"/home/dev/notes",
				"message_history":[
					{"kind":"request","parts":[{"part_kind":"user-prompt","content":"Summarize the README","timestamp":"2025-08-01T08:00:05Z"}]},
					{"kind":"response","model_name":"claude-sonnet-4-20250514","timestamp":"2025-08-01T08:00:09Z",
					 "usage":{"requests":1,"request_tokens":5200,"response_tokens":310,"total_tokens":5510},
					 "parts":[{"part_kind":"text","content":"The README covers setup."}]}]}`,
			check: func(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, 2)
				assert.Empty(t, sess.SessionName)
				assert.Equal(t, time.Date(2025, 8, 1, 8, 0, 5, 0, time.UTC), msgs[0].Timestamp)
				assert.JSONEq(t, `{"input_tokens":5200,"output_tokens":310}`, string(msgs[1].TokenUsage))
				assert.Equal(t, 5200, msgs[1].ContextTokens)
				assert.Equal(t, 310, sess.TotalOutputTokens)
			},
		},
		{
			// Older Rovo Dev releases sent an iteration counter as a user-prompt
			// part after every tool return; only the prompts list marks typed text.
			name: "harness text is a system row",
			doc: `{"id":"s","timestamp":1754035200,"prompts":["List the open TODOs"],"workspace_path":"/home/dev/notes",
				"message_history":[
					{"kind":"request","parts":[{"part_kind":"user-prompt","content":"List the open TODOs"},{"part_kind":"user-prompt","content":"You have used 0 iterations."}]}]}`,
			check: func(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, 2)
				assert.False(t, msgs[0].IsSystem)
				assert.True(t, msgs[1].IsSystem)
				assert.Equal(t, 1, sess.UserMessageCount)
			},
		},
		{
			// A tool that returns an image sends it back as a user-prompt list
			// of labels and binary items.
			name: "tool image attachment",
			doc: `{"id":"s","timestamp":1796115600,"prompts":[],"workspace_path":"/home/dev/app",
				"message_history":[
					{"kind":"request","parts":[{"part_kind":"tool-return","tool_name":"open_files","tool_call_id":"t1","content":"Opened 1 image"},
					 {"part_kind":"user-prompt","content":["screenshot.png",{"kind":"binary","media_type":"image/png","data":"iVBORw0KGgo="},"spec.pdf",{"kind":"binary","media_type":"application/pdf","data":"JVBERi0="}]}]}]}`,
			check: func(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, 2)
				assert.Equal(t, []string{"t1"}, []string{msgs[0].ToolResults[0].ToolUseID})
				assert.True(t, msgs[1].IsSystem)
				assert.Equal(t, "screenshot.png\n[image]\nspec.pdf\n[attachment]", msgs[1].Content)
				assert.Equal(t, 0, sess.UserMessageCount)
			},
		},
		{
			name: "compaction and builtin tools",
			doc: `{"id":"s","timestamp":1796115600,"prompts":["Find the docs page"],"workspace_path":"/home/dev/app",
				"message_history":[
					{"kind":"response","model_name":"claude-opus-4-6","timestamp":"2026-12-01T09:10:00Z","finish_reason":"stop",
					 "usage":{"input_tokens":900,"cache_read_tokens":0,"cache_write_tokens":0,"output_tokens":20},
					 "parts":[{"part_kind":"compaction","content":"Earlier: the user asked for the docs page."},
					  {"part_kind":"builtin-tool-call","tool_name":"web_search","tool_call_id":"srv_1","args":{"query":"fetchkit docs"}},
					  {"part_kind":"builtin-tool-return","tool_name":"web_search","tool_call_id":"srv_1","content":[{"title":"fetchkit docs","url":"https://example.com/docs"}]},
					  {"part_kind":"text","content":"The docs are at example.com/docs."}]}]}`,
			check: func(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, 2)
				assert.True(t, msgs[0].IsCompactBoundary)
				assert.Equal(t, "Earlier: the user asked for the docs page.", msgs[0].Content)
				assert.Equal(t, 1, msgs[1].Ordinal)
				require.Len(t, msgs[1].ToolCalls, 1)
				assert.Equal(t, "web_search", msgs[1].ToolCalls[0].ToolName)
				require.Len(t, msgs[1].ToolResults, 1)
				assert.Equal(t, "srv_1", msgs[1].ToolResults[0].ToolUseID)
				assert.Equal(t, "[Tool: web_search]\nThe docs are at example.com/docs.", msgs[1].Content)
			},
		},
		{
			// pydantic-ai records why a tool call ended; releases before the
			// outcome field write none.
			name: "tool return outcomes",
			doc: `{"id":"s","timestamp":1796115600,"prompts":[],"workspace_path":"/home/dev/app",
				"message_history":[
					{"kind":"request","parts":[
					 {"part_kind":"tool-return","tool_name":"bash","tool_call_id":"t1","content":"exit 1","outcome":"failed"},
					 {"part_kind":"tool-return","tool_name":"delete_file","tool_call_id":"t2","content":"Denied by user","outcome":"denied"},
					 {"part_kind":"tool-return","tool_name":"expand_folder","tool_call_id":"t3","content":["src/","README.md"]},
					 {"part_kind":"tool-return","tool_name":"grep","tool_call_id":"t4","content":"","outcome":"success"}]}]}`,
			check: func(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, 1)
				results := msgs[0].ToolResults
				require.Len(t, results, 4)
				var statuses []string
				for _, result := range results {
					statuses = append(statuses, result.Status)
				}
				assert.Equal(t, []string{"errored", "denied", "", "completed"}, statuses)
				assert.JSONEq(t, `["src/","README.md"]`, results[2].DecodedContent())
				assert.Equal(t, len(`["src/","README.md"]`), results[2].ContentLength)
				assert.Empty(t, results[3].DecodedContent())
			},
		},
		{
			name: "empty history",
			doc:  `{"id":"s","timestamp":1796115600,"prompts":[],"workspace_path":"/home/dev/app","message_history":[]}`,
			check: func(t *testing.T, sess *parser.ParsedSession, msgs []parser.ParsedMessage) {
				t.Helper()
				assert.Empty(t, msgs)
				assert.Equal(t, time.Unix(1796115600, 0).UTC(), sess.StartedAt)
				assert.True(t, sess.EndedAt.IsZero())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "11111111-2222-4333-8444-555555555555", rovoSessionFile)
			testkit.WriteSourceFile(t, path, tt.doc)
			sess, msgs, err := parseRovoSession(t.Context(), path, "laptop")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, "rovo:11111111-2222-4333-8444-555555555555", sess.ID)
			tt.check(t, sess, msgs)
		})
	}
}

func TestParseRovoSessionRejectsOtherDocuments(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "11111111-2222-4333-8444-555555555555")

	notRovo := filepath.Join(dir, rovoSessionFile)
	testkit.WriteSourceFile(t, notRovo, `{"title":"not a session"}`)
	sess, msgs, err := parseRovoSession(t.Context(), notRovo, "laptop")
	require.NoError(t, err)
	assert.Nil(t, sess)
	assert.Nil(t, msgs)

	truncated := filepath.Join(dir, rovoSessionFile)
	testkit.WriteSourceFile(t, truncated, `{"message_history":[{"kind":"request"`)
	_, _, err = parseRovoSession(t.Context(), truncated, "laptop")
	assert.ErrorContains(t, err, "not valid JSON")
}

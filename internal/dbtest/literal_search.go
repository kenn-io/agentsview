package dbtest

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
)

const literalPattern = `model_reasoning_effort = "xhigh"`

// SeedLiteralSearch writes plain and encoded versions of the same assignment.
func SeedLiteralSearch(t *testing.T, d *archivedb.DB) {
	t.Helper()
	SeedSession(t, d, "literal-search", "literal-search", func(s *db.Session) { s.UserMessageCount = 1; s.MessageCount = 17 })
	wrap := func(key, text string) string {
		b, err := json.Marshal(map[string]string{key: text})
		require.NoError(t, err)
		return string(b)
	}
	inputs := []string{
		wrap("command", literalPattern),
		wrap("command", wrap("inner", literalPattern)),
		`await tools.exec_command({cmd:"echo 'model_reasoning_effort = \"xhigh\"' >> c.toml"})`,
		`{"a":"model_reasoning_effort =","b":"\"xhigh\""}`,
		`{"command":"model_reasoning_effort: \"xhigh\""}`,
		`{"command":"model_reasoning_effort = \"high\""}`,
	}
	inputs = append(inputs, `{"command":"C:\\work\\file"}`)
	messages := []db.Message{{SessionID: "literal-search", Ordinal: 0, Role: "user", Content: literalPattern}}
	for i, input := range inputs {
		messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: i + 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", InputJSON: input}}})
	}
	for i, result := range []string{literalPattern, wrap("output", literalPattern)} {
		messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: i + 9, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", ResultContent: result, ResultContentLength: len(result)}}})
	}
	for i, input := range []string{
		`{"command":"\u006dodel_reasoning_effort = \"xhigh\""}`,
		wrap("content", `{"name": "foo"}`),
	} {
		messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: 20 + i, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Write", InputJSON: input}}})
	}
	result := `{"name": "foo", "n":42}`
	messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: 30, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", ResultContent: result, ResultContentLength: len(result)}}})
	for i, input := range []string{
		`tools.exec_command({cmd:"ls", api_key:"vZ7fK2mQ9xR4pL8sN6cY3wA5"})`,
		`const api_key = "vZ7fK2mQ9xR4pL8sN6cY3wA5"; tools.apply_patch(api_key)`,
		`{"api_key":"vZ7fK2mQ9xR4pL8sN6cY3wA5"}`,
	} {
		messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: 40 + i, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", InputJSON: input}}})
	}
	eventContent := wrap("output", literalPattern)
	messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: 50, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", ToolUseID: "literal-event", ResultEvents: []db.ToolResultEvent{{ToolUseID: "literal-event", Source: "tool", Status: "completed", Content: eventContent, ContentLength: len(eventContent)}}}}})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "literal-search", messages))
	SeedSession(t, d, "literal-escaped", "literal-search", func(s *db.Session) { s.UserMessageCount = 1; s.MessageCount = 6 })
	var escaped []db.Message
	for i, input := range []string{
		`{"command":"\u0061bc"}`,
		`{"o":"{\"c\":\"\\u0061bc\"}"}`,
		`tools.exec_command({cmd:"\x61bc"})`,
		`tools.exec_command({cmd:"\u{61}bc"})`,
		`tools.exec_command({cmd:"\u0061bc"})`,
		`{"command":"no match"}`,
	} {
		escaped = append(escaped, db.Message{SessionID: "literal-escaped", Ordinal: i, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", InputJSON: input}}})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "literal-escaped", escaped))
}

// AssertLiteralSearch verifies decoded hits and unchanged substring behavior.
func AssertLiteralSearch(t *testing.T, store archivedb.Store) {
	t.Helper()
	page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{IncludeOneShot: true, RevealSecrets: true, Pattern: "abc", Mode: "literal", Sources: []string{"tool_input"}, Limit: 50})
	require.NoError(t, err)
	var escapedOrdinals []int
	for _, match := range page.Matches {
		if match.SessionID == "literal-escaped" {
			escapedOrdinals = append(escapedOrdinals, match.Ordinal)
		}
	}
	assert.ElementsMatch(t, []int{0, 1, 2, 3, 4}, escapedOrdinals)
	for _, tc := range []struct {
		mode    string
		sources []string
		count   int
	}{
		{"substring", []string{"tool_input", "tool_result"}, 1},
	} {
		t.Run(tc.mode+"/"+tc.sources[0], func(t *testing.T) {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{IncludeOneShot: true, RevealSecrets: true, Pattern: literalPattern, Mode: tc.mode, Sources: tc.sources, SessionID: "literal-search", Limit: 50})
			require.NoError(t, err)
			require.Len(t, page.Matches, tc.count)

			for _, m := range page.Matches {
				assert.Contains(t, m.Snippet, literalPattern)
			}
		})
	}
	page, err = store.SearchContent(t.Context(), db.ContentSearchFilter{IncludeOneShot: true, Pattern: `C:\\work\\file`, Mode: "literal", Sources: []string{"tool_input"}, Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
	for _, tc := range []struct {
		pattern  string
		ordinals []int
		messages bool
	}{
		{literalPattern, []int{1, 2, 3, 9, 10, 20, 50}, false},
		{literalPattern, []int{0, 1, 2, 3, 9, 10, 20, 50}, true},
		{`"name": "foo"`, []int{21, 30}, false},
		{`C:\work\file`, []int{7}, false},
	} {
		sources := []string{"tool_input", "tool_result"}
		if tc.messages {
			sources = append(sources, "messages")
		}
		for _, session := range []string{"literal-search", ""} {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{IncludeOneShot: true, RevealSecrets: true, Pattern: tc.pattern, Mode: "literal", Sources: sources, SessionID: session, Limit: 50})
			require.NoError(t, err)
			var ordinals []int
			for _, m := range page.Matches {
				ordinals = append(ordinals, m.Ordinal)
				assert.Contains(t, m.Snippet, tc.pattern)
			}
			assert.ElementsMatch(t, tc.ordinals, ordinals)
		}
	}
}

// AssertLiteralSnippets checks decoded text with default secret redaction.
func AssertLiteralSnippets(t *testing.T, store archivedb.Store) {
	t.Helper()
	assertLiteralSecretSnippets(t, store)
	page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{IncludeOneShot: true, Pattern: literalPattern, Mode: "literal", SessionID: "literal-search", Sources: []string{"tool_input", "tool_result"}, Limit: 50})
	require.NoError(t, err)
	require.Len(t, page.Matches, 7)
	for _, match := range page.Matches {
		assert.Contains(t, match.Snippet, literalPattern)
	}
}

func assertLiteralSecretSnippets(t *testing.T, store archivedb.Store) {
	t.Helper()
	for _, mode := range []string{"literal", "substring"} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{IncludeOneShot: true, Pattern: "vZ7fK2mQ", Mode: mode, SessionID: "literal-search", Sources: []string{"tool_input"}, Limit: 50})
		require.NoError(t, err)
		require.Len(t, page.Matches, 3)
		var ordinals []int
		for _, m := range page.Matches {
			ordinals = append(ordinals, m.Ordinal)
		}
		assert.ElementsMatch(t, []int{40, 41, 42}, ordinals)
		for _, m := range page.Matches {
			if mode == "substring" && m.Ordinal == 42 {
				continue
			}
			assert.NotContains(t, m.Snippet, "vZ7fK2mQ9xR4pL8sN6cY3wA5")
			if m.Ordinal >= 40 {
				assert.Contains(t, m.Snippet, "api_key")
			}
		}
	}
}

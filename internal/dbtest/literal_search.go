package dbtest

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

const literalPattern = `model_reasoning_effort = "xhigh"`

// SeedLiteralSearch writes plain and encoded versions of the same assignment.
func SeedLiteralSearch(t *testing.T, d *db.DB) {
	t.Helper()
	SeedSession(t, d, "literal-search", "literal-search", func(s *db.Session) { s.UserMessageCount = 2; s.MessageCount = 8 })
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
		`{"command":"echo hello"}`,
	}
	inputs = append(inputs,
		`tools.exec_command({cmd:"echo \"hello\""})`,
		`tools.exec_command({cmd:"export SECRET=\"vZ7fK2mQ9xR4pL8sN6cY3wA5\""})`,
		"tools.exec_command({cmd:\"foo\\\nbar\"})",
	)
	messages := []db.Message{{SessionID: "literal-search", Ordinal: 0, Role: "user", Content: literalPattern}}
	for i, input := range inputs {
		messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: i + 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", InputJSON: input}}})
	}
	for i, result := range []string{literalPattern, wrap("output", literalPattern)} {
		messages = append(messages, db.Message{SessionID: "literal-search", Ordinal: i + 9, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "exec", ResultContent: result, ResultContentLength: len(result)}}})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "literal-search", messages))
}

// AssertLiteralSearch verifies decoded hits and unchanged substring behavior.
func AssertLiteralSearch(t *testing.T, store db.Store) {
	t.Helper()
	for _, tc := range []struct {
		mode    string
		sources []string
		count   int
	}{
		{"literal", []string{"tool_input", "tool_result"}, 5},
		{"literal", []string{"messages", "tool_input", "tool_result"}, 6},
		{"substring", []string{"tool_input", "tool_result"}, 1},
	} {
		t.Run(tc.mode+"/"+tc.sources[0], func(t *testing.T) {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: literalPattern, Mode: tc.mode, Sources: tc.sources, SessionID: "literal-search", Limit: 50})
			require.NoError(t, err)
			require.Len(t, page.Matches, tc.count)
			if tc.mode == "literal" && tc.count == 5 {
				ordinals := []int{}
				for _, m := range page.Matches {
					ordinals = append(ordinals, m.Ordinal)
				}
				assert.ElementsMatch(t, []int{1, 2, 3, 9, 10}, ordinals)
			}
			for _, m := range page.Matches {
				assert.Contains(t, m.Snippet, literalPattern)
			}
		})
	}
	page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "command", Mode: "literal", Sources: []string{"tool_input"}, SessionID: "literal-search", Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
}

// AssertLiteralSnippets checks decoded code-mode text before redaction.
func AssertLiteralSnippets(t *testing.T, store db.Store) {
	t.Helper()
	for _, tc := range []struct {
		pattern string
		count   int
	}{
		{`echo "hello"`, 1},
		{"export SECRET=", 1},
		{"foobar", 0},
	} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: tc.pattern, Mode: "literal", SessionID: "literal-search", Sources: []string{"tool_input"}, Limit: 50})
		require.NoError(t, err)
		require.Len(t, page.Matches, tc.count)
		for _, m := range page.Matches {
			assert.Contains(t, m.Snippet, tc.pattern)
			assert.NotContains(t, m.Snippet, "vZ7fK2mQ9xR4pL8sN6cY3wA5")
		}
	}
}

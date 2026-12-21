package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLiteralPlainSourcesPrefilter(t *testing.T) {
	d := testDB(t)
	seedSearchSession(t, d, "literal-scope", "synthetic", [][2]string{{"user", "needle"}, {"assistant", "unrelated"}})
	_, err := d.getWriter().Exec(t.Context(), `UPDATE messages SET thinking_text = content WHERE session_id = 'literal-scope'`)
	require.NoError(t, err)
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	defer snapshot.Close()
	for _, source := range []string{"messages", "thinking"} {
		t.Run(source, func(t *testing.T) {
			f := ContentSearchFilter{Mode: "literal", Pattern: "needle", Sources: []string{source}, SessionID: "literal-scope", Limit: 10}
			scope, args := sessionScopeSubquery(f)
			rows, err := regexCandidateRows(t.Context(), snapshot.tx, f, nil, scope, args, substringCandidateFilters{})
			require.NoError(t, err)
			defer rows.Close()
			count := 0
			for rows.Next() {
				count++
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, 1, count, "plain text candidates must exclude bodies without the literal pattern")
		})
	}
}

// Keep escaped matches eligible while rejecting tool bodies whose stored text
// cannot decode to the pattern. Count candidates rather than timing a unit test.
func TestLiteralToolSourcesPrefilter(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "literal-tools", "synthetic", func(s *Session) { s.UserMessageCount = 2; s.Agent = "claude" })
	bodies := []string{
		`{"command":"needle"}`,
		`{"command":"\u006eeedle"}`,
		`tools.exec_command({cmd:"needle"})`,
		`{"command":"unrelated output"}`,
	}
	var messages []Message
	for i, body := range bodies {
		messages = append(messages, Message{SessionID: "literal-tools", Ordinal: i, Role: "assistant", Content: "running", HasToolUse: true, ToolCalls: []ToolCall{{ToolName: "exec", InputJSON: body, ResultContent: body, ResultContentLength: len(body)}}})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "literal-tools", messages))
	for _, source := range []string{"tool_input", "tool_result"} {
		t.Run(source, func(t *testing.T) {
			f := ContentSearchFilter{Mode: "literal", Pattern: "needle", Sources: []string{source}, SessionID: "literal-tools", Limit: 10}
			page, err := d.SearchContent(t.Context(), f)
			require.NoError(t, err)
			// Code-mode syntax is decoded only for tool input.
			require.Len(t, page.Matches, 3)
			snapshot, err := d.BeginMessageSnapshot(t.Context())
			require.NoError(t, err)
			defer snapshot.Close()
			scope, args := sessionScopeSubquery(f)
			rows, err := regexCandidateRows(t.Context(), snapshot.tx, f, nil, scope, args, substringCandidateFilters{})
			require.NoError(t, err)
			defer rows.Close()
			count := 0
			for rows.Next() {
				count++
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, 3, count, "exclude unrelated unescaped tool bodies before decoding, preserving Unicode escapes and code-mode matches")
		})
	}
}

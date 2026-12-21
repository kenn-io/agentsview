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
		"tools.exec_command({cmd:`needle\r\nnext`})",
	}
	var messages []Message
	for i, body := range bodies {
		messages = append(messages, Message{SessionID: "literal-tools", Ordinal: i, Role: "assistant", Content: "running", HasToolUse: true, ToolCalls: []ToolCall{{ToolName: "exec", InputJSON: body, ResultContent: body, ResultContentLength: len(body)}}})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "literal-tools", messages))
	t.Run("normalized line endings", func(t *testing.T) {
		for _, source := range []string{"tool_input", "tool_result"} {
			page, err := d.SearchContent(t.Context(), ContentSearchFilter{Mode: "literal", Pattern: "needle\nnext", Sources: []string{source}, SessionID: "literal-tools", Limit: 10})
			require.NoError(t, err)
			if source == "tool_input" {
				require.Len(t, page.Matches, 1)
				assert.Equal(t, 4, page.Matches[0].Ordinal)
			} else {
				assert.Empty(t, page.Matches)
			}
		}
	})
	for _, source := range []string{"tool_input", "tool_result"} {
		t.Run(source, func(t *testing.T) {
			f := ContentSearchFilter{Mode: "literal", Pattern: "needle", Sources: []string{source}, SessionID: "literal-tools", Limit: 10}
			page, err := d.SearchContent(t.Context(), f)
			require.NoError(t, err)
			// Code-mode syntax is decoded only for tool input.
			require.Len(t, page.Matches, 4)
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
			assert.Equal(t, 4, count, "exclude unrelated unescaped tool bodies before decoding, preserving Unicode escapes and code-mode matches")
		})
	}
}

func TestLiteralToolInvalidUTF8(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "invalid-tool", "synthetic", func(s *Session) { s.UserMessageCount = 1; s.Agent = "claude" })
	body := "{\"output\":\"bad" + string([]byte{0xff}) + "text\"}"
	_, _, _, matched := LiteralSpan(1, body, "bad�text")
	require.True(t, matched)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "invalid-tool", []Message{{SessionID: "invalid-tool", Ordinal: 0, Role: "assistant", HasToolUse: true, ToolCalls: []ToolCall{{ToolName: "exec", InputJSON: body, ResultContent: body, ResultContentLength: len(body), ToolUseID: "invalid-event", ResultEvents: []ToolResultEvent{{ToolUseID: "invalid-event", Source: "tool", Status: "completed", Content: body, ContentLength: len(body)}}}}}}))
	// Inject malformed stored text directly because ingestion sanitizes it.
	_, err := d.getWriter().Exec(t.Context(), "UPDATE tool_calls SET input_json = ?, result_content = ? WHERE session_id = 'invalid-tool'", body, body)
	require.NoError(t, err)
	_, err = d.getWriter().Exec(t.Context(), "UPDATE tool_result_events SET content = ? WHERE session_id = 'invalid-tool'", body)
	require.NoError(t, err)

	for _, source := range []string{"tool_input", "tool_result"} {
		page, err := d.SearchContent(t.Context(), ContentSearchFilter{IncludeOneShot: true, Mode: "literal", Pattern: "bad�text", SessionID: "invalid-tool", Sources: []string{source}, Limit: 10})
		require.NoError(t, err)
		require.NotEmpty(t, page.Matches, source)
	}
}

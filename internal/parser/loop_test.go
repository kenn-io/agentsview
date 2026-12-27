package parser

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestClaudeEntriesThatLoopParseInFileOrder(t *testing.T) {
	t.Parallel()
	line := func(uuid, parent, role, text string) string {
		b := testjsonl.NewSessionBuilder()
		if role == "user" {
			b.AddClaudeUserWithUUID(tsEarly, text, uuid, parent)
		} else {
			b.AddClaudeAssistantWithUUID(tsEarly, text, uuid, parent)
		}
		return b.String()
	}
	for _, tt := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"repeated root", []string{line("a", "", "user", "one"), line("a", "a", "assistant", "two")}, []string{"one", "two"}},
		{"longer loop with a fork", []string{
			line("a", "", "user", "one"), line("b", "a", "assistant", "two"),
			line("c", "a", "user", "three"), line("a", "b", "assistant", "four"),
		}, []string{"one", "two", "three", "four"}},
		{"entries that name each other", []string{
			line("a", "", "user", "one"), line("b", "c", "user", "two"), line("c", "b", "user", "three"),
		}, []string{"one", "two", "three"}},
		{"repeated line without a loop", []string{
			line("a", "", "user", "one"), line("b", "a", "assistant", "two"), line("b", "a", "assistant", "two"), line("c", "b", "user", "three"),
		}, []string{"one", "two", "three"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			results := parseTestContent(t, "session.jsonl", strings.Join(tt.lines, "\n"), 1)
			var got []string
			for _, m := range results[0].Messages {
				got = append(got, m.Content)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClaudeDoubledLinesStayInOneSession(t *testing.T) {
	t.Parallel()
	b := testjsonl.NewSessionBuilder().AddClaudeUserWithUUID(tsEarly, "root", "r", "")
	parent := "r"
	for i := range 6 {
		id := fmt.Sprintf("u%d", i)
		b.AddClaudeUserWithUUID(tsEarlyS1, id, id, parent).
			AddClaudeUserWithUUID(tsEarlyS1, id, id, parent)
		parent = id
	}
	results := parseTestContent(t, "s.jsonl", b.String(), 1)
	require.Len(t, results[0].Messages, 7)
	assert.Equal(t, "u5", results[0].Messages[6].Content)
}

func TestClaudeForkKeepsDifferentRepliesWithSameUUID(t *testing.T) {
	t.Parallel()
	b := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID(tsEarly, "root", "r", "").
		AddClaudeAssistantWithUUID(tsEarlyS1, "first", "x", "r").
		AddClaudeAssistantWithUUID(tsEarlyS1, "second", "x", "r")
	parent := "x"
	for _, id := range []string{"a", "b", "c", "d"} {
		b.AddClaudeUserWithUUID(tsEarlyS5, id, id, parent)
		parent = id
	}
	results := parseTestContent(t, "s.jsonl", b.String(), 2)
	require.Len(t, results[0].Messages, 6)
	require.Len(t, results[1].Messages, 5)
	assert.Equal(t, "first", results[0].Messages[1].Content)
	assert.Equal(t, "second", results[1].Messages[0].Content)
}

func TestClaudeRepeatedForkKeepsLastParent(t *testing.T) {
	t.Parallel()
	b := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID(tsEarly, "root", "r", "").
		AddClaudeAssistantWithUUID(tsEarlyS1, "reply", "x", "r").
		AddClaudeAssistantWithUUID(tsEarlyS1, "other", "y", "r").
		AddClaudeAssistantWithUUID(tsEarlyS1, "reply", "x", "r")
	parent := "x"
	for i := range 5 {
		uuid := fmt.Sprintf("u%d", i)
		b.AddClaudeUserWithUUID(tsEarlyS5, uuid, uuid, parent)
		parent = uuid
	}
	b.AddClaudeUserWithUUID(tsEarlyS5, "fork", "f", "x")
	results := parseTestContent(t, "s.jsonl", b.String(), 4)
	var parents []string
	for _, result := range results {
		if result.Session.ID == "s-f" {
			parents = append(parents, result.Session.ParentSessionID)
		}
	}
	assert.Equal(t, []string{"s"}, parents)
}

func TestValidJSONTextRefusesExcessiveNesting(t *testing.T) {
	t.Parallel()
	assert.True(t, validJSONText(`{"a":[1,"["]}`))
	assert.False(t, validJSONText(`{"a":`))
	n := nestingCheckBytes
	assert.False(t, validJSONText(strings.Repeat("[", n)+strings.Repeat("]", n)))
}

func TestPiebaldRepeatedIDKeepsRowOrder(t *testing.T) {
	t.Parallel()
	parent := func(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: true} }
	rows := []piebaldMessageRow{{id: 1}, {id: 2, parentMessageID: parent(1)}, {id: 1, parentMessageID: parent(2)}}
	branches := splitPiebaldBranches(rows)
	require.Len(t, branches, 1)
	assert.Equal(t, rows, branches[0].rows)
}

func TestLineReaderSkipsExcessiveNesting(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat(" ", nestingCheckBytes)
	nested := func(n int) string { return pad + strings.Repeat("[", n) + strings.Repeat("]", n) }
	text := pad + `"` + strings.Repeat(`[{\"`, maxJSONNesting) + `"`
	lr := newLineReader(strings.NewReader(strings.Join([]string{nested(maxJSONNesting + 1), nested(maxJSONNesting), text, "{}"}, "\n")), maxLineSize)
	defer releaseLineReader(lr)
	var got []int
	for {
		line, ok := lr.next()
		if !ok {
			break
		}
		got = append(got, len(line))
	}
	require.NoError(t, lr.Err())
	assert.Equal(t, []int{len(nested(maxJSONNesting)), len(text), 2}, got)
	assert.Equal(t, 1, lr.SkippedLines())
}

func TestCodexDeepArguments(t *testing.T) {
	t.Parallel()
	n := nestingCheckBytes/2 + 1
	args := strings.Repeat("[", n) + strings.Repeat("]", n)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("deep", "/tmp", "user", tsEarly),
		testjsonl.CodexMsgJSON("user", "before", tsEarlyS1),
		testjsonl.CodexFunctionCallFieldsJSON("exec_command", args, nil, tsEarlyS5),
		testjsonl.CodexMsgJSON("user", "after", tsEarlyS5),
	)
	_, msgs := runCodexParserTest(t, "deep.jsonl", content, false)
	require.Len(t, msgs, 3)
	assert.Contains(t, msgs[1].Content, "$ [[[[")
	require.Len(t, msgs[1].ToolCalls, 1)
	_, ok := toolUseBlock("exec_command", msgs[1].ToolCalls[0].InputJSON)
	assert.False(t, ok)
	assert.Equal(t, "after", msgs[2].Content)
}

func TestDeepJSONInsideStrings(t *testing.T) {
	t.Parallel()
	n := nestingCheckBytes/2 + 1
	deep := strings.Repeat("[", n) + strings.Repeat("]", n)
	quoted := `"` + deep + `"`
	t.Run("Muse", func(t *testing.T) {
		t.Parallel()
		path := createTestFile(t, "session.jsonl", `{"retained_frame":{},"children":[{"record_json":`+quoted+`}]}`)
		log, err := readMuseLog(t.Context(), path, 0)
		require.NoError(t, err)
		assert.Equal(t, 1, log.malformedLines)
		call, _ := museToolCall(gjson.Parse(`{"name":"search","args":` + quoted + `}`))
		assert.Equal(t, quoted, call.InputJSON)
	})
	t.Run("Kimi", func(t *testing.T) {
		t.Parallel()
		path := writeKimiWireJSONL(t, "project", "session", []string{
			`{"type":"turn.prompt","input":[{"type":"text","text":"start"}]}`,
			`{"type":"context.append_loop_event","event":{"type":"tool.call","name":"Glob","toolCallId":"c1","args":` + quoted + `}}`,
		})
		_, msgs, err := parseKimiSessionForTest(t, path, "project", "local")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, quoted, msgs[1].ToolCalls[0].InputJSON)
	})
	t.Run("Grok", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, grokSubagentIDFromResult(deep))
	})
}

func TestTauRejectsDeepAncestor(t *testing.T) {
	t.Parallel()
	lines := tauBaseEntries()
	deep := strings.Repeat("[", maxJSONNesting) + strings.Repeat(" ", nestingCheckBytes) + strings.Repeat("]", maxJSONNesting)
	lines[3] = strings.Replace(lines[3], `"a.txt"`, deep, 1)
	lines = append(lines, `{"type":"leaf","entry_id":"tr1"}`)
	_, path := writeTauTestSource(t, "test.jsonl", tauLines(lines...))
	_, _, err := parseTauSession(t.Context(), path, "local", nil)
	require.Error(t, err)
}

func TestDeepTranscriptLines(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("[", nestingCheckBytes+1)
	t.Run("Codex metadata", func(t *testing.T) {
		t.Parallel()
		content := testjsonl.JoinJSONL(deep, testjsonl.CodexForkedSessionMetaJSON("child", "parent", "/tmp", "codex_exec", tsEarly))
		path := createTestFile(t, "child.jsonl", content)
		parent, ok := CodexReplayParentID(path)
		require.True(t, ok)
		assert.Equal(t, "parent", parent)
		assert.True(t, IsCodexExecSessionFile(path))
		titles, err := ParseCodexSessionIndexTitles(strings.NewReader(deep + "\n" + `{"id":"child","thread_name":"title"}`))
		require.NoError(t, err)
		assert.Equal(t, "title", titles["child"])
	})
	t.Run("Gemini", func(t *testing.T) {
		t.Parallel()
		content := testjsonl.JoinJSONL(deep, `{"sessionId":"test"}`, `{"type":"user","content":"before"}`, deep, `{"type":"user","content":"after"}`)
		assert.Equal(t, "test", GeminiSessionID([]byte(content)))
		path := createTestFile(t, "test.jsonl", content)
		session, msgs, err := (&geminiProvider{}).parseSession(path, "proj", "local")
		require.NoError(t, err)
		assert.Equal(t, 2, session.MalformedLines)
		require.Len(t, msgs, 2)
		assert.Equal(t, "after", msgs[1].Content)
	})
	t.Run("Cursor", func(t *testing.T) {
		t.Parallel()
		content := testjsonl.JoinJSONL(deep, `{"role":"user","message":{"content":"before"}}`, deep, `{"role":"user","message":{"content":"after"}}`)
		session, msgs := parseCursorTestFile(t, createTestFile(t, "test.jsonl", content))
		require.NotNil(t, session)
		assert.Equal(t, 2, session.MalformedLines)
		require.Len(t, msgs, 2)
		assert.Equal(t, "after", msgs[1].Content)
	})
	t.Run("Antigravity", func(t *testing.T) {
		t.Parallel()
		content := testjsonl.JoinJSONL(`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"before"}`, deep, `{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"after"}`)
		path := createTestFile(t, "test.jsonl", content)
		session, msgs, err := parseAntigravityBrainTranscriptSession(path, "test", "proj", "local")
		require.NoError(t, err)
		assert.Equal(t, 1, session.MalformedLines)
		require.Len(t, msgs, 2)
		assert.Equal(t, "after", msgs[1].Content)
	})
}

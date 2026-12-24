package parser

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const typedCorpus = "testdata/data-version-corpus/"

func firstRecordEnd(t *testing.T, path string) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return int64(bytes.IndexByte(data, '\n') + 1)
}

func TestTypedPrompt(t *testing.T) {
	check := func(t *testing.T, s *ParsedSession, err error) {
		t.Helper()
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, 1, s.UserMessageCount)
		assert.Equal(t, "review @notes.txt", s.FirstMessage)
	}
	t.Run("Claude", func(t *testing.T) {
		path := typedCorpus + "claude/project/typed.jsonl"
		r, err := parseClaudeSession(path, "project", "local")
		require.NoError(t, err)
		require.Len(t, r, 1)
		check(t, &r[0].Session, err)
		m, _, _, err := callParseClaudeSessionFrom(path, firstRecordEnd(t, path), 1, "0")
		require.NoError(t, err)
		require.Len(t, m, 1)
		assert.False(t, m[0].IsSystem)
		assert.Equal(t, RoleTool, m[0].Role)
		assert.Zero(t, claudeProviderUserMessageCount(m))
		assert.Equal(t, "<bash-stdout>clean</bash-stdout><bash-stderr>warning</bash-stderr>", m[0].Content)
		assert.Equal(t, SourceSubtypeToolResult, m[0].SourceSubtype)
	})
	t.Run("Codex", func(t *testing.T) {
		path := typedCorpus + "codex/2026/09/02/rollout-2026-09-02T10-02-00-12345678-1234-4234-8234-12345678beef.jsonl"
		s, m, err := parseCodexTestSession(t, path, "local", true)
		require.NoError(t, err)
		assert.Equal(t, 2, s.UserMessageCount)
		assert.Equal(t, "!git status", s.FirstMessage)
		require.Len(t, m, 4)
		assert.True(t, m[0].IsSystem)
		assert.Equal(t, "!git status", m[1].Content)
		assert.Equal(t, SourceSubtypeLocalCommand, m[1].SourceSubtype)
		assert.False(t, m[2].IsSystem)
		assert.Equal(t, RoleTool, m[2].Role)
		assert.Contains(t, m[2].Content, "clean")
		assert.Equal(t, SourceSubtypeToolResult, m[2].SourceSubtype)
		m, _, _, err = parseCodexTestSessionFrom(t, path, firstRecordEnd(t, path), 0, true)
		require.NoError(t, err)
		require.Len(t, m, 4)
		assert.Equal(t, 2, codexProviderUserMessageCount(m))
		assert.Equal(t, SourceSubtypeToolResult, m[2].SourceSubtype)
	})
	t.Run("Copilot", func(t *testing.T) {
		path := typedCorpus + "vscode-copilot/workspaceStorage/workspace-hash/chatSessions/typed.json"
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		s, m, err := parseVSCodeCopilotData(data, path, "project", "local", AgentVSCodeCopilot)
		check(t, s, err)
		assert.True(t, m[0].IsSystem)
	})
	for _, agent := range []string{"Gemini", "Qwen", "OpenCode"} {
		t.Run(agent, func(t *testing.T) {
			var s *ParsedSession
			var m []ParsedMessage
			var err error
			switch agent {
			case "Gemini":
				s, m, err = (&geminiProvider{}).parseSession(typedCorpus+"gemini/tmp/project/chats/session-2026-06-19T12-01-typed.json", "project", "local")
			case "Qwen":
				s, m, err = parseQwenSession(t.Context(), typedCorpus+"qwen/project/chats/session-typed.jsonl", "project", "local")
			case "OpenCode":
				s, m, err = parseOpenCodeDBSession(typedCorpus+"opencode/opencode-typed.db", "ses_files", "local")
			}
			check(t, s, err)
			require.GreaterOrEqual(t, len(m), 2)
			assert.Equal(t, "review @notes.txt", m[len(m)-2].Content)
			assert.Equal(t, RoleTool, m[len(m)-1].Role)
			assert.Equal(t, SourceSubtypeToolResult, m[len(m)-1].SourceSubtype)
			if agent != "OpenCode" {
				assert.True(t, m[0].IsSystem)
				want := "file contents"
				if agent == "Gemini" {
					want = "--- Content from referenced files ---\n\n" + want
				}
				assert.Equal(t, want, m[len(m)-1].Content)
			} else {
				assert.Equal(t, "[Attachment: notes.txt]\nnotes", m[1].Content)
				assert.Equal(t, m[0].SourceUUID+":attached", m[1].SourceUUID)
			}
		})
	}
	t.Run("Qwen failed mention", func(t *testing.T) {
		path := t.TempDir() + "/session.jsonl"
		require.NoError(t, os.WriteFile(path, []byte(`{"type":"system","subtype":"at_command","systemPayload":{"status":"error","userText":"review @missing"}}
{"type":"user","message":{"role":"user","parts":[{"text":"ordinary"},{"text":"prompt"}]}}
`), 0o600))
		s, m, err := parseQwenSession(t.Context(), path, "project", "local")
		require.NoError(t, err)
		require.Len(t, m, 1)
		assert.Equal(t, "ordinary prompt", s.FirstMessage)
	})
	t.Run("Claude literal closing tag", func(t *testing.T) {
		for _, suffix := range []string{"", "<bash-stderr>warning</bash-stderr>"} {
			m := ParsedMessage{Role: RoleUser, Content: "<bash-stdout></bash-stdout></bash-stdout>" + suffix}
			classifyClaudeUserText(&m, m.Content)
			assert.Equal(t, RoleTool, m.Role)
		}
	})
	t.Run("quoted shell markers", func(t *testing.T) {
		for _, tag := range []string{"session_context", "hook_context"} {
			rows := parseGeminiMessage(gjson.Parse(`{"type":"user","content":"<`+tag+`> means what?"}`), 0)
			require.Len(t, rows, 1)
			assert.False(t, rows[0].IsSystem)
		}
		for _, tag := range []string{"bash-stdout", "bash-stderr"} {
			m := ParsedMessage{Role: RoleUser, Content: "<" + tag + "> means what?"}
			classifyClaudeUserText(&m, m.Content)
			assert.True(t, isRealClaudeUserMessage(m))
		}
		path := t.TempDir() + "/rollout.jsonl"
		require.NoError(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"quote"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<user_action> means what?"}]}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<user_shell_command><command>ls</command> means what?"}]}}
`), 0o600))
		s, m, err := parseCodexTestSession(t, path, "local", true)
		require.NoError(t, err)
		assert.Equal(t, 2, s.UserMessageCount)
		require.Len(t, m, 2)
		assert.Equal(t, "<user_action> means what?", s.FirstMessage)
	})
}

func TestGeminiCommandExpansion(t *testing.T) {
	rows := parseGeminiMessage(gjson.Parse(`{"type":"user","displayContent":"/init","content":[{"text":"Initialize the project"}]}`), 0)
	require.Len(t, rows, 1)
	assert.Equal(t, "Initialize the project", rows[0].Content)
}

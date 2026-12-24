package qwen

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestQwenCompaction(t *testing.T) {
	const root = "../testdata/data-version-corpus/"
	sess, msgs, err := parseQwenTestSession(t, root+"qwen/project/chats/session-compact.jsonl", "project", "local")
	parsertest.CheckCompaction(t, sess, msgs, err, "qwen:compact", "Reviewed the route planner.")
}

func TestQwenTypedPrompt(t *testing.T) {
	s, m, err := parseQwenSession(t.Context(), testkit.CorpusDir+"qwen/project/chats/session-typed.jsonl", "project", "local")
	parsertest.CheckTypedPrompt(t, s, err)
	require.GreaterOrEqual(t, len(m), 2)
	assert.Equal(t, "review @notes.txt", m[len(m)-2].Content)
	assert.Equal(t, parser.RoleTool, m[len(m)-1].Role)
	assert.Equal(t, parser.SourceSubtypeToolResult, m[len(m)-1].SourceSubtype)
	assert.True(t, m[0].IsSystem)
	assert.Equal(t, "file contents", m[len(m)-1].Content)
}

func TestQwenFailedMention(t *testing.T) {
	path := t.TempDir() + "/session.jsonl"
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"system","subtype":"at_command","systemPayload":{"status":"error","userText":"review @missing"}}
{"type":"user","message":{"role":"user","parts":[{"text":"ordinary"},{"text":"prompt"}]}}
`), 0o600))
	s, m, err := parseQwenSession(t.Context(), path, "project", "local")
	require.NoError(t, err)
	require.Len(t, m, 1)
	assert.Equal(t, "ordinary prompt", s.FirstMessage)
}

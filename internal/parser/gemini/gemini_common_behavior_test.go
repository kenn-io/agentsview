package gemini

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestGeminiChangedPathRelevance(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "antigravity-cli")
	ide := filepath.Join(root, "antigravity")
	inner := filepath.Join(cli, "another-gemini-home")
	cliConv := filepath.Join(cli, "conversations")
	ideConv := filepath.Join(ide, "conversations")
	chat := filepath.Join("tmp", "project", "chats", "session-fixture.json")
	summaries := filepath.Join(ide, parser.AntigravitySummariesDBName)
	const (
		nonData = parser.ChangedPathNonData
		unknown = parser.ChangedPathUnclassified
	)
	for _, tc := range []struct {
		name  string
		agent parser.AgentType
		roots []string
		path  string
		want  parser.ChangedPathRelevance
	}{
		{
			"gemini_nested_cli_shm", parser.AgentGemini,
			[]string{root},
			filepath.Join(cliConv, "session.db-shm"), nonData,
		},
		{
			"gemini_nested_cli_db", parser.AgentGemini,
			[]string{root},
			filepath.Join(cliConv, "session.db"), nonData,
		},
		{
			"gemini_nested_ide_wal", parser.AgentGemini,
			[]string{root},
			filepath.Join(ideConv, "session.db-wal"), nonData,
		},
		{"gemini_nested_ide_titles", parser.AgentGemini, []string{root}, summaries, nonData},
		{"gemini_session", parser.AgentGemini, []string{root}, filepath.Join(root, chat), unknown},
		{"gemini_tmp_dir", parser.AgentGemini, []string{root}, filepath.Join(root, "tmp"), unknown},
		{
			"gemini_projects", parser.AgentGemini,
			[]string{root},
			filepath.Join(root, "projects.json"), unknown,
		},
		{
			"gemini_trusted_folders", parser.AgentGemini,
			[]string{root},
			filepath.Join(root, "trustedFolders.json"), unknown,
		},
		{
			"gemini_explicit_inner_root", parser.AgentGemini,
			[]string{root, inner},
			filepath.Join(inner, chat), unknown,
		},
		{
			"gemini_outside_roots", parser.AgentGemini,
			[]string{cli},
			filepath.Join(ide, "session.db-shm"), unknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, ok := newTestProvider(tc.agent, parser.ProviderConfig{Roots: tc.roots})
			require.True(t, ok)
			parsertest.CheckChangedPathRelevance(t, provider, tc.path, tc.want)
		})
	}
}

func TestGeminiTypedPromptWithAttachment(t *testing.T) {
	s, m, err := (&geminiProvider{}).parseSession(testkit.CorpusDir+"gemini/tmp/project/chats/session-2026-06-19T12-01-typed.json", "project", "local")
	parsertest.CheckTypedPrompt(t, s, err)
	require.GreaterOrEqual(t, len(m), 2)
	assert.Equal(t, "review @notes.txt", m[len(m)-2].Content)
	assert.Equal(t, parser.RoleTool, m[len(m)-1].Role)
	assert.Equal(t, parser.SourceSubtypeToolResult, m[len(m)-1].SourceSubtype)
	assert.True(t, m[0].IsSystem)
	assert.Equal(t, "--- Content from referenced files ---\n\nfile contents", m[len(m)-1].Content)
}

func TestGeminiQuotedContextMarkers(t *testing.T) {
	for _, tag := range []string{"session_context", "hook_context"} {
		rows := parseGeminiMessage(gjson.Parse(`{"type":"user","content":"<`+tag+`> means what?"}`), 0)
		require.Len(t, rows, 1)
		assert.False(t, rows[0].IsSystem)
	}
}

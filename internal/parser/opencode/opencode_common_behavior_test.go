package opencode

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestInferOpenCodeSkillNameValidatesReadToolPaths(t *testing.T) {
	parsertest.CheckSkillReadPaths(t, func(ctx context.Context, input string) string {
		return inferOpenCodeSkillName(ctx, "read", input, "/work")
	})
}

func TestOpenCodePatchEditPaths(t *testing.T) {
	part := openCodePartRow{data: `{"type":"tool","tool":"apply_patch","callID":"id","state":{"status":"completed","time":{"start":1000,"end":2000},"input":` + strings.Replace(parsertest.PatchInput, "input", "patchText", 1) + `}}`}
	message, _, err := buildOpenCodeMessage(t.Context(), 0, "msg", parser.RoleAssistant, 1000, []openCodePartRow{part}, "")
	require.NoError(t, err)
	parsertest.CheckPatchCalls(t, message)
}

func TestOpenCodeStorageProjectRootMemoRoute(t *testing.T) {
	root, cwd := parsertest.ProjectRootMemoProviderFixture(t)
	sessionPath := filepath.Join(
		root, "storage", "session", "global", "session.json",
	)
	opencodefixture.WriteStorageFile(t, sessionPath, map[string]any{
		"id": "session", "directory": cwd, "title": "Storage",
		"time": map[string]any{
			"created": int64(1700000000000),
			"updated": int64(1700000060000),
		},
	})
	opencodefixture.WriteStorageFile(t, filepath.Join(
		root, "storage", "message", "session", "msg.json",
	), map[string]any{
		"id": "msg", "sessionID": "session", "role": "user",
	})
	opencodefixture.WriteStorageFile(t, filepath.Join(
		root, "storage", "part", "msg", "part.json",
	), map[string]any{
		"id": "part", "sessionID": "session", "messageID": "msg",
		"type": "text", "text": "storage message",
	})

	provider, ok := newTestProvider(parser.AgentOpenCode, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	parsertest.AssertProjectRootMemoProviderRoute(t, provider, parser.ParseRequest{
		Source: sources[0], Fingerprint: fingerprint,
	})
}

func TestOpenCodeWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	stored, err := resolveOpenCodeStorageWorktree(filepath.Join(t.TempDir(), "session.json"), path)
	require.NoError(t, err)
	assert.Equal(t, path, stored)
}

func TestOpenCodeTypedPrompt(t *testing.T) {
	s, m, err := parseOpenCodeDBSession(testkit.CorpusDir+"opencode/opencode-typed.db", "ses_files", "local")
	parsertest.CheckTypedPrompt(t, s, err)
	require.GreaterOrEqual(t, len(m), 2)
	assert.Equal(t, "review @notes.txt", m[len(m)-2].Content)
	assert.Equal(t, parser.RoleTool, m[len(m)-1].Role)
	assert.Equal(t, parser.SourceSubtypeToolResult, m[len(m)-1].SourceSubtype)
	assert.Equal(t, "[Attachment: notes.txt]\nnotes", m[1].Content)
	assert.Equal(t, m[0].SourceUUID+":attached", m[1].SourceUUID)
}

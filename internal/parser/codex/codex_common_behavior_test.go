package codex

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexHarnessMessagesKeepUserCount(t *testing.T) {
	t.Parallel()
	texts := testkit.HarnessTexts()
	lines := []string{testjsonl.CodexSubagentSessionMetaJSON(
		"child", "parent", "/tmp/project", "user", "2026-01-01T00:00:00Z",
	)}
	for i, text := range texts {
		if i%2 == 1 {
			lines = append(lines, testjsonl.CodexAgentMessageJSON(
				"/root", "/root/worker", "delivered", text, "2026-01-01T00:00:00Z",
			))
		} else {
			lines = append(lines, testjsonl.CodexMsgJSON("user", text, "2026-01-01T00:00:00Z"))
		}
	}
	sess, msgs := runCodexParserTest(t, "test.jsonl", strings.Join(lines, "\n")+"\n", false)
	require.NotNil(t, sess)
	assert.Equal(t, len(texts), sess.UserMessageCount)
	parsertest.CheckHarnessMessages(t, msgs, texts)
	for _, msg := range msgs {
		assert.False(t, msg.IsSystem)
	}
}

func TestCodexFingerprintStopsAfterContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(strings.Repeat("x", 256*1024)), 0o600,
	))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{})
	require.True(t, ok)
	ctx := testkit.NewCancelOnErrCheckContext(t, 4)

	_, err := provider.Fingerprint(ctx, parser.SourceRef{
		Provider: parser.AgentCodex,
		Opaque:   sourceset.MaterializedFileSource{Path: path},
	})

	require.ErrorIs(t, err, context.Canceled)
}

func TestCodexPatchEditPaths(t *testing.T) {
	assert.Equal(t, []string{"a", "b"}, codexApplyPatchFiles(gjson.Parse(`{"arguments":`+strconv.Quote(parsertest.PatchInput)+`}`)))
}

func TestCodexWatchPlanExcludesS3Roots(t *testing.T) {
	localRoot := t.TempDir()
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{localRoot, "s3://bucket/laptop/raw/codex"},
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	foundLocal := false
	for _, root := range plan.Roots {
		if root.Path == localRoot {
			foundLocal = true
		}
		assert.False(t, strings.HasPrefix(root.Path, "s3:"), root.Path)
	}
	assert.True(t, foundLocal, "watch plan should retain the local root")
}

func TestCodexTypedPrompt(t *testing.T) {
	path := testkit.CorpusDir + "codex/2026/09/02/rollout-2026-09-02T10-02-00-12345678-1234-4234-8234-12345678beef.jsonl"
	s, m, err := parseCodexTestSession(t, path, "local", true)
	require.NoError(t, err)
	assert.Equal(t, 2, s.UserMessageCount)
	assert.Equal(t, "!git status", s.FirstMessage)
	require.Len(t, m, 4)
	assert.True(t, m[0].IsSystem)
	assert.Equal(t, "!git status", m[1].Content)
	assert.Equal(t, parser.SourceSubtypeLocalCommand, m[1].SourceSubtype)
	assert.False(t, m[2].IsSystem)
	assert.Equal(t, parser.RoleTool, m[2].Role)
	assert.Contains(t, m[2].Content, "clean")
	assert.Equal(t, parser.SourceSubtypeToolResult, m[2].SourceSubtype)
	m, _, _, err = parseCodexTestSessionFrom(t, path, testkit.FirstRecordEnd(t, path), 0, true)
	require.NoError(t, err)
	require.Len(t, m, 4)
	assert.Equal(t, 2, codexProviderUserMessageCount(m))
	assert.Equal(t, parser.SourceSubtypeToolResult, m[2].SourceSubtype)
}

func TestCodexQuotedShellMarkers(t *testing.T) {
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
}

package claude

import (
	"context"
	"os"
	"path/filepath"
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

func TestClaudeHarnessMessagesKeepUserCount(t *testing.T) {
	t.Parallel()
	texts := testkit.HarnessTexts()
	var lines []string
	for _, text := range texts {
		lines = append(lines, testjsonl.ClaudeUserWithSessionIDJSON(text, "2026-01-01T00:00:00Z", "abc"))
	}
	content := strings.Join(lines, "\n") + "\n"
	path := testkit.CreateFile(t, "test.jsonl", content)
	sess, msgs := runClaudeParserTest(t, "test.jsonl", content)
	assert.Equal(t, len(texts), sess.UserMessageCount)
	parsertest.CheckHarnessMessages(t, msgs, texts)
	for _, msg := range msgs {
		assert.False(t, msg.IsSystem)
	}
	appended, _, _, err := callParseClaudeSessionFrom(path, 0, 0, "")
	require.NoError(t, err)
	parsertest.CheckHarnessMessages(t, appended, texts)
}

func TestClaudeFingerprintStopsAfterContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(strings.Repeat("x", 256*1024)), 0o600,
	))
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{})
	require.True(t, ok)
	ctx := testkit.NewCancelOnErrCheckContext(t, 4)

	_, err := provider.Fingerprint(ctx, parser.SourceRef{
		Provider: parser.AgentClaude,
		Opaque:   sourceset.MaterializedFileSource{Path: path},
	})

	require.ErrorIs(t, err, context.Canceled)
}

func TestClaudePromptImagesAcceptOnlyInlineBytes(t *testing.T) {
	for _, source := range []string{`"type":"url","url":"https://example.com/image.png"`, `"type":"file","file_id":"file-a"`} {
		input := gjson.Parse(`[{"type":"image","source":{` + source + `}}]`)
		assert.Equal(t, []string{parser.ImageUnavailable}, claudePromptImages(input).Lines)
	}
}

func TestClaudeWatchPlanExcludesS3Roots(t *testing.T) {
	localRoot := t.TempDir()
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots: []string{localRoot, "s3://bucket/laptop/raw/claude"},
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

func TestClaudeRetainsDialogueProjection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-dialogue.jsonl")
	body := `{"type":"assistant","uuid":"a","sessionId":"dialogue","timestamp":"2026-05-01T10:00:00Z","message":{"role":"assistant","content":` + parsertest.DialogueBlocks + `}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: parser.SourceRef{Provider: parser.AgentClaude, DisplayPath: path, Opaque: sourceset.MaterializedFileSource{Path: path}}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	parsertest.CheckDialogueText(t, outcome.Results[0].Result.Messages[0])
}

func TestClaudeTypedPrompt(t *testing.T) {
	path := testkit.CorpusDir + "claude/project/typed.jsonl"
	r, err := parseClaudeSession(path, "project", "local")
	require.NoError(t, err)
	require.Len(t, r, 1)
	parsertest.CheckTypedPrompt(t, &r[0].Session, err)
	m, _, _, err := callParseClaudeSessionFrom(path, testkit.FirstRecordEnd(t, path), 1, "0")
	require.NoError(t, err)
	require.Len(t, m, 1)
	assert.False(t, m[0].IsSystem)
	assert.Equal(t, parser.RoleTool, m[0].Role)
	assert.Zero(t, claudeProviderUserMessageCount(m))
	assert.Equal(t, "<bash-stdout>clean</bash-stdout><bash-stderr>warning</bash-stderr>", m[0].Content)
	assert.Equal(t, parser.SourceSubtypeToolResult, m[0].SourceSubtype)
}

func TestClaudeLiteralClosingTag(t *testing.T) {
	for _, suffix := range []string{"", "<bash-stderr>warning</bash-stderr>"} {
		m := parser.ParsedMessage{Role: parser.RoleUser, Content: "<bash-stdout></bash-stdout></bash-stdout>" + suffix}
		classifyClaudeUserText(&m, m.Content)
		assert.Equal(t, parser.RoleTool, m.Role)
	}
}

func TestClaudeQuotedShellMarkers(t *testing.T) {
	for _, tag := range []string{"bash-stdout", "bash-stderr"} {
		m := parser.ParsedMessage{Role: parser.RoleUser, Content: "<" + tag + "> means what?"}
		classifyClaudeUserText(&m, m.Content)
		assert.True(t, parser.IsRealClaudeUserMessage(m))
	}
}

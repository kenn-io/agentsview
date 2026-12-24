package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestClaudeProviderPlansAndParsesNestedToolResults(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
	toolResultPath := filepath.Join(
		root, "project", "session", "tool-results", "batches", "result.txt",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(toolResultPath), 0o755))
	fullOutput := "full nested output\n"
	require.NoError(t, os.WriteFile(toolResultPath, []byte(fullOutput), 0o600))
	resultPathJSON := testkit.MustJSONString(t, toolResultPath)
	persistedContentJSON := testkit.MustJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+toolResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":19}}`,
	}, "\n")
	require.NoError(t, os.WriteFile(sourcePath, []byte(content), 0o600))
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	assert.Equal(t, testkit.CanonicalPath(t, root), plan.ConfiguredRoot)
	assert.Equal(t, testkit.CanonicalPath(t, root), plan.CaptureRoot)
	assert.Equal(t, sources[0].Key, plan.SourceKey)
	require.Len(t, plan.Entries, 2)
	assert.Equal(t, "project/session.jsonl", plan.Entries[0].Path)
	assert.Equal(t, testkit.CanonicalPath(t, sourcePath), plan.Entries[0].LocalPath)
	assert.True(t, plan.Entries[0].Appendable)
	assert.Equal(t, "project/session/tool-results/batches/result.txt", plan.Entries[1].Path)
	assert.Equal(t, testkit.CanonicalPath(t, toolResultPath), plan.Entries[1].LocalPath)
	assert.False(t, plan.Entries[1].Appendable)

	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	messages := parsed.Results[0].Result.Messages
	require.Len(t, messages, 3)
	require.Len(t, messages[2].ToolResults, 1)
	assert.Equal(t, fullOutput, messages[2].ToolResults[0].DecodedContent())
}

func TestClaudeProviderPlansThroughSymlinkedRoot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-projects")
	linkedRoot := filepath.Join(base, "linked-projects")
	sourcePath := filepath.Join(realRoot, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("{}\n"), 0o600))
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{linkedRoot}})
	require.True(t, ok)
	linkedSource := filepath.Join(linkedRoot, "project", "session.jsonl")
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path:      linkedSource,
		WatchRoot: linkedRoot,
		EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, testkit.CanonicalPath(t, realRoot), plan.ConfiguredRoot)
	assert.Equal(t, testkit.CanonicalPath(t, sourcePath), plan.Entries[0].LocalPath)
}

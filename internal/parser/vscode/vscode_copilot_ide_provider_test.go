package vscode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestVSCodeCopilotProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "vscode-provider"
	hashDir := filepath.Join(root, "workspaceStorage", "workspace-hash")
	chatDir := filepath.Join(hashDir, "chatSessions")
	jsonPath := filepath.Join(chatDir, sessionID+".json")
	jsonlPath := filepath.Join(chatDir, sessionID+".jsonl")
	testkit.WriteSourceFile(t, filepath.Join(hashDir, "workspace.json"),
		`{"folder":"file:///Users/alice/code/copilot-app"}`)
	testkit.WriteSourceFile(t, jsonPath, `{"version":3,"sessionId":"`+sessionID+`","requests":[]}`)
	testkit.WriteSourceFile(t, jsonlPath, strings.Join([]string{
		`{"kind":0,"v":{"version":3,"sessionId":"` + sessionID + `","creationDate":1770650022790,"requests":[]}}`,
		`{"kind":2,"k":["requests"],"v":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"Hello VS Code","parts":[]},"response":[{"value":"Hi from VS Code"}],"modelId":"copilot/claude-opus-4.8","result":{"metadata":{"promptTokens":42,"outputTokens":7,"resolvedModel":"claude-opus-4-8"}}}]}`,
	}, "\n")+"\n")

	provider, ok := newTestProvider(parser.AgentVSCodeCopilot, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 2)
	assert.Equal(t, filepath.Join(root, "workspaceStorage"), plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, filepath.Join(root, "globalStorage"), plan.Roots[1].Path)
	assert.True(t, plan.Roots[1].Recursive)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, jsonlPath, discovered[0].DisplayPath)
	assert.Equal(t, "copilot-app", discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~vscode-copilot:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, jsonlPath, found.DisplayPath)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: jsonlPath, EventKind: "write", WatchRoot: filepath.Join(root, "workspaceStorage")},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, jsonlPath, changed[0].DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, jsonlPath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.Positive(t, fingerprint.MTimeNS)
	assert.NotEmpty(t, fingerprint.Hash)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      found,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	require.False(t, outcome.ForceReplace)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "vscode-copilot:"+sessionID, result.Result.Session.ID)
	assert.Equal(t, parser.AgentVSCodeCopilot, result.Result.Session.Agent)
	assert.Equal(t, "copilot-app", result.Result.Session.Project)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Equal(t, fingerprint.Hash, result.Result.Session.File.Hash)
	assert.Equal(t, fingerprint.Size, result.Result.Session.File.Size)
	assert.Equal(t, fingerprint.MTimeNS, result.Result.Session.File.Mtime)
	assert.Len(t, result.Result.Messages, 2)
	require.Len(t, result.Result.UsageEvents, 1)
	assert.Equal(t, "vscode-copilot", result.Result.UsageEvents[0].Source)
	assert.Equal(t, "claude-opus-4-8", result.Result.UsageEvents[0].Model)
	assert.Equal(t, 42, result.Result.UsageEvents[0].InputTokens)
	assert.Equal(t, 7, result.Result.UsageEvents[0].OutputTokens)
}

func TestVSCodeCopilotProviderClassifiesDeletedAndMetadataPaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	hashDir := filepath.Join(root, "workspaceStorage", "workspace-hash")
	chatDir := filepath.Join(hashDir, "chatSessions")
	workspacePath := filepath.Join(hashDir, "workspace.json")
	jsonlPath := filepath.Join(chatDir, "deleted-jsonl.jsonl")
	jsonPath := filepath.Join(chatDir, "fallback-json.json")
	globalPath := filepath.Join(
		root,
		"globalStorage",
		"emptyWindowChatSessions",
		"deleted-global.json",
	)
	testkit.WriteSourceFile(t, workspacePath,
		`{"folder":"file:///Users/alice/code/copilot-app"}`)
	testkit.WriteSourceFile(t, jsonlPath, testkit.VSCodeCopilotJSONL("deleted-jsonl", "Hello deleted"))
	testkit.WriteSourceFile(t, jsonPath, vscodeCopilotProviderJSON("fallback-json", "Hello fallback"))
	testkit.WriteSourceFile(t, globalPath, vscodeCopilotProviderJSON("deleted-global", "Hello global"))

	provider, ok := newTestProvider(parser.AgentVSCodeCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	metadataChanged, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: workspacePath, EventKind: "write"},
	)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{jsonlPath, jsonPath},
		parsertest.SourceDisplayPaths(metadataChanged),
	)
	require.Len(t, metadataChanged, 2)
	beforeMetadata, err := provider.Fingerprint(t.Context(), metadataChanged[0])
	require.NoError(t, err)
	testkit.WriteSourceFile(t, workspacePath,
		`{"folder":"file:///Users/alice/code/copilot-renamed-app"}`)
	afterMetadata, err := provider.Fingerprint(t.Context(), metadataChanged[0])
	require.NoError(t, err)
	assert.NotEqual(t, beforeMetadata.Hash, afterMetadata.Hash)

	require.NoError(t, os.Remove(jsonlPath))
	deletedJSONL, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: jsonlPath, EventKind: "remove"},
	)
	require.NoError(t, err)
	require.Len(t, deletedJSONL, 1)
	assert.Equal(t, jsonlPath, deletedJSONL[0].DisplayPath)

	require.NoError(t, os.Remove(globalPath))
	deletedGlobal, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: globalPath, EventKind: "remove"},
	)
	require.NoError(t, err)
	require.Len(t, deletedGlobal, 1)
	assert.Equal(t, globalPath, deletedGlobal[0].DisplayPath)
}

func vscodeCopilotProviderJSON(sessionID, prompt string) string {
	return `{"version":3,"sessionId":"` + sessionID + `","creationDate":1770650022790,"requests":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"` + prompt + `","parts":[]},"response":[{"value":"Hi from VS Code"}],"modelId":"copilot/gpt-4o"}]}`
}

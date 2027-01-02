package positron

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestPositronProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "positron-provider"
	hashDir := filepath.Join(root, "workspaceStorage", "workspace-hash")
	chatDir := filepath.Join(hashDir, "chatSessions")
	workspacePath := filepath.Join(hashDir, "workspace.json")
	sourcePath := filepath.Join(chatDir, sessionID+".jsonl")
	testkit.WriteSourceFile(t, workspacePath,
		`{"folder":"file:///Users/alice/code/positron-app"}`)
	testkit.WriteSourceFile(t, sourcePath,
		testkit.VSCodeCopilotJSONL(sessionID, "Hello Positron"))

	provider, ok := newTestProvider(parser.AgentPositron, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, filepath.Join(root, "workspaceStorage"), plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)
	assert.Equal(t, "positron-app", discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~positron:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "write"},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, sourcePath, fingerprint.Key)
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
	assert.Equal(t, "positron:"+sessionID, result.Result.Session.ID)
	assert.Equal(t, parser.AgentPositron, result.Result.Session.Agent)
	assert.Equal(t, "positron-app", result.Result.Session.Project)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Equal(t, fingerprint.Hash, result.Result.Session.File.Hash)
	assert.Len(t, result.Result.Messages, 2)
}

func TestPositronProviderClassifiesDeletedAndMetadataPaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	hashDir := filepath.Join(root, "workspaceStorage", "workspace-hash")
	chatDir := filepath.Join(hashDir, "chatSessions")
	workspacePath := filepath.Join(hashDir, "workspace.json")
	sourcePath := filepath.Join(chatDir, "metadata.jsonl")
	testkit.WriteSourceFile(t, workspacePath,
		`{"folder":"file:///Users/alice/code/positron-app"}`)
	testkit.WriteSourceFile(t, sourcePath,
		testkit.VSCodeCopilotJSONL("metadata", "Hello metadata"))

	provider, ok := newTestProvider(parser.AgentPositron, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	metadataChanged, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: workspacePath, EventKind: "write"},
	)
	require.NoError(t, err)
	require.Len(t, metadataChanged, 1)
	assert.Equal(t, sourcePath, metadataChanged[0].DisplayPath)

	beforeMetadata, err := provider.Fingerprint(t.Context(), metadataChanged[0])
	require.NoError(t, err)
	testkit.WriteSourceFile(t, workspacePath,
		`{"folder":"file:///Users/alice/code/positron-renamed-app"}`)
	afterMetadata, err := provider.Fingerprint(t.Context(), metadataChanged[0])
	require.NoError(t, err)
	assert.NotEqual(t, beforeMetadata.Hash, afterMetadata.Hash)

	require.NoError(t, os.Remove(sourcePath))
	deleted, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove"},
	)
	require.NoError(t, err)
	require.Len(t, deleted, 1)
	assert.Equal(t, sourcePath, deleted[0].DisplayPath)
}

func TestPositronProviderRejectsDamagedJSONLToolCallIDs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	hashDir := filepath.Join(root, "workspaceStorage", "workspace-hash")
	chatDir := filepath.Join(hashDir, "chatSessions")
	sourcePath := filepath.Join(chatDir, "damaged.jsonl")
	testkit.WriteSourceFile(t, filepath.Join(hashDir, "workspace.json"),
		`{"folder":"file:///workspace/positron-app"}`)
	testkit.WriteSourceFile(t, sourcePath,
		`{"kind":0,"v":{"version":3,"sessionId":"damaged","requests":[{"requestId":"r1","message":{"text":"Hi"},"response":[`+
			`{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"},`+
			`{"kind":"toolInvocationSerialized","toolId":"write","toolCallId":"c-\ud83e"}]}]}}`+"\n")

	provider, ok := newTestProvider(parser.AgentPositron, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: discovered[0]})
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}

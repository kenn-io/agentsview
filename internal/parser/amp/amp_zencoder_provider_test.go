package amp

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestAmpProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	threadID := "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd"
	sourcePath := filepath.Join(root, threadID+".json")
	testkit.WriteSourceFile(t, sourcePath, ampProviderFixture(threadID))
	testkit.WriteSourceFile(t, filepath.Join(root, "T-.json"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "notes.json"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "nested", threadID+".json"), "{}\n")

	provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentAmp, discovered[0].Provider)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~amp:" + threadID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	require.NoError(t, os.Remove(sourcePath))
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
}

func TestAmpProviderSourceMethodsFollowSymlinkedSessionFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetDir := t.TempDir()
	threadID := "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd"
	targetPath := filepath.Join(targetDir, threadID+".json")
	sourcePath := filepath.Join(root, threadID+".json")
	testkit.WriteSourceFile(t, targetPath, ampProviderFixture(threadID))
	if err := os.Symlink(targetPath, sourcePath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~amp:" + threadID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
}

func TestAmpProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	threadID := "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd"
	sourcePath := filepath.Join(root, threadID+".json")
	content := ampProviderFixture(threadID)
	testkit.WriteSourceFile(t, sourcePath, content)

	provider, ok := newTestProvider(parser.AgentAmp, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionCurrent, outcome.Results[0].DataVersion)
	assert.Equal(t, "amp:"+threadID, outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "amp-project", outcome.Results[0].Result.Session.Project)
	assert.Equal(t, "devbox", outcome.Results[0].Result.Session.Machine)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(content))),
		outcome.Results[0].Result.Session.File.Hash,
	)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func ampProviderFixture(threadID string) string {
	return `{
  "v": 1,
  "id": "` + threadID + `",
  "created": 1704067200000,
  "title": "Migrate database schema",
  "messages": [
    {"role": "user", "content": [{"type": "text", "text": "Migrate the DB schema."}]},
    {"role": "assistant", "content": [{"type": "text", "text": "Sure, I will help."}]}
  ],
  "env": {"initial": {"trees": [{"displayName": "amp-project"}]}},
  "meta": {"traces": []}
}`
}

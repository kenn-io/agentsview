package iflow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestIflowProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "test-project")
	rawID := "5de701fc-7454-4858-a249-95cac4fd3b51"
	sourcePath := filepath.Join(projectDir, "session-"+rawID+".jsonl")
	copyFixtureFile(t, "../testdata/iflow/session-"+rawID+".jsonl", sourcePath)
	testkit.WriteSourceFile(t, filepath.Join(projectDir, rawID+".jsonl"), "{}\n")

	provider, ok := newTestProvider(parser.AgentIflow, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentIflow, discovered[0].Provider)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)
	assert.Equal(t, "test-project", discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~iflow:" + rawID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	forkID := rawID + "-6f5d8718-7a95-4bb8-965f-faa23246c82d"
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: forkID,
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

func TestIflowProviderDiscoversSymlinkedProjectDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	realProjectDir := filepath.Join(t.TempDir(), "real-project")
	linkProjectDir := filepath.Join(root, "linked-project")
	rawID := "5de701fc-7454-4858-a249-95cac4fd3b51"
	// Populate the target directory before symlinking so Windows records a
	// directory symlink. Symlinking a not-yet-existent target yields a file
	// symlink there, which discovery cannot descend into.
	copyFixtureFile(
		t,
		"../testdata/iflow/session-"+rawID+".jsonl",
		filepath.Join(realProjectDir, "session-"+rawID+".jsonl"),
	)
	if err := os.Symlink(realProjectDir, linkProjectDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	sourcePath := filepath.Join(linkProjectDir, "session-"+rawID+".jsonl")

	provider, ok := newTestProvider(parser.AgentIflow, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)
	assert.Equal(t, "linked-project", discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: rawID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
}

func TestIflowProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := "test-project"
	rawID := "5de701fc-7454-4858-a249-95cac4fd3b51"
	sourcePath := filepath.Join(root, project, "session-"+rawID+".jsonl")
	copyFixtureFile(t, "../testdata/iflow/session-"+rawID+".jsonl", sourcePath)

	provider, ok := newTestProvider(parser.AgentIflow, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: parser.SourceFingerprint{Key: sourcePath, Hash: "abc123"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionCurrent, outcome.Results[0].DataVersion)
	assert.Equal(t, "iflow:"+rawID, outcome.Results[0].Result.Session.ID)
	// The provider mirrors the legacy sync project resolution, deriving the
	// canonical project from the session's recorded cwd rather than the raw
	// project directory name.
	assert.Equal(t, "docker_image_retagger", outcome.Results[0].Result.Session.Project)
	assert.Equal(t, "devbox", outcome.Results[0].Result.Session.Machine)
	assert.Equal(t, "abc123", outcome.Results[0].Result.Session.File.Hash)
	assert.Len(t, outcome.Results[0].Result.Messages, 11)
}

func copyFixtureFile(t *testing.T, src, dst string) {
	t.Helper()

	data, err := os.ReadFile(src)
	require.NoError(t, err)
	testkit.WriteSourceFile(t, dst, string(data))
}

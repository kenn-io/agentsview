package vscode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// countWorkspaceManifestReads swaps the workspace-manifest seam with a counter
// for the duration of the test and returns a pointer to the call count.
func countWorkspaceManifestReads(t *testing.T) *int {
	t.Helper()
	var calls int
	orig := WorkspaceManifestReader
	WorkspaceManifestReader = func(dir string) string {
		calls++
		return orig(dir)
	}
	t.Cleanup(func() { WorkspaceManifestReader = orig })
	return &calls
}

// TestVSCodeCopilotDiscoverReadsWorkspaceManifestOncePerDir guards against
// re-reading workspace.json for every discovered session. The manifest depends
// only on the workspace hash dir, so reading it per source made discovery scale
// with session count.
func TestVSCodeCopilotDiscoverReadsWorkspaceManifestOncePerDir(t *testing.T) {
	root := t.TempDir()
	testkit.WriteWorkspaceManifestSessions(t, root, "s1", "s2", "s3")

	calls := countWorkspaceManifestReads(t)
	provider, ok := newTestProvider(parser.AgentVSCodeCopilot, parser.ProviderConfig{
		Roots: []string{root}, Machine: "local",
	})
	require.True(t, ok)

	srcs, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, srcs, 3)
	for _, s := range srcs {
		assert.Equal(t, "myproj", s.ProjectHint)
	}
	assert.Equal(t, 1, *calls,
		"workspace.json should be read once per workspace dir, not per session")
}

package positron

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/vscode"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func countPositronManifestReads(t *testing.T) *int {
	t.Helper()
	var calls int
	orig := vscode.WorkspaceManifestReader
	vscode.WorkspaceManifestReader = func(dir string) string {
		calls++
		return orig(dir)
	}
	t.Cleanup(func() { vscode.WorkspaceManifestReader = orig })
	return &calls
}

// TestPositronDiscoverReadsWorkspaceManifestOncePerDir is the Positron
// counterpart: Positron reuses the VSCode workspaceStorage layout and the same
// manifest reader, and had the same per-source rebuild.
func TestPositronDiscoverReadsWorkspaceManifestOncePerDir(t *testing.T) {
	root := t.TempDir()
	testkit.WriteWorkspaceManifestSessions(t, root, "s1", "s2", "s3")

	calls := countPositronManifestReads(t)
	provider, ok := newTestProvider(parser.AgentPositron, parser.ProviderConfig{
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

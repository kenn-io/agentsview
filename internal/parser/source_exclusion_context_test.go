package parser

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExcludedContainerDiscovery(t *testing.T) {
	for _, tc := range []struct {
		agent AgentType
		path  string
	}{
		{AgentZed, zedThreadsDBRelPath},
		{AgentShelley, shelleyDBName},
		{AgentCursorIDE, CursorIDEDBRelPath},
		{AgentTrae, filepath.Join("workspaceStorage", "workspace", traeStateDBName)},
		{AgentWindsurf, filepath.Join("workspaceStorage", "workspace", windsurfStateDBName)},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			writeSourceFile(t, path, "not a database")
			provider, ok := NewProvider(tc.agent, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			ctx := WithSourcePathExcluded(t.Context(), func(_ AgentType, _, candidate string) bool { return candidate == path })
			for _, discover := range []func() ([]SourceRef, error){
				func() ([]SourceRef, error) { return provider.Discover(ctx) },
				func() ([]SourceRef, error) {
					return collectDiscoveredSources(ctx, provider.(StreamingDiscoverer).DiscoverEach)
				},
			} {
				sources, err := discover()
				require.NoError(t, err)
				require.Len(t, sources, 1)
				assert.Equal(t, path, sources[0].DisplayPath)
			}
		})
	}
}

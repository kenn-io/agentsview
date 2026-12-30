package zed

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// TestMultiSessionPlanWidensContainerAliasesToVirtualMembership pins the
// container topology for the shared multi-session base (Zed here, standing in
// for Shelley, Trae, Aider, Visual Studio Copilot, and Omnigent): a request
// naming the physical container, one virtual member, or a WAL sidecar widens
// to the container's whole virtual membership. The generic descendant proof
// would name only the bare path, admitting no "<container>#<member>" source
// and paging no member row. The container deliberately does not exist on
// disk: a deleted container must still resolve so its members stay
// reclaimable.
func TestMultiSessionPlanWidensContainerAliasesToVirtualMembership(
	t *testing.T,
) {
	root := t.TempDir()
	container := filepath.Join(root, "threads", "threads.db")
	provider, ok := newTestProvider(parser.AgentZed, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, requested := range []string{
		container,
		container + "#thread-1",
		container + "-wal",
	} {
		plan, err := provider.ResolveReconciliationScopes(
			t.Context(), parser.ReconciliationScopeRequest{Roots: []string{requested}},
		)
		require.NoError(t, err, requested)
		require.Len(t, plan.Scopes, 1, requested)
		scope := plan.Scopes[0]
		assert.Equal(t, []string{root}, scope.TraversalRoots, requested)
		assert.Equal(t, []parser.StoredSourceHintScope{{
			Path: container, IncludeVirtualMembers: true,
		}},
			scope.PhysicalProofScopes,
			"request %q must prove the container's whole membership", requested)
		assert.Empty(t, scope.CoverageIdentities,
			"a container request cannot cover the configured root")
	}

	unrelated, err := provider.ResolveReconciliationScopes(
		t.Context(), parser.ReconciliationScopeRequest{
			Roots: []string{filepath.Join(root, "settings.json")},
		},
	)
	require.NoError(t, err)
	require.Len(t, unrelated.Scopes, 1)
	assert.Equal(t, []parser.StoredSourceHintScope{{Path: filepath.Join(root, "settings.json")}},
		unrelated.Scopes[0].PhysicalProofScopes,
		"a non-container descendant keeps the exact generic proof")
}

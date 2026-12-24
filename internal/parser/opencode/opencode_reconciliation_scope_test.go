package opencode

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func resolveOpenCodePlan(
	t *testing.T, agent parser.AgentType, configured, requested []string,
) parser.ReconciliationScopePlan {
	t.Helper()
	provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: configured})
	require.True(t, ok)
	plan, err := provider.ResolveReconciliationScopes(
		t.Context(), parser.ReconciliationScopeRequest{Roots: requested},
	)
	require.NoError(t, err)
	return plan
}

// TestOpenCodePlanWidensAContainerAliasToItsVirtualMembers pins the atomic
// container: any spelling that lands on the database proves the container's
// whole membership. A proof of the bare database path admits no member row,
// and a proof of one member would let a completed pass promote
// container-state trust over siblings it never verified.
func TestOpenCodePlanWidensAContainerAliasToItsVirtualMembers(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "opencode.db")
	for name, requested := range map[string]string{
		"database":       dbPath,
		"wal sidecar":    dbPath + "-wal",
		"shm sidecar":    dbPath + "-shm",
		"virtual member": OpenCodeSQLiteVirtualPath(dbPath, "ses-1"),
	} {
		t.Run(name, func(t *testing.T) {
			plan := resolveOpenCodePlan(
				t, parser.AgentOpenCode, []string{root}, []string{requested},
			)
			require.Len(t, plan.Scopes, 1)
			scope := plan.Scopes[0]
			assert.Equal(t, []string{root}, scope.TraversalRoots,
				"traversal must come from the configured gateway")
			assert.Equal(t, []parser.StoredSourceHintScope{{
				Path: dbPath, IncludeVirtualMembers: true,
			}},
				scope.PhysicalProofScopes,
				"every container alias proves the container's whole membership")
			assert.Empty(t, scope.CoverageIdentities,
				"a container request cannot cover the configured root")
			assert.Equal(t, []string{requested}, scope.RetryRoots)
		})
	}
}

// TestOpenCodePlanWidensACaseVariantContainerAliasOnWindows pins the widening
// against respelled aliases: stored-path admission is case-insensitive on
// Windows, so a case variant that escaped widening would prove exactly one
// member and reopen the partial-membership trust hole.
func TestOpenCodePlanWidensACaseVariantContainerAliasOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("case-insensitive path selection is Windows behavior")
	}
	root := t.TempDir()
	dbPath := filepath.Join(root, "opencode.db")
	variant := filepath.Join(root, "OPENCODE.DB")
	for name, requested := range map[string]string{
		"database":       variant,
		"wal sidecar":    variant + "-wal",
		"virtual member": OpenCodeSQLiteVirtualPath(variant, "ses-1"),
	} {
		t.Run(name, func(t *testing.T) {
			plan := resolveOpenCodePlan(
				t, parser.AgentOpenCode, []string{root}, []string{requested},
			)
			require.Len(t, plan.Scopes, 1)
			assert.Equal(t,
				[]parser.StoredSourceHintScope{{
					Path: dbPath, IncludeVirtualMembers: true,
				}},
				plan.Scopes[0].PhysicalProofScopes,
				"a respelled alias still proves the whole membership")
			assert.Equal(t, []string{requested}, plan.Scopes[0].RetryRoots)
		})
	}
}

func TestOpenCodePlanCoalescesContainerAliasesIntoOneScope(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "opencode.db")
	aliases := []string{
		OpenCodeSQLiteVirtualPath(dbPath, "ses-a"),
		dbPath + "-wal",
		OpenCodeSQLiteVirtualPath(dbPath, "ses-b"),
		dbPath,
	}
	plan := resolveOpenCodePlan(t, parser.AgentOpenCode, []string{root}, aliases)

	require.Len(t, plan.Scopes, 1,
		"aliases of one container are one atomic scope")
	assert.ElementsMatch(t, aliases, plan.Scopes[0].RetryRoots,
		"every caller spelling stays a retry identity")
}

func TestOpenCodePlanKeepsAStorageDescendantProofExact(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	storage := filepath.Join(root, "storage", "session")
	plan := resolveOpenCodePlan(
		t, parser.AgentOpenCode, []string{root}, []string{storage},
	)

	require.Len(t, plan.Scopes, 1)
	assert.Equal(t,
		[]parser.StoredSourceHintScope{{Path: storage}},
		plan.Scopes[0].PhysicalProofScopes,
		"a plain directory descendant owns no virtual members")
}

func TestOpenCodeFamilyPlansWidenTheirOwnContainers(t *testing.T) {
	for _, agent := range []parser.AgentType{
		parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate,
	} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(
				root, OpenCodeProviderSpecForAgent(agent).dbName,
			)
			plan := resolveOpenCodePlan(
				t, agent, []string{root},
				[]string{OpenCodeSQLiteVirtualPath(dbPath, "ses-1")},
			)
			require.Len(t, plan.Scopes, 1)
			assert.Equal(t,
				[]parser.StoredSourceHintScope{{
					Path: dbPath, IncludeVirtualMembers: true,
				}},
				plan.Scopes[0].PhysicalProofScopes)
		})
	}
}

// TestOpenCodePlanProvesAContainerInItsConfiguredSpelling extends the
// two-spelling split to the widened container: comparison absolutizes so the
// absolute request finds the relative root's database, and proof re-expresses
// the container under the configured spelling stored sources carry.
func TestOpenCodePlanProvesAContainerInItsConfiguredSpelling(t *testing.T) {
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	require.NoError(t, os.MkdirAll(filepath.Join(workingDir, "ocroot"), 0o755))
	absoluteDB := filepath.Join(workingDir, "ocroot", "opencode.db")

	plan := resolveOpenCodePlan(
		t, parser.AgentOpenCode, []string{"ocroot"}, []string{absoluteDB},
	)

	require.Len(t, plan.Scopes, 1)
	assert.Equal(t, []parser.StoredSourceHintScope{{
		Path:                  filepath.Join("ocroot", "opencode.db"),
		IncludeVirtualMembers: true,
	}},
		plan.Scopes[0].PhysicalProofScopes,
		"proof must carry the spelling stored sources were written under")
	assert.Equal(t, []string{"ocroot"}, plan.Scopes[0].TraversalRoots)
}

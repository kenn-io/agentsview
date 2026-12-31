package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resolveDirectoryPlan(
	t *testing.T, configured, requested []string,
) ReconciliationScopePlan {
	t.Helper()
	base := ProviderBase{Config: ProviderConfig{Roots: configured}}
	plan, err := base.ResolveReconciliationScopes(
		t.Context(), ReconciliationScopeRequest{Roots: requested},
	)
	require.NoError(t, err)
	return plan
}

func TestDirectoryPlanExactConfiguredRootIsOneAtomicScope(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	plan := resolveDirectoryPlan(t, []string{root}, []string{root})

	require.Len(t, plan.Scopes, 1)
	scope := plan.Scopes[0]
	assert.Equal(t, []string{root}, scope.TraversalRoots)
	assert.Equal(t, []StoredSourceHintScope{{Path: filepath.Clean(root)}},
		scope.PhysicalProofScopes)
	assert.Equal(t, []string{filepath.Clean(root)}, scope.CoverageIdentities)
	assert.Equal(t, []string{root}, scope.RetryRoots)
	assert.Equal(t, []string{filepath.Clean(root)},
		plan.RequiredCoverageIdentities)
}

func TestDirectoryPlanDescendantTraversesGatewayAndProvesDescendant(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	descendant := filepath.Join(root, "project")
	plan := resolveDirectoryPlan(t, []string{root}, []string{descendant})

	require.Len(t, plan.Scopes, 1)
	scope := plan.Scopes[0]
	assert.Equal(t, []string{root}, scope.TraversalRoots,
		"traversal must come from the configured gateway")
	assert.Equal(t, []StoredSourceHintScope{{Path: descendant}},
		scope.PhysicalProofScopes,
		"proof must stay bounded to the requested descendant")
	assert.Empty(t, scope.CoverageIdentities,
		"a descendant request cannot cover the configured root")
	assert.Equal(t, []string{descendant}, scope.RetryRoots)
}

func TestDirectoryPlanDescendantUsesDeepestConfiguredAncestor(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	inner := filepath.Join(outer, "inner")
	requested := filepath.Join(inner, "leaf")
	plan := resolveDirectoryPlan(t, []string{outer, inner}, []string{requested})

	require.Len(t, plan.Scopes, 1)
	assert.Equal(t, []string{inner}, plan.Scopes[0].TraversalRoots,
		"the deepest configured ancestor is the traversal gateway")
}

func TestDirectoryPlanAncestorClaimKeepsSiblingDescendantProof(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	requested := filepath.Join(outer, "mid")
	inner := filepath.Join(requested, "leaf")
	plan := resolveDirectoryPlan(t, []string{outer, inner}, []string{requested})

	require.Len(t, plan.Scopes, 2,
		"covering the inner root must not drop the descendant proof under the outer")
	full := plan.Scopes[0]
	assert.Equal(t, []string{inner}, full.CoverageIdentities,
		"the covered configured root is claimed fully")
	descendant := plan.Scopes[1]
	assert.Equal(t, []string{outer}, descendant.TraversalRoots)
	assert.Equal(t, []StoredSourceHintScope{{Path: requested}},
		descendant.PhysicalProofScopes,
		"the request still proves itself under its configured ancestor")
	assert.Empty(t, descendant.CoverageIdentities)
}

func TestDirectoryPlanAncestorSplitsIntoCoveredConfiguredRoots(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	first := filepath.Join(parent, "first")
	second := filepath.Join(parent, "second")
	plan := resolveDirectoryPlan(t, []string{first, second}, []string{parent})

	require.Len(t, plan.Scopes, 2)
	var identities []string
	for _, scope := range plan.Scopes {
		identities = append(identities, scope.CoverageIdentities...)
		assert.Equal(t, []string{parent}, scope.RetryRoots,
			"retry identities are the caller's own roots")
		require.Len(t, scope.PhysicalProofScopes, 1)
		assert.NotEqual(t, parent, scope.PhysicalProofScopes[0].Path,
			"an ancestor request must not claim unrelated paths beneath itself")
	}
	assert.ElementsMatch(t, []string{first, second}, identities)
}

func TestDirectoryPlanUnrelatedBlankAndRemoteRootsResolveNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	unrelated := t.TempDir()
	plan := resolveDirectoryPlan(t, []string{root}, []string{
		"", "   ", "s3://bucket/prefix", unrelated,
	})

	assert.Empty(t, plan.Scopes)
	assert.Equal(t, []string{filepath.Clean(root)},
		plan.RequiredCoverageIdentities)
}

func TestDirectoryPlanBlankRootNeverResolvesToWorkingDirectory(t *testing.T) {
	t.Parallel()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	// The working directory is a configured root, so a blank request that
	// leaked through filepath.Abs("") would claim it.
	plan := resolveDirectoryPlan(t, []string{cwd}, []string{""})
	assert.Empty(t, plan.Scopes,
		"a blank root must be discarded before normalization")
}

func TestDirectoryPlanRemoteConfiguredRootKeepsCoverageUnreachable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	remote := "s3://bucket/sessions"
	plan := resolveDirectoryPlan(t, []string{root, remote}, []string{root})

	require.Len(t, plan.Scopes, 1)
	assert.ElementsMatch(t,
		[]string{filepath.Clean(root), remote},
		plan.RequiredCoverageIdentities,
		"a remote configured root is never coverable by a local pass")
}

func TestDirectoryPlanDeduplicatesPathEquivalentRoots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	spelledDot := root + string(filepath.Separator) + "."
	plan := resolveDirectoryPlan(
		t, []string{root, spelledDot}, []string{root, spelledDot},
	)

	require.Len(t, plan.Scopes, 1)
	assert.Equal(t, []string{filepath.Clean(root)},
		plan.RequiredCoverageIdentities)
	assert.ElementsMatch(t, []string{root, spelledDot},
		plan.Scopes[0].RetryRoots,
		"merged spellings keep every caller retry identity")
}

func TestDirectoryPlanFullScopeSubsumesRequestedDescendant(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	descendant := filepath.Join(root, "project")
	plan := resolveDirectoryPlan(t, []string{root}, []string{root, descendant})

	require.Len(t, plan.Scopes, 1)
	assert.Equal(t, []string{filepath.Clean(root)},
		plan.Scopes[0].CoverageIdentities)
	assert.ElementsMatch(t, []string{root, descendant},
		plan.Scopes[0].RetryRoots)
}

func TestDirectoryPlanEmptyConfigurationIsEmptyPlan(t *testing.T) {
	t.Parallel()
	plan := resolveDirectoryPlan(t, nil, []string{t.TempDir()})
	assert.Empty(t, plan.Scopes)
	assert.Empty(t, plan.RequiredCoverageIdentities)
}

// TestDirectoryPlanProvesARelativeRootInItsConfiguredSpelling pins the split
// between the two spellings a configured root carries. Comparison and coverage
// identity absolutize so a request naming the same directory differently still
// matches, but a proof scope is matched as a prefix against stored source
// paths, and discovery wrote those by joining the configured spelling.
// Absolutizing proof leaves every stored source unreachable: the pass pages
// zero ownership rows and still credits coverage.
func TestDirectoryPlanProvesARelativeRootInItsConfiguredSpelling(t *testing.T) {
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	absolute := filepath.Join(workingDir, "archive")
	require.NoError(t, os.MkdirAll(absolute, 0o755))

	plan := resolveDirectoryPlan(t, []string{"archive"}, []string{absolute})

	require.Len(t, plan.Scopes, 1)
	scope := plan.Scopes[0]
	assert.Equal(t, []StoredSourceHintScope{{Path: "archive"}},
		scope.PhysicalProofScopes,
		"proof must carry the spelling stored sources were written under")
	assert.Equal(t, []string{"archive"}, scope.TraversalRoots)
	assert.Equal(t, []string{absolute}, scope.CoverageIdentities,
		"coverage identity absolutizes so an absolute request matches it")
}

// TestDirectoryPlanProvesADescendantInItsGatewaySpelling extends the same
// split to a descendant request. Requests arrive absolute because they come
// from watch and polling roots, so the descendant has to be re-expressed under
// the gateway's configured spelling before it can prove anything.
func TestDirectoryPlanProvesADescendantInItsGatewaySpelling(t *testing.T) {
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	descendant := filepath.Join(workingDir, "archive", "project")
	require.NoError(t, os.MkdirAll(descendant, 0o755))

	plan := resolveDirectoryPlan(t, []string{"archive"}, []string{descendant})

	require.Len(t, plan.Scopes, 1)
	scope := plan.Scopes[0]
	assert.Equal(t, []StoredSourceHintScope{{Path: filepath.Join("archive", "project")}},
		scope.PhysicalProofScopes)
	assert.Equal(t, []string{"archive"}, scope.TraversalRoots)
	assert.Empty(t, scope.CoverageIdentities)
}

// TestReconciliationScopeRootsRejectTheWorkingDirectory covers the one
// spelling that cannot be bounded at all: discovery under a root that cleans
// to "." emits bare filenames, so no prefix matches them and the stored-hint
// normalizer discards the scope. Failing closed keeps a pass from reporting
// success over zero proven rows, and keeps the provider reachable instead of
// resolving an empty plan the engine would skip silently.
func TestReconciliationScopeRootsRejectTheWorkingDirectory(t *testing.T) {
	for _, root := range []string{".", filepath.Join("foo", "..")} {
		t.Run(root, func(t *testing.T) {
			base := ProviderBase{
				Def:    AgentDef{Type: AgentClaude},
				Config: ProviderConfig{Roots: []string{root}},
			}
			_, err := base.ResolveReconciliationScopes(
				t.Context(), ReconciliationScopeRequest{Roots: []string{root}},
			)
			require.Error(t, err,
				"an unprovable root must fail closed, not resolve no scope")
			assert.Contains(t, err.Error(), "working directory")
		})
	}
}

package hermes

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// writeHermesPlanArchive lays out one archive directory with a state.db file
// and a sessions directory; plan resolution only stats the layout, so the
// state.db content is irrelevant.
func writeHermesPlanArchive(t *testing.T, dir string) (stateDB, sessionsDir string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(dir, 0o755))
	stateDB = filepath.Join(dir, "state.db")
	sessionsDir = filepath.Join(dir, "sessions")
	require.NoError(t, os.WriteFile(stateDB, []byte("db"), 0o644))
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	return stateDB, sessionsDir
}

func resolveHermesPlan(
	t *testing.T, configured, requested []string,
) parser.ReconciliationScopePlan {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: configured})
	require.True(t, ok)
	plan, err := provider.ResolveReconciliationScopes(
		t.Context(), parser.ReconciliationScopeRequest{Roots: requested},
	)
	require.NoError(t, err)
	return plan
}

func TestHermesReconciliationPlanAliasSpellingsResolveIdentically(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "archive")
	stateDB, sessionsDir := writeHermesPlanArchive(t, archive)

	base := resolveHermesPlan(t, []string{archive}, []string{archive})
	viaState := resolveHermesPlan(t, []string{archive}, []string{stateDB})
	viaSessions := resolveHermesPlan(t, []string{archive}, []string{sessionsDir})

	require.Len(t, base.Scopes, 1)
	for _, plan := range []parser.ReconciliationScopePlan{viaState, viaSessions} {
		require.Len(t, plan.Scopes, 1)
		assert.Equal(t, base.Scopes[0].TraversalRoots,
			plan.Scopes[0].TraversalRoots)
		assert.Equal(t, base.Scopes[0].PhysicalProofScopes,
			plan.Scopes[0].PhysicalProofScopes,
			"no spelling may omit state.db members or sessions/ transcripts")
		assert.Equal(t, base.Scopes[0].CoverageIdentities,
			plan.Scopes[0].CoverageIdentities)
		assert.Equal(t, base.RequiredCoverageIdentities,
			plan.RequiredCoverageIdentities)
	}
	assert.Equal(t, []string{stateDB}, viaState.Scopes[0].RetryRoots)
	assert.Equal(t, []string{sessionsDir}, viaSessions.Scopes[0].RetryRoots)

	proofs := base.Scopes[0].PhysicalProofScopes
	require.Len(t, proofs, 2)
	assert.Equal(t, parser.StoredSourceHintScope{
		Path: stateDB, IncludeVirtualMembers: true,
	}, proofs[0])
	assert.Equal(t, parser.StoredSourceHintScope{Path: sessionsDir}, proofs[1])
}

func TestHermesReconciliationPlanFlatRootDescendantProvesItself(t *testing.T) {
	t.Parallel()
	// No state.db and no sessions/ subdirectory: transcripts live directly
	// under the configured root, so the unit has no archive topology.
	root := t.TempDir()
	requested := filepath.Join(root, "gone.jsonl")

	plan := resolveHermesPlan(t, []string{root}, []string{requested})

	require.Len(t, plan.Scopes, 1,
		"a flat root must resolve a descendant generically, not to nothing")
	scope := plan.Scopes[0]
	assert.Equal(t, []string{root}, scope.TraversalRoots)
	assert.Equal(t, []parser.StoredSourceHintScope{{Path: requested}},
		scope.PhysicalProofScopes,
		"proof stays bounded to the requested transcript")
	assert.Empty(t, scope.CoverageIdentities,
		"a descendant request cannot cover the configured root")
	assert.Equal(t, []string{requested}, scope.RetryRoots)
}

func TestHermesReconciliationPlanProfileRequestIsolatesSiblings(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	container := filepath.Join(home, ".hermes", "profiles")
	profileA := filepath.Join(container, "alpha")
	profileB := filepath.Join(container, "beta")
	_, sessionsA := writeHermesPlanArchive(t, profileA)
	writeHermesPlanArchive(t, profileB)

	plan := resolveHermesPlan(t, []string{container}, []string{
		filepath.Join(sessionsA, "one.jsonl"),
	})

	require.Len(t, plan.Scopes, 1)
	scope := plan.Scopes[0]
	assert.Equal(t, []string{profileA}, scope.TraversalRoots)
	for _, proof := range scope.PhysicalProofScopes {
		assert.True(t, hermesPathWithinOrSame(parser.AbsoluteHermesPath(proof.Path), profileA),
			"proof %q must stay inside the requested profile", proof.Path)
	}
	assert.Empty(t, scope.CoverageIdentities,
		"a single profile cannot cover the container identity")
	assert.Equal(t, []string{parser.AbsoluteHermesPath(container)},
		plan.RequiredCoverageIdentities)
}

// TestHermesReconciliationPlanOverlappingRootsMergeScopeAuthority pins the
// scope-collision merge: with a profiles container and one of its profiles
// both configured, a request can reach the profile's archive through the
// container's profile branch (no coverage) before its own configured-root
// branch (coverage), depending on ordering. The colliding scopes describe
// one unit, so the merge must keep every authority — dropping the later
// coverage identity would leave a required identity permanently uncovered
// and withhold aggregate-member deletion from a pass that requested every
// configured root.
func TestHermesReconciliationPlanOverlappingRootsMergeScopeAuthority(
	t *testing.T,
) {
	home := t.TempDir()
	container := filepath.Join(home, ".hermes", "profiles")
	profile := filepath.Join(container, "alpha")
	writeHermesPlanArchive(t, profile)

	// Container configured before the profile, requested in the reverse
	// order: the profile request resolves through the container first.
	plan := resolveHermesPlan(t,
		[]string{container, profile},
		[]string{profile, container},
	)

	covered := make(map[string]bool)
	for _, scope := range plan.Scopes {
		for _, identity := range scope.CoverageIdentities {
			covered[identity] = true
		}
	}
	require.NotEmpty(t, plan.RequiredCoverageIdentities)
	for _, required := range plan.RequiredCoverageIdentities {
		assert.True(t, covered[required],
			"requesting every configured root must cover %q", required)
	}
}

func TestHermesReconciliationPlanContainerRequestCoversContainer(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	container := filepath.Join(home, ".hermes", "profiles")
	writeHermesPlanArchive(t, filepath.Join(container, "alpha"))

	plan := resolveHermesPlan(t, []string{container}, []string{container})

	require.Len(t, plan.Scopes, 1)
	scope := plan.Scopes[0]
	assert.Equal(t, []string{container}, scope.TraversalRoots)
	assert.Equal(t, []parser.StoredSourceHintScope{{Path: filepath.Clean(container)}},
		scope.PhysicalProofScopes)
	assert.Equal(t, []string{parser.AbsoluteHermesPath(container)},
		scope.CoverageIdentities)
}

func TestHermesReconciliationPlanRejectsUnrelatedSiblingArchive(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	archive := filepath.Join(parent, "archive")
	sibling := filepath.Join(parent, "sibling")
	writeHermesPlanArchive(t, archive)
	writeHermesPlanArchive(t, sibling)

	plan := resolveHermesPlan(t, []string{archive}, []string{sibling})

	assert.Empty(t, plan.Scopes,
		"a sibling archive outside the configured topology resolves nothing")
}

// TestHermesReconciliationPlanRejectsTheWorkingDirectory holds the Hermes
// override to the same contract; its archive proofs are built by cleaning the
// configured root, so it degenerates identically.
func TestHermesReconciliationPlanRejectsTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{"."}})
	require.True(t, ok)

	_, err := provider.ResolveReconciliationScopes(
		t.Context(), parser.ReconciliationScopeRequest{Roots: []string{"."}},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "working directory")
}

// TestHermesReconciliationPlanProvesAProfileInItsContainerSpelling extends the
// generic two-spelling rule to the Hermes profiles fan-out. A request inside a
// profile arrives absolute, and matching it against the container has to be
// absolute too, but expandProfilesContainer builds each profile root by
// joining the configured container spelling, so a relative container's sources
// are stored relative. Proving such a profile with an absolute scope pages no
// ownership rows and leaves a removed member active.
func TestHermesReconciliationPlanProvesAProfileInItsContainerSpelling(
	t *testing.T,
) {
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	container := filepath.Join(".hermes", "profiles")
	archive := filepath.Join(container, "alpha")
	writeHermesPlanArchive(t, archive)
	absoluteArchive := filepath.Join(workingDir, archive)

	plan := resolveHermesPlan(t,
		[]string{container}, []string{absoluteArchive})

	require.Len(t, plan.Scopes, 1)
	scope := plan.Scopes[0]
	assert.Equal(t, []string{archive}, scope.TraversalRoots,
		"traversal must stay in the configured container spelling")
	assert.Equal(t, []parser.StoredSourceHintScope{
		{Path: filepath.Join(archive, "state.db"), IncludeVirtualMembers: true},
		{Path: filepath.Join(archive, "sessions")},
	}, scope.PhysicalProofScopes,
		"proof must carry the spelling stored sources were written under")
	assert.Empty(t, scope.CoverageIdentities,
		"one profile cannot cover the container")
}

// TestHermesReconciliationPlanCanonicalizesProfileCase keeps a request's own
// casing out of the scope it resolves. On Windows "alpha" and "ALPHA" select
// the same physical profile, so carrying the requested spelling into traversal,
// proof, and identity would mint a second coverage identity for one archive and
// let reconciliation persist the request-cased path.
func TestHermesReconciliationPlanCanonicalizesProfileCase(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("case-insensitive path selection is Windows behavior")
	}
	home := t.TempDir()
	container := filepath.Join(home, ".hermes", "profiles")
	archive := filepath.Join(container, "alpha")
	writeHermesPlanArchive(t, archive)
	shouted := filepath.Join(container, "ALPHA")

	plan := resolveHermesPlan(t, []string{container}, []string{archive, shouted})

	require.Len(t, plan.Scopes, 1,
		"two spellings of one profile must resolve one scope")
	scope := plan.Scopes[0]
	assert.Equal(t, []string{archive}, scope.TraversalRoots,
		"traversal must use the on-disk profile spelling")
	assert.Equal(t, []parser.StoredSourceHintScope{
		{Path: filepath.Join(archive, "state.db"), IncludeVirtualMembers: true},
		{Path: filepath.Join(archive, "sessions")},
	}, scope.PhysicalProofScopes)
	assert.Equal(t, []string{archive, shouted}, scope.RetryRoots,
		"both request spellings must retry against the one scope")
}

// TestHermesReconciliationPlanWidensAnUnownedChildToItsContainer covers every
// request the container cannot resolve to an owned profile. Reconstructing a
// root from the request is what four earlier rounds each got wrong, since it
// puts the caller's casing into proof and lets traversal follow a symlink out
// of the container, and resolving nothing loses the removal entirely. The
// container is the nearest scope spelled entirely from configuration, and it
// proves without covering, so a deleted profile's sources page and a live
// sibling's are stat'd and kept.
func TestHermesReconciliationPlanWidensAnUnownedChildToItsContainer(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, ".hermes", "profiles")
	require.NoError(t, os.MkdirAll(container, 0o755))
	outside := filepath.Join(home, "elsewhere")
	writeHermesPlanArchive(t, outside)
	require.NoError(t, os.WriteFile(
		filepath.Join(container, "notes.txt"), []byte("x"), 0o644))

	requests := map[string]string{
		"removed":         filepath.Join(container, "gone"),
		"not a directory": filepath.Join(container, "notes.txt"),
	}
	link := filepath.Join(container, "alpha")
	if err := os.Symlink(outside, link); err == nil {
		requests["symlink"] = link
	} else {
		t.Logf("symlink creation unavailable, case skipped: %v", err)
	}

	for name, requested := range requests {
		t.Run(name, func(t *testing.T) {
			plan := resolveHermesPlan(t, []string{container}, []string{requested})

			require.Len(t, plan.Scopes, 1)
			scope := plan.Scopes[0]
			assert.Equal(t, []string{container}, scope.TraversalRoots,
				"traversal must be the configured container, never the request")
			assert.Equal(t, []parser.StoredSourceHintScope{{Path: container}},
				scope.PhysicalProofScopes)
			assert.Empty(t, scope.CoverageIdentities,
				"a child request cannot cover the container")
			assert.Equal(t, []string{requested}, scope.RetryRoots)
		})
	}
}

// TestHermesReconciliationPlanKeepsContainerCoverageIndependentOfAnUnownedChild
// pins the two container scopes apart. They share an identity, so keying them
// together would let whichever request arrived first decide whether the batch
// credits coverage.
func TestHermesReconciliationPlanKeepsContainerCoverageIndependentOfAnUnownedChild(
	t *testing.T,
) {
	home := t.TempDir()
	container := filepath.Join(home, ".hermes", "profiles")
	require.NoError(t, os.MkdirAll(container, 0o755))
	removed := filepath.Join(container, "gone")

	plan := resolveHermesPlan(t,
		[]string{container}, []string{removed, container})

	require.Len(t, plan.Scopes, 2)
	var covering int
	for _, scope := range plan.Scopes {
		if len(scope.CoverageIdentities) > 0 {
			covering++
			assert.Equal(t, []string{container}, scope.RetryRoots)
		}
	}
	assert.Equal(t, 1, covering,
		"the container request still credits coverage regardless of order")
}

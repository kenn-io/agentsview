package hermes

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func requireHermesSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
}

// hermesRawResolvedPlanPaths discovers the only source under root and returns
// its validated plan's logical entry paths.
func hermesRawResolvedPlanPaths(t *testing.T, roots ...string) map[string][]string {
	t.Helper()
	p := hermesRawFixtureProvider(t, roots...)
	d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.True(t, d.Complete)
	out := make(map[string][]string, len(d.Sources))
	for _, source := range d.Sources {
		plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), p, source)
		require.NoError(t, err)
		require.True(t, ok)
		paths := make([]string, 0, len(plan.Entries))
		for _, entry := range plan.Entries {
			paths = append(paths, entry.Path)
		}
		out[source.Key] = paths
	}
	return out
}

func TestHermesRawCapturePlanSkipsTranscriptShapedNonFiles(t *testing.T) {
	t.Parallel()
	home := testkit.CanonicalPath(t, t.TempDir())
	createHermesStateDB(t, home)
	writeHermesRawTranscript(t, home, "kept.jsonl")
	sessions := filepath.Join(home, "sessions")
	require.NoError(t, os.Mkdir(filepath.Join(sessions, "backup.jsonl"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(sessions, "session_dir.json"), 0o700))

	plans := hermesRawResolvedPlanPaths(t, home)

	assert.Equal(t, map[string][]string{
		filepath.Join(home, "state.db"): {"sessions/kept.jsonl", "state.db"},
	}, plans, "a directory with a transcript name is ignored, not fatal")
}

func TestHermesRawCapturePlanFollowsLinksOnlyWithinHome(t *testing.T) {
	t.Parallel()
	base := testkit.CanonicalPath(t, t.TempDir())
	home := filepath.Join(base, "home")
	require.NoError(t, os.MkdirAll(home, 0o700))
	createHermesStateDB(t, home)
	writeHermesRawTranscript(t, home, "kept.jsonl")
	sessions := filepath.Join(home, "sessions")
	inside := filepath.Join(home, "archive", "inside.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(inside), 0o700))
	require.NoError(t, os.WriteFile(inside, []byte(`{"role":"user","content":"inside"}`+"\n"), 0o600))
	outside := filepath.Join(base, "elsewhere.jsonl")
	require.NoError(t, os.WriteFile(outside, []byte(`{"role":"user","content":"outside"}`+"\n"), 0o600))
	requireHermesSymlink(t, inside, filepath.Join(sessions, "linked-inside.jsonl"))
	requireHermesSymlink(t, outside, filepath.Join(sessions, "linked-outside.jsonl"))
	requireHermesSymlink(t, filepath.Join(base, "missing.jsonl"), filepath.Join(sessions, "dangling.jsonl"))

	plans := hermesRawResolvedPlanPaths(t, home)

	assert.Equal(t, map[string][]string{
		filepath.Join(home, "state.db"): {"sessions/kept.jsonl", "sessions/linked-inside.jsonl", "state.db"},
	}, plans, "only links resolving inside the home are captured")

	// A home whose only transcript links outside it has nothing to capture
	// and still completes discovery.
	linkOnly := filepath.Join(base, "link-only")
	require.NoError(t, os.MkdirAll(filepath.Join(linkOnly, "sessions"), 0o700))
	requireHermesSymlink(t, outside, filepath.Join(linkOnly, "sessions", "one.jsonl"))
	assert.Empty(t, hermesRawResolvedPlanPaths(t, linkOnly))
}

func TestHermesRawCapturePlanKeepsProfilesIsolatedFromLinks(t *testing.T) {
	t.Parallel()
	container := filepath.Join(testkit.CanonicalPath(t, t.TempDir()), ".hermes", "profiles")
	alpha := filepath.Join(container, "alpha")
	beta := filepath.Join(container, "beta")
	writeHermesRawTranscript(t, alpha, "own.jsonl")
	betaFile := writeHermesRawTranscript(t, beta, "secret.jsonl")
	requireHermesSymlink(t, betaFile, filepath.Join(alpha, "sessions", "borrowed.jsonl"))

	plans := hermesRawResolvedPlanPaths(t, container)

	assert.Equal(t, map[string][]string{
		filepath.Join(alpha, "state.db"): {"sessions/own.jsonl"},
		filepath.Join(beta, "state.db"):  {"sessions/secret.jsonl"},
	}, plans, "a link into a sibling profile is not captured by the linking profile")
}

func TestHermesRawCapturePlanLinkedSessionsDirectory(t *testing.T) {
	t.Run("inside the home", func(t *testing.T) {
		home := testkit.CanonicalPath(t, t.TempDir())
		createHermesStateDB(t, home)
		store := filepath.Join(home, "transcript-store")
		require.NoError(t, os.MkdirAll(store, 0o700))
		transcript := filepath.Join(store, "one.jsonl")
		require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","content":"Hello"}`+"\n"), 0o600))
		requireHermesSymlink(t, store, filepath.Join(home, "sessions"))
		p := hermesRawFixtureProvider(t, home)

		plans := hermesRawResolvedPlanPaths(t, home)
		key := filepath.Join(home, "state.db")
		assert.Equal(t, map[string][]string{key: {"sessions/one.jsonl", "state.db"}}, plans)

		// Watch events report the linked spelling or its resolved target.
		for _, changed := range []string{filepath.Join(home, "sessions", "one.jsonl"), transcript} {
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), p, parser.ChangedPathRequest{Path: changed, WatchRoot: home})
			require.NoError(t, err)
			require.Len(t, sources, 1, changed)
			assert.Equal(t, key, sources[0].Key)
		}
	})
	// Raw sync gives a home whose sessions link points outside it as the home
	// itself, so only the home's database is captured and nothing outside is
	// adopted or routed. The provider is given the home, so the target's name
	// cannot reach any branch here.
	t.Run("outside the home", func(t *testing.T) {
		base := testkit.CanonicalPath(t, t.TempDir())
		home := filepath.Join(base, "home")
		require.NoError(t, os.MkdirAll(home, 0o700))
		createHermesStateDB(t, home)
		other := filepath.Join(base, "other")
		require.NoError(t, os.MkdirAll(other, 0o700))
		createHermesStateDB(t, other)
		target := filepath.Join(other, "transcript-store")
		require.NoError(t, os.MkdirAll(target, 0o700))
		outside := filepath.Join(target, "one.jsonl")
		require.NoError(t, os.WriteFile(outside, []byte("{}\n"), 0o600))
		sessions := filepath.Join(home, "sessions")
		requireHermesSymlink(t, target, sessions)
		anchor := filepath.Join(home, "state.db")

		p := hermesRawFixtureProvider(t, home)
		d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
		assert.False(t, d.Complete, "an external sessions target needs its own configured root")
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		assert.Contains(t, incomplete.Reason, "add "+target+" to hermes_sessions_dirs")
		require.Len(t, d.Sources, 1, "the home still captures")
		assert.Equal(t, anchor, d.Sources[0].Key)
		plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, plan.Entries, 1)
		assert.Equal(t, "state.db", plan.Entries[0].Path)

		changed, err := parser.RawCaptureSourcesForChangedPath(t.Context(), p, parser.ChangedPathRequest{Path: anchor, WatchRoot: home})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, anchor, changed[0].Key)
		for _, path := range []string{outside, filepath.Join(other, "state.db")} {
			changed, err := parser.RawCaptureSourcesForChangedPath(t.Context(), p, parser.ChangedPathRequest{Path: path, WatchRoot: sessions})
			require.NoError(t, err)
			assert.Empty(t, changed, "%s is outside the home", path)
		}
	})
}

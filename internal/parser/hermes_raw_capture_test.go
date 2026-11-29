package parser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func hermesRawFixtureProvider(t *testing.T, roots ...string) Provider {
	t.Helper()
	p, ok := NewProvider(AgentHermes, ProviderConfig{Roots: roots})
	require.True(t, ok)
	return p
}

func writeHermesRawTranscript(t *testing.T, home, name string) string {
	t.Helper()
	file := filepath.Join(home, "sessions", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, []byte(`{"role":"user","content":"Hello"}`+"\n"), 0o600))
	return file
}

func TestHermesRawCaptureCompleteHomeAndStableAnchor(t *testing.T) {
	root := t.TempDir()
	writeHermesRawTranscript(t, root, "one.jsonl")
	writeHermesRawTranscript(t, root, "session_one.json")
	require.NoError(t, os.WriteFile(filepath.Join(root, "credentials.json"), []byte("private"), 0o600))
	p := hermesRawFixtureProvider(t, root)
	discover := func() SourceRef {
		d, err := DiscoverRawCaptureSources(t.Context(), p)
		require.NoError(t, err)
		require.True(t, d.Complete)
		require.Len(t, d.Sources, 1)
		return d.Sources[0]
	}
	first := discover()
	canonical := canonicalRawCaptureTestPath(t, root)
	assert.Equal(t, filepath.Join(canonical, "state.db"), first.Key)
	plan, ok, err := ResolveRawCapturePlan(t.Context(), p, first)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, canonical, plan.ConfiguredRoot)
	assert.Equal(t, canonical, plan.CaptureRoot)
	assert.Empty(t, plan.SnapshotPath)
	var paths []string
	for _, e := range plan.Entries {
		paths = append(paths, e.Path)
		assert.False(t, e.Appendable)
	}
	assert.Equal(t, []string{"sessions/one.jsonl", "sessions/session_one.json"}, paths)
	createHermesStateDB(t, root)
	after := discover()
	assert.Equal(t, first.Key, after.Key)
	plan, ok, err = ResolveRawCapturePlan(t.Context(), p, after)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "state.db", plan.SnapshotPath)
	require.Len(t, plan.Entries, 3)
	require.NoError(t, os.Remove(filepath.Join(root, "state.db")))
	require.NoError(t, os.Remove(filepath.Join(root, "sessions", "one.jsonl")))
	assert.Equal(t, first.Key, discover().Key)
}

func TestHermesRawCaptureRootAliasesAndFirstOwner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		roots []string
		owner string
	}{
		{"home", []string{"."}, "."},
		{"sessions", []string{"sessions"}, "sessions"},
		{"database", []string{"state.db"}, "."},
		{"overlap home first", []string{".", "sessions"}, "."},
		{"overlap sessions first", []string{"sessions", "."}, "sessions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeHermesRawTranscript(t, root, "one.jsonl")
			createHermesStateDB(t, root)
			var roots []string
			for _, r := range tc.roots {
				roots = append(roots, filepath.Join(root, r))
			}
			p := hermesRawFixtureProvider(t, roots...)
			d, err := DiscoverRawCaptureSources(t.Context(), p)
			require.NoError(t, err)
			require.True(t, d.Complete)
			require.Len(t, d.Sources, 1)
			plan, ok, err := ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, canonicalRawCaptureTestPath(t, filepath.Join(root, tc.owner)), plan.ConfiguredRoot)
			assert.Equal(t, canonicalRawCaptureTestPath(t, root), plan.CaptureRoot)
			configured := p.(interface{ ConfiguredRoots() []string }).ConfiguredRoots()
			assert.Equal(t, filepath.Clean(filepath.Join(root, tc.owner)), configured[0])
		})
	}
}

func TestHermesRawCaptureProfilesAndEvents(t *testing.T) {
	container := filepath.Join(t.TempDir(), ".hermes", "profiles")
	first := filepath.Join(container, "first")
	second := filepath.Join(container, "second")
	firstFile := writeHermesRawTranscript(t, first, "same.jsonl")
	writeHermesRawTranscript(t, second, "same.jsonl")
	p := hermesRawFixtureProvider(t, container)
	d, err := DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.True(t, d.Complete)
	require.Len(t, d.Sources, 2)
	assert.NotEqual(t, d.Sources[0].Key, d.Sources[1].Key)
	for _, s := range d.Sources {
		plan, ok, err := ResolveRawCapturePlan(t.Context(), p, s)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, canonicalRawCaptureTestPath(t, container), plan.ConfiguredRoot)
	}
	for _, event := range []string{firstFile, filepath.Join(first, "state.db-wal"), filepath.Join(first, "state.db-shm"), filepath.Join(first, "state.db-journal"), first} {
		sources, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{Path: event, WatchRoot: container})
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, filepath.Join(canonicalRawCaptureTestPath(t, first), "state.db"), sources[0].Key)
	}
	unrelated, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{Path: filepath.Join(first, "config.yaml"), WatchRoot: container})
	require.NoError(t, err)
	assert.Empty(t, unrelated)
	writeHermesRawTranscript(t, filepath.Join(container, "new-profile"), "same.jsonl")
	d, err = DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.Len(t, d.Sources, 3)
}

func TestHermesRawCaptureFlatTranscriptRoot(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "flat.jsonl")
	require.NoError(t, os.WriteFile(file, []byte("{}\n"), 0o600))
	p := hermesRawFixtureProvider(t, root)
	d, err := DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.Len(t, d.Sources, 1)
	plan, ok, err := ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "sessions/flat.jsonl", plan.Entries[0].Path)
	assert.Equal(t, canonicalRawCaptureTestPath(t, file), plan.Entries[0].LocalPath)
}

// A bare .../sessions root is its parent home's transcript directory. When it
// holds its own database the spelling is ambiguous, so it is refused instead
// of guessing an identity from contents that can change.
func TestHermesRawCaptureBareSessionsRootWithOwnDatabaseIsRefused(t *testing.T) {
	parent := canonicalRawCaptureTestPath(t, t.TempDir())
	home := filepath.Join(parent, "sessions")
	writeHermesRawTranscript(t, home, "one.jsonl")
	createHermesStateDB(t, home)
	createHermesStateDB(t, parent)
	p := hermesRawFixtureProvider(t, home)

	d, err := DiscoverRawCaptureSources(t.Context(), p)
	assert.False(t, d.Complete)
	var incomplete DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	assert.Contains(t, incomplete.Reason, "configure "+filepath.Join(home, "state.db"))
	assert.Empty(t, d.Sources, "neither the sessions directory nor its parent is captured")

	changed, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{
		Path: filepath.Join(home, "state.db-wal"), WatchRoot: home,
	})
	require.NoError(t, err)
	assert.Empty(t, changed)
}

// An explicit .../state.db names its directory as the home whether the
// database is present, missing or back, and never adopts a parent database.
func TestHermesRawCaptureExplicitStateDBKeepsHomeIdentity(t *testing.T) {
	parent := canonicalRawCaptureTestPath(t, t.TempDir())
	home := filepath.Join(parent, "sessions")
	require.NoError(t, os.MkdirAll(home, 0o700))
	createHermesStateDB(t, parent) // decoy
	anchor := filepath.Join(home, "state.db")
	p := hermesRawFixtureProvider(t, anchor)

	assertHome := func(t *testing.T, wantEntries []string) {
		t.Helper()
		d, err := DiscoverRawCaptureSources(t.Context(), p)
		require.NoError(t, err)
		require.True(t, d.Complete)
		require.Len(t, d.Sources, 1)
		assert.Equal(t, anchor, d.Sources[0].Key)
		plan, ok, err := ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, home, plan.CaptureRoot)
		var paths []string
		for _, entry := range plan.Entries {
			paths = append(paths, entry.Path)
			assert.NotEqual(t, filepath.Join(parent, "state.db"), entry.LocalPath)
		}
		assert.Equal(t, wantEntries, paths)
		changed, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{
			Path: filepath.Join(home, "sessions", "one.jsonl"), WatchRoot: filepath.Join(home, "sessions"),
		})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, anchor, changed[0].Key)
	}

	writeHermesRawTranscript(t, home, "one.jsonl")
	createHermesStateDB(t, home)
	t.Run("present", func(t *testing.T) { assertHome(t, []string{"sessions/one.jsonl", "state.db"}) })
	require.NoError(t, os.Remove(anchor))
	t.Run("missing", func(t *testing.T) { assertHome(t, []string{"sessions/one.jsonl"}) })
	createHermesStateDB(t, home)
	t.Run("returning", func(t *testing.T) { assertHome(t, []string{"sessions/one.jsonl", "state.db"}) })

	watchProvider, ok := p.(interface {
		WatchPlan(context.Context) (WatchPlan, error)
	})
	require.True(t, ok)
	watchPlan, err := watchProvider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, watchPlan.Roots, 2)
	assert.Equal(t, home, watchPlan.Roots[0].Path)
	assert.Equal(t, filepath.Join(home, "sessions"), watchPlan.Roots[1].Path)
}

func TestHermesRawCaptureIncompleteAndInterrupted(t *testing.T) {
	t.Run("missing configured root", func(t *testing.T) {
		missingRoot := filepath.Join(t.TempDir(), "missing")
		healthyRoot := t.TempDir()
		writeHermesRawTranscript(t, healthyRoot, "healthy.jsonl")
		d, err := DiscoverRawCaptureSources(
			t.Context(), hermesRawFixtureProvider(t, missingRoot, healthyRoot),
		)
		assert.False(t, d.Complete)
		var incomplete DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		require.Len(t, d.Sources, 1,
			"discovery must continue through a healthy configured root")
		assert.Equal(t, filepath.Join(canonicalRawCaptureTestPath(t, healthyRoot), "state.db"), d.Sources[0].Key)
	})
	t.Run("empty existing root", func(t *testing.T) {
		d, err := DiscoverRawCaptureSources(t.Context(), hermesRawFixtureProvider(t, t.TempDir()))
		require.NoError(t, err)
		assert.True(t, d.Complete)
		assert.Empty(t, d.Sources)
	})
	t.Run("yield", func(t *testing.T) {
		root := t.TempDir()
		writeHermesRawTranscript(t, root, "one.jsonl")
		sentinel := errors.New("stop yield")
		complete, err := StreamRawCaptureSources(t.Context(), hermesRawFixtureProvider(t, root), func(SourceRef) error { return sentinel })
		require.ErrorIs(t, err, sentinel)
		assert.False(t, complete)
	})
	t.Run("progress", func(t *testing.T) {
		root := t.TempDir()
		for _, name := range []string{"one.jsonl", "two.jsonl", "three.jsonl"} {
			writeHermesRawTranscript(t, root, name)
		}
		steps := 0
		sentinel := errors.New("pause scan")
		ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error {
			steps++
			if steps == 3 {
				return sentinel
			}
			return nil
		})
		complete, err := StreamRawCaptureSources(ctx, hermesRawFixtureProvider(t, root), func(SourceRef) error { return nil })
		require.ErrorIs(t, err, sentinel)
		assert.False(t, complete)
		assert.Equal(t, 3, steps)
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		d, err := DiscoverRawCaptureSources(ctx, hermesRawFixtureProvider(t, t.TempDir()))
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, d.Complete)
	})
	t.Run("unsafe companion", func(t *testing.T) {
		root := t.TempDir()
		file := writeHermesRawTranscript(t, root, "one.jsonl")
		external := filepath.Join(t.TempDir(), "external.jsonl")
		require.NoError(t, os.WriteFile(external, []byte("{}"), 0o600))
		require.NoError(t, os.Remove(file))
		if err := os.Symlink(external, file); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		// A companion linked outside the home is not captured and does not
		// fail the home; external transcripts need their own configured root.
		d, err := DiscoverRawCaptureSources(t.Context(), hermesRawFixtureProvider(t, root))
		require.NoError(t, err)
		assert.True(t, d.Complete)
		assert.Empty(t, d.Sources)
	})
}

func TestHermesRawSnapshotFanoutMatchesLocalDiscovery(t *testing.T) {
	root := t.TempDir()
	createHermesStateDB(t, root)
	writeHermesRawTranscript(t, root, "orphan.jsonl")
	p := hermesRawFixtureProvider(t, root)
	local, err := p.Discover(t.Context())
	require.NoError(t, err)
	d, err := DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.Len(t, d.Sources, 1)
	hosted, ok, err := ResolveRawSnapshotSessions(t.Context(), p, d.Sources[0])
	require.NoError(t, err)
	require.True(t, ok)
	keys := func(sources []SourceRef) []string {
		var out []string
		for _, source := range sources {
			out = append(out, hermesRawEventPath(source.Key))
		}
		slices.Sort(out)
		return out
	}
	assert.Equal(t, keys(local), keys(hosted))
}

func TestHermesRawChangedPathIgnoresUnrelatedInvalidProfile(t *testing.T) {
	container := filepath.Join(t.TempDir(), ".hermes", "profiles")
	file := writeHermesRawTranscript(t, filepath.Join(container, "alpha"), "one.jsonl")
	other := filepath.Join(container, "beta")
	require.NoError(t, os.Mkdir(other, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(other, "sessions"), []byte("invalid directory"), 0o600))
	p := hermesRawFixtureProvider(t, container)
	sources, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{Path: file, WatchRoot: container})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, hermesRawEventPath(filepath.Join(container, "alpha", "state.db")), sources[0].Key)
}

func TestHermesRawProfilesAliasKeepsContainerSemantics(t *testing.T) {
	container := filepath.Join(t.TempDir(), ".hermes", "profiles")
	require.NoError(t, os.MkdirAll(filepath.Dir(container), 0o700))
	target := t.TempDir()
	writeHermesRawTranscript(t, filepath.Join(target, "alpha"), "one.jsonl")
	writeHermesRawTranscript(t, filepath.Join(target, "beta"), "two.jsonl")
	if err := os.Symlink(target, container); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	p := hermesRawFixtureProvider(t, container)
	d, err := DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.True(t, d.Complete)
	require.Len(t, d.Sources, 2)
	for _, source := range d.Sources {
		assert.Equal(t, hermesRawEventPath(target), source.ConfiguredRoot)
	}
}

func TestHermesRawCaptureSessionsSymlinkDiscoveryAndEvents(t *testing.T) {
	configuredHome := t.TempDir()
	canonicalHome := t.TempDir()
	transcript := writeHermesRawTranscript(t, canonicalHome, "one.jsonl")
	configuredSessions := filepath.Join(configuredHome, "sessions")
	if err := os.Symlink(filepath.Join(canonicalHome, "sessions"), configuredSessions); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	p := hermesRawFixtureProvider(t, configuredSessions)

	discovered, err := DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.True(t, discovered.Complete)
	require.Len(t, discovered.Sources, 1)
	source := discovered.Sources[0]

	canonicalHome = canonicalRawCaptureTestPath(t, canonicalHome)
	assert.Equal(t, filepath.Join(canonicalHome, "state.db"), source.Key)
	plan, ok, err := ResolveRawCapturePlan(t.Context(), p, source)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, canonicalHome, plan.CaptureRoot)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "sessions/one.jsonl", plan.Entries[0].Path)
	assert.Equal(t, canonicalRawCaptureTestPath(t, transcript), plan.Entries[0].LocalPath)

	watchProvider, ok := p.(interface {
		WatchPlan(context.Context) (WatchPlan, error)
	})
	require.True(t, ok)
	watchPlan, err := watchProvider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, watchPlan.Roots, 2)
	assert.Equal(t, canonicalHome, watchPlan.Roots[0].Path)
	assert.Equal(t, filepath.Join(canonicalHome, "sessions"), watchPlan.Roots[1].Path)

	for _, changedPath := range []string{
		filepath.Join(canonicalHome, "state.db"),
		filepath.Join(canonicalHome, "state.db-wal"),
	} {
		changed, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{
			Path: changedPath, WatchRoot: canonicalHome,
		})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, source.Key, changed[0].Key)
	}

	events, err := RawCaptureSourcesForChangedPath(
		t.Context(), p,
		ChangedPathRequest{
			Path:      filepath.Join(canonicalHome, "sessions", "one.jsonl"),
			WatchRoot: filepath.Join(canonicalHome, "sessions"),
		},
	)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, source.Key, events[0].Key)
}

func TestHermesRawCaptureSessionsSymlinkToFlatTranscriptRoot(t *testing.T) {
	configuredHome := t.TempDir()
	flatRoot := filepath.Join(t.TempDir(), "transcript-store")
	require.NoError(t, os.MkdirAll(flatRoot, 0o700))
	file := filepath.Join(flatRoot, "one.jsonl")
	require.NoError(t, os.WriteFile(file, []byte(`{"role":"user","content":"Hello"}`+"\n"), 0o600))
	configuredSessions := filepath.Join(configuredHome, "sessions")
	if err := os.Symlink(flatRoot, configuredSessions); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	p := hermesRawFixtureProvider(t, configuredSessions)

	d, err := DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.True(t, d.Complete)
	require.Len(t, d.Sources, 1)
	canonical := canonicalRawCaptureTestPath(t, flatRoot)
	assert.Equal(t, filepath.Join(canonical, "state.db"), d.Sources[0].Key)

	plan, ok, err := ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, canonical, plan.CaptureRoot)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "sessions/one.jsonl", plan.Entries[0].Path)
	assert.Equal(t, canonicalRawCaptureTestPath(t, file), plan.Entries[0].LocalPath)

	watchProvider, ok := p.(interface {
		WatchPlan(context.Context) (WatchPlan, error)
	})
	require.True(t, ok)
	watchPlan, err := watchProvider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, watchPlan.Roots, 1)
	assert.Equal(t, canonical, watchPlan.Roots[0].Path)
	assert.True(t, watchPlan.Roots[0].Recursive)

	local, err := p.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, local, 1)
	rebound, ok, err := ResolveRawSnapshotSessions(t.Context(), p, d.Sources[0])
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, rebound, 1)
	keys := func(sources []SourceRef) []string {
		out := make([]string, 0, len(sources))
		for _, source := range sources {
			out = append(out, hermesRawEventPath(source.Key))
		}
		slices.Sort(out)
		return out
	}
	assert.Equal(t, keys(local), keys(rebound))

	changed, err := RawCaptureSourcesForChangedPath(t.Context(), p, ChangedPathRequest{
		Path: filepath.Join(canonical, "one.jsonl"), WatchRoot: canonical,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, d.Sources[0].Key, changed[0].Key)
}

func TestHermesRawChangedPathWorkDoesNotGrowWithOtherProfiles(t *testing.T) {
	var steps []int
	for _, count := range []int{1, 256} {
		container := filepath.Join(t.TempDir(), ".hermes", "profiles")
		file := writeHermesRawTranscript(t, filepath.Join(container, "target"), "one.jsonl")
		for i := range count {
			writeHermesRawTranscript(t, filepath.Join(container, "unrelated"), fmt.Sprintf("session-%d.jsonl", i))
		}
		calls := 0
		ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error { calls++; return nil })
		sources, err := RawCaptureSourcesForChangedPath(ctx, hermesRawFixtureProvider(t, container), ChangedPathRequest{Path: file, WatchRoot: container})
		require.NoError(t, err)
		require.Len(t, sources, 1)
		steps = append(steps, calls)
	}
	assert.Equal(t, []int{1, 1}, steps)
}

// Local changed-path routing matches watch roots by prefix, so a home reached
// through a symlinked ancestor (such as macOS /var) keeps its spelling.
func TestHermesWatchPlanKeepsSpellingUnderSymlinkedAncestor(t *testing.T) {
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(t.TempDir(), alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	home := filepath.Join(alias, "home")
	sessions := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	createHermesStateDB(t, home)
	p := hermesRawFixtureProvider(t, sessions)

	watchProvider, ok := p.(interface {
		WatchPlan(context.Context) (WatchPlan, error)
	})
	require.True(t, ok)
	watchPlan, err := watchProvider.WatchPlan(t.Context())
	require.NoError(t, err)
	paths := make([]string, 0, len(watchPlan.Roots))
	for _, root := range watchPlan.Roots {
		paths = append(paths, root.Path)
	}
	assert.Equal(t, []string{home, sessions}, paths)

	changed, err := p.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path: filepath.Join(home, "state.db"), EventKind: "write", WatchRoot: home,
	})
	require.NoError(t, err)
	assert.Len(t, changed, 1)
}

package hermes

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
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func hermesRawFixtureProvider(t *testing.T, roots ...string) parser.Provider {
	t.Helper()
	p, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: roots})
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
	t.Parallel()
	root := t.TempDir()
	writeHermesRawTranscript(t, root, "one.jsonl")
	writeHermesRawTranscript(t, root, "session_one.json")
	require.NoError(t, os.WriteFile(filepath.Join(root, "credentials.json"), []byte("private"), 0o600))
	p := hermesRawFixtureProvider(t, root)
	discover := func() parser.SourceRef {
		d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
		require.NoError(t, err)
		require.True(t, d.Complete)
		require.Len(t, d.Sources, 1)
		return d.Sources[0]
	}
	first := discover()
	canonical := testkit.CanonicalPath(t, root)
	assert.Equal(t, filepath.Join(canonical, "state.db"), first.Key)
	plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), p, first)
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
	plan, ok, err = parser.ResolveRawCapturePlan(t.Context(), p, after)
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
			d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
			require.NoError(t, err)
			require.True(t, d.Complete)
			require.Len(t, d.Sources, 1)
			plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, testkit.CanonicalPath(t, filepath.Join(root, tc.owner)), plan.ConfiguredRoot)
			assert.Equal(t, testkit.CanonicalPath(t, root), plan.CaptureRoot)
			configured := p.(interface{ ConfiguredRoots() []string }).ConfiguredRoots()
			assert.Equal(t, filepath.Clean(filepath.Join(root, tc.owner)), configured[0])
		})
	}
}

func TestHermesRawCaptureProfilesAndEvents(t *testing.T) {
	t.Parallel()
	container := filepath.Join(t.TempDir(), ".hermes", "profiles")
	first := filepath.Join(container, "first")
	second := filepath.Join(container, "second")
	firstFile := writeHermesRawTranscript(t, first, "same.jsonl")
	writeHermesRawTranscript(t, second, "same.jsonl")
	p := hermesRawFixtureProvider(t, container)
	d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.True(t, d.Complete)
	require.Len(t, d.Sources, 2)
	assert.NotEqual(t, d.Sources[0].Key, d.Sources[1].Key)
	for _, s := range d.Sources {
		plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), p, s)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, testkit.CanonicalPath(t, container), plan.ConfiguredRoot)
	}
	for _, event := range []string{firstFile, filepath.Join(first, "state.db-wal"), filepath.Join(first, "state.db-shm"), filepath.Join(first, "state.db-journal"), first} {
		sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), p, parser.ChangedPathRequest{Path: event, WatchRoot: container})
		require.NoError(t, err)
		require.Len(t, sources, 1)
		assert.Equal(t, filepath.Join(testkit.CanonicalPath(t, first), "state.db"), sources[0].Key)
	}
	unrelated, err := parser.RawCaptureSourcesForChangedPath(t.Context(), p, parser.ChangedPathRequest{Path: filepath.Join(first, "config.yaml"), WatchRoot: container})
	require.NoError(t, err)
	assert.Empty(t, unrelated)
	writeHermesRawTranscript(t, filepath.Join(container, "new-profile"), "same.jsonl")
	d, err = parser.DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.Len(t, d.Sources, 3)
}

func TestHermesRawCaptureFlatTranscriptRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	file := filepath.Join(root, "flat.jsonl")
	require.NoError(t, os.WriteFile(file, []byte("{}\n"), 0o600))
	p := hermesRawFixtureProvider(t, root)
	d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.Len(t, d.Sources, 1)
	plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "sessions/flat.jsonl", plan.Entries[0].Path)
	assert.Equal(t, testkit.CanonicalPath(t, file), plan.Entries[0].LocalPath)
}

// A bare .../sessions root is its parent home's transcript directory. When it
// holds its own database the spelling is ambiguous, so it is refused instead
// of guessing an identity from contents that can change.
func TestHermesRawCaptureBareSessionsRootWithOwnDatabaseIsRefused(t *testing.T) {
	t.Parallel()
	parent := testkit.CanonicalPath(t, t.TempDir())
	home := filepath.Join(parent, "sessions")
	writeHermesRawTranscript(t, home, "one.jsonl")
	createHermesStateDB(t, home)
	createHermesStateDB(t, parent)
	p := hermesRawFixtureProvider(t, home)

	d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
	assert.False(t, d.Complete)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	assert.Contains(t, incomplete.Reason, "configure "+filepath.Join(home, "state.db"))
	assert.Empty(t, d.Sources, "neither the sessions directory nor its parent is captured")

	changed, err := parser.RawCaptureSourcesForChangedPath(t.Context(), p, parser.ChangedPathRequest{
		Path: filepath.Join(home, "state.db-wal"), WatchRoot: home,
	})
	require.NoError(t, err)
	assert.Empty(t, changed)
}

// An explicit .../state.db names its directory as the home whether the
// database is present, missing or back, and never adopts a parent database.
func TestHermesRawCaptureExplicitStateDBKeepsHomeIdentity(t *testing.T) {
	parent := testkit.CanonicalPath(t, t.TempDir())
	home := filepath.Join(parent, "sessions")
	require.NoError(t, os.MkdirAll(home, 0o700))
	createHermesStateDB(t, parent) // decoy
	anchor := filepath.Join(home, "state.db")
	p := hermesRawFixtureProvider(t, anchor)

	assertHome := func(t *testing.T, wantEntries []string) {
		t.Helper()
		d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
		require.NoError(t, err)
		require.True(t, d.Complete)
		require.Len(t, d.Sources, 1)
		assert.Equal(t, anchor, d.Sources[0].Key)
		plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), p, d.Sources[0])
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, home, plan.CaptureRoot)
		var paths []string
		for _, entry := range plan.Entries {
			paths = append(paths, entry.Path)
			assert.NotEqual(t, filepath.Join(parent, "state.db"), entry.LocalPath)
		}
		assert.Equal(t, wantEntries, paths)
		changed, err := parser.RawCaptureSourcesForChangedPath(t.Context(), p, parser.ChangedPathRequest{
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
		WatchPlan(context.Context) (parser.WatchPlan, error)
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
		d, err := parser.DiscoverRawCaptureSources(
			t.Context(), hermesRawFixtureProvider(t, missingRoot, healthyRoot),
		)
		assert.False(t, d.Complete)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		require.Len(t, d.Sources, 1,
			"discovery must continue through a healthy configured root")
		assert.Equal(t, filepath.Join(testkit.CanonicalPath(t, healthyRoot), "state.db"), d.Sources[0].Key)
	})
	t.Run("fatal transcript discovery after partial root", func(t *testing.T) {
		base := testkit.CanonicalPath(t, t.TempDir())
		missing := filepath.Join(base, "missing")
		broken := filepath.Join(base, "broken")
		healthy := filepath.Join(base, "healthy")
		writeHermesRawTranscript(t, broken, "broken.jsonl")
		writeHermesRawTranscript(t, healthy, "healthy.jsonl")
		fatal := errors.New("unexpected transcript read failure")
		ctx := parser.WithStreamingDirectoryReader(t.Context(), func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
			if dir == filepath.Join(broken, "sessions") {
				return fatal
			}
			return parser.StreamDirectoryEntriesDirect(ctx, dir, yield)
		})

		d, err := parser.DiscoverRawCaptureSources(ctx, hermesRawFixtureProvider(t, missing, broken, healthy))
		require.ErrorIs(t, err, fatal)
		assert.False(t, parser.OnlyRawCaptureOmissions(err))
		// Watch retries any error that carries DiscoveryIncompleteError, so
		// the missing root before the failure must not make it recoverable.
		_, incomplete := errors.AsType[parser.DiscoveryIncompleteError](err)
		assert.False(t, incomplete, "an earlier incomplete root must not hide the fatal failure from watch")
		assert.False(t, d.Complete)
		assert.Empty(t, d.Sources, "a fatal planning error stops discovery before later roots")
	})
	t.Run("empty existing root", func(t *testing.T) {
		d, err := parser.DiscoverRawCaptureSources(t.Context(), hermesRawFixtureProvider(t, t.TempDir()))
		require.NoError(t, err)
		assert.True(t, d.Complete)
		assert.Empty(t, d.Sources)
	})
	t.Run("yield", func(t *testing.T) {
		root := t.TempDir()
		writeHermesRawTranscript(t, root, "one.jsonl")
		sentinel := errors.New("stop yield")
		complete, err := parser.StreamRawCaptureSources(t.Context(), hermesRawFixtureProvider(t, root), func(parser.SourceRef) error { return sentinel })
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
		ctx := parser.WithRawCaptureDiscoveryProgress(t.Context(), func() error {
			steps++
			if steps == 3 {
				return sentinel
			}
			return nil
		})
		complete, err := parser.StreamRawCaptureSources(ctx, hermesRawFixtureProvider(t, root), func(parser.SourceRef) error { return nil })
		require.ErrorIs(t, err, sentinel)
		assert.False(t, complete)
		assert.Equal(t, 3, steps)
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		d, err := parser.DiscoverRawCaptureSources(ctx, hermesRawFixtureProvider(t, t.TempDir()))
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, d.Complete)
	})
}

func TestHermesRawSnapshotFanoutMatchesLocalDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createHermesStateDB(t, root)
	writeHermesRawTranscript(t, root, "orphan.jsonl")
	p := hermesRawFixtureProvider(t, root)
	local, err := p.Discover(t.Context())
	require.NoError(t, err)
	d, err := parser.DiscoverRawCaptureSources(t.Context(), p)
	require.NoError(t, err)
	require.Len(t, d.Sources, 1)
	hosted, ok, err := parser.ResolveRawSnapshotSessions(t.Context(), p, d.Sources[0])
	require.NoError(t, err)
	require.True(t, ok)
	keys := func(sources []parser.SourceRef) []string {
		var out []string
		for _, source := range sources {
			out = append(out, hermesRawEventPath(source.Key))
		}
		slices.Sort(out)
		return out
	}
	assert.Equal(t, keys(local), keys(hosted))
}

func TestHermesRawChangedPathWorkDoesNotGrowWithOtherProfiles(t *testing.T) {
	t.Parallel()
	var steps []int
	for _, count := range []int{1, 256} {
		container := filepath.Join(t.TempDir(), ".hermes", "profiles")
		file := writeHermesRawTranscript(t, filepath.Join(container, "target"), "one.jsonl")
		for i := range count {
			writeHermesRawTranscript(t, filepath.Join(container, "unrelated"), fmt.Sprintf("session-%d.jsonl", i))
		}
		calls := 0
		ctx := parser.WithRawCaptureDiscoveryProgress(t.Context(), func() error { calls++; return nil })
		sources, err := parser.RawCaptureSourcesForChangedPath(ctx, hermesRawFixtureProvider(t, container), parser.ChangedPathRequest{Path: file, WatchRoot: container})
		require.NoError(t, err)
		require.Len(t, sources, 1)
		steps = append(steps, calls)
	}
	assert.Equal(t, []int{1, 1}, steps)
}

// Local changed-path routing matches watch roots by prefix, so a home reached
// through a symlinked ancestor (such as macOS /var) keeps its spelling.
func TestHermesWatchPlanKeepsSpellingUnderSymlinkedAncestor(t *testing.T) {
	t.Parallel()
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
		WatchPlan(context.Context) (parser.WatchPlan, error)
	})
	require.True(t, ok)
	watchPlan, err := watchProvider.WatchPlan(t.Context())
	require.NoError(t, err)
	paths := make([]string, 0, len(watchPlan.Roots))
	for _, root := range watchPlan.Roots {
		paths = append(paths, root.Path)
	}
	assert.Equal(t, []string{home, sessions}, paths)

	changed, err := p.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: filepath.Join(home, "state.db"), EventKind: "write", WatchRoot: home,
	})
	require.NoError(t, err)
	assert.Len(t, changed, 1)
}

func TestHermesRawClientHomePreservesWindowsVolumeRoots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sourcePath string
		want       string
	}{
		{`C:\state.db`, `C:\`},
		{`C:\sessions\cron_job-a_20261007_120000.jsonl`, `C:\`},
		{`C:\cron_job-a_20261007_120000.jsonl`, `C:\`},
		{`C:\Users\fixture\hermes\state.db`, `C:\Users\fixture\hermes`},
		{`\\server\share\state.db`, `\\server\share\`},
		{`\\server\share\sessions\cron_job-a_20261007_120000.jsonl`, `\\server\share\`},
		{`\\server\share\hermes\state.db`, `\\server\share\hermes`},
		{`/fixture/hermes/state.db`, `/fixture/hermes`},
		{`/\fixture/hermes/state.db`, `/fixture/hermes`},
		{`/state.db`, `/`},
		{`/sessions/cron_job-a_20261007_120000.jsonl`, `/`},
	} {
		assert.Equal(t, tc.want, hermesRawClientHome(tc.sourcePath), tc.sourcePath)
	}
}

func TestHermesRawCaptureSkipsUnreadableHome(t *testing.T) {
	base := testkit.CanonicalPath(t, t.TempDir())
	locked, healthy := filepath.Join(base, "locked"), filepath.Join(base, "healthy")
	writeHermesRawTranscript(t, healthy, "healthy.jsonl")
	writeHermesRawTranscript(t, locked, "locked.jsonl")
	testkit.LockDir(t, filepath.Join(locked, "sessions"))
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), hermesRawFixtureProvider(t, locked, healthy))
	assert.True(t, parser.OnlyRawCaptureOmissions(err), "%v", err)
	assert.False(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	assert.Equal(t, filepath.Join(healthy, "state.db"), discovery.Sources[0].Key)
}

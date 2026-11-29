package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/hermesfixture"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawwatch"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

// loadHermesRootConfig writes a config.toml naming root as the only Hermes
// root and loads it through the same loader the raw-sync commands use.
func loadHermesRootConfig(t *testing.T, root string) config.Config {
	t.Helper()
	return loadHermesRootsConfig(t, root)
}

func loadHermesRootsConfig(t *testing.T, roots ...string) config.Config {
	t.Helper()
	dataDir := testDataDir(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HERMES_SESSIONS_DIR", "")
	quoted := make([]string, 0, len(roots))
	for _, root := range roots {
		quoted = append(quoted, strconv.Quote(root))
	}
	body := "hermes_sessions_dirs = [" + strings.Join(quoted, ", ") + "]\n"
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(body), 0o600))
	cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	require.NoError(t, err)
	return cfg
}

func writeHermesProfileState(t *testing.T, profile, sessionID string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(profile, 0o700))
	state := hermesfixture.OpenState(t, profile)
	_, err := state.ExecContext(t.Context(), `INSERT INTO sessions (id, source, started_at) VALUES (?, 'cli', 1778767200)`, sessionID)
	require.NoError(t, err)
	require.NoError(t, state.Close())
}

func hermesRawSourceKeys(t *testing.T, provider parser.Provider) []string {
	t.Helper()
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, discovery.Complete)
	keys := make([]string, 0, len(discovery.Sources))
	for _, source := range discovery.Sources {
		keys = append(keys, source.Key)
	}
	return keys
}

// hermesLocalProvider builds the Hermes provider local sync runs from the
// loaded configuration: its resolved roots and its provider metadata.
func hermesLocalProvider(t *testing.T, cfg config.Config) parser.Provider {
	t.Helper()
	for _, factory := range cfg.LocalProviderFactories() {
		if factory.Definition().Type == parser.AgentHermes {
			return factory.NewProvider(parser.ProviderConfig{Roots: cfg.AgentDirs[parser.AgentHermes]})
		}
	}
	require.FailNow(t, "local sync has no Hermes provider")
	return nil
}

// hermesSourceKeys returns the keys of every source a provider's local
// discovery finds.
func hermesSourceKeys(t *testing.T, provider parser.Provider) []string {
	t.Helper()
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	keys := make([]string, 0, len(sources))
	for _, source := range sources {
		keys = append(keys, source.Key)
	}
	return keys
}

func hermesWatchProvider(t *testing.T, cfg config.Config) parser.Provider {
	t.Helper()
	providers, _, err := rawSyncProvidersAndRoots(t.Context(), cfg)
	require.NoError(t, err)
	for _, provider := range providers {
		if provider.Definition().Type == parser.AgentHermes {
			return provider
		}
	}
	require.FailNow(t, "raw watch has no Hermes provider")
	return nil
}

func hermesBackfillSpec(t *testing.T, cfg config.Config, store *rawcheckpoint.Store) (rawcheckpoint.BackfillRunSpec, parser.Provider) {
	t.Helper()
	return hermesBackfillSpecForRun(t, cfg, store, "run-hermes-roots")
}

func hermesBackfillSpecForRun(t *testing.T, cfg config.Config, store *rawcheckpoint.Store, runID string) (rawcheckpoint.BackfillRunSpec, parser.Provider) {
	t.Helper()
	backfill := rawSyncBackfillConfig{
		RunID: runID, DeviceID: "device-a", Server: "https://sync.example.test",
		Providers: []string{"hermes"}, Format: "json", BatchSize: 8,
	}
	selected, err := selectRawSyncBackfillProviders(cfg, backfill.Providers)
	require.NoError(t, err)
	require.Len(t, selected, 1)
	spec, err := rawSyncBackfillSpec(t.Context(), store, backfill, selected)
	require.NoError(t, err)
	return spec, selected[0].Provider
}

// A configured ~/.hermes/profiles symlink resolves to a directory with another
// name before any provider sees it. The container role must survive that, or
// every profile is silently skipped.
func TestRawSyncHermesProfilesSymlinkFromConfigKeepsContainerRole(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	store := filepath.Join(base, "profile-store")
	// A database directly in the store marks it a home for local sync; raw
	// sync still takes only the profiles.
	writeHermesProfileState(t, store, "decoy-session")
	writeHermesProfileState(t, filepath.Join(store, "alpha"), "alpha-session")
	writeHermesProfileState(t, filepath.Join(store, "beta"), "beta-session")
	link := filepath.Join(base, ".hermes", "profiles")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
	requireSymlinkOrSkip(t, store, link)
	want := []string{filepath.Join(store, "alpha", "state.db"), filepath.Join(store, "beta", "state.db")}

	cfg := loadHermesRootConfig(t, link)
	require.Equal(t, []string{store}, cfg.AgentDirs[parser.AgentHermes], "config canonicalizes the link")

	t.Run("watch", func(t *testing.T) {
		assert.ElementsMatch(t, want, hermesRawSourceKeys(t, hermesWatchProvider(t, cfg)))
	})
	t.Run("local parsing", func(t *testing.T) {
		// Local sync never took a root's role from its spelling: the resolved
		// store holds its own state.db, so it is one home and the profiles
		// beside it are not expanded. Raw sync, above and below, expands only
		// the children of the same store.
		local := hermesLocalProvider(t, cfg)
		assert.Equal(t,
			[]string{parser.VirtualSourcePath(filepath.Join(store, "state.db"), "decoy-session")},
			hermesSourceKeys(t, local))
		plan, err := local.WatchPlan(t.Context())
		require.NoError(t, err)
		var storeRoots []parser.WatchRoot
		for _, root := range plan.Roots {
			if root.Path == store {
				storeRoots = append(storeRoots, root)
			}
		}
		require.NotEmpty(t, storeRoots, "local watch covers the home's database directory")
		for _, root := range storeRoots {
			assert.False(t, root.Recursive, "a home's database directory is not watched as a container")
		}
	})
	t.Run("initial backfill and resume", func(t *testing.T) {
		checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
		require.NoError(t, err)
		defer checkpoint.Close()
		require.NoError(t, checkpoint.SetDevice(t.Context(), "device-a"))

		spec, provider := hermesBackfillSpec(t, cfg, checkpoint)
		require.Len(t, spec.Roots, 1)
		assert.True(t, spec.Roots[0].HermesProfilesContainer, "the saved selection keeps the container role")
		assert.ElementsMatch(t, want, hermesRawSourceKeys(t, provider))
		_, err = checkpoint.BeginBackfill(t.Context(), spec)
		require.NoError(t, err)

		// A profile created after the run started is found on resume through
		// the saved root and its saved container role.
		writeHermesProfileState(t, filepath.Join(store, "late"), "late-session")
		wantResumed := append(slices.Clone(want), filepath.Join(store, "late", "state.db"))
		resumed, provider := hermesBackfillSpec(t, loadHermesRootConfig(t, link), checkpoint)
		assert.Equal(t, spec, resumed)
		assert.ElementsMatch(t, wantResumed, hermesRawSourceKeys(t, provider))

		// Retargeting the link rebinds resume to the saved roots, never the new
		// target, and the changed configuration refuses the resume.
		replacement := filepath.Join(base, "replacement-store")
		writeHermesProfileState(t, filepath.Join(replacement, "other"), "other-session")
		require.NoError(t, os.Remove(link))
		requireSymlinkOrSkip(t, replacement, link)
		retargeted, provider := hermesBackfillSpec(t, loadHermesRootConfig(t, link), checkpoint)
		assert.Equal(t, spec.Roots, retargeted.Roots)
		assert.ElementsMatch(t, wantResumed, hermesRawSourceKeys(t, provider))
		_, err = checkpoint.BeginBackfill(t.Context(), retargeted)
		require.ErrorIs(t, err, rawcheckpoint.ErrBackfillConflict)
	})
}

func TestRawSyncHermesResumeRefusesChangedHomeContainerRole(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "profile-store")
	writeHermesProfileState(t, home, "home-session")
	writeHermesProfileState(t, filepath.Join(home, "child"), "child-session")
	container := filepath.Join(base, ".hermes", "profiles")
	require.NoError(t, os.MkdirAll(filepath.Dir(container), 0o700))
	requireSymlinkOrSkip(t, home, container)

	for _, tc := range []struct {
		name, first, second string
		wasContainer        bool
	}{
		{"home becomes container", home, container, false},
		{"container becomes home", container, home, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, checkpoint.Close()) })
			require.NoError(t, checkpoint.SetDevice(t.Context(), "device-a"))
			initial := loadHermesRootConfig(t, tc.first)
			spec, _ := hermesBackfillSpec(t, initial, checkpoint)
			require.Len(t, spec.Roots, 1)
			require.Equal(t, tc.wasContainer, spec.Roots[0].HermesProfilesContainer)
			_, err = checkpoint.BeginBackfill(t.Context(), spec)
			require.NoError(t, err)

			changed := loadHermesRootConfig(t, tc.second)
			selected, err := selectRawSyncBackfillProviders(changed, []string{"hermes"})
			require.NoError(t, err)
			require.Equal(t, []string{home}, selected[0].ConfigEntries, "the normalized entry did not move")
			_, err = rawSyncBackfillSpec(t.Context(), checkpoint, rawSyncBackfillConfig{RunID: spec.RunID}, selected)
			require.ErrorIs(t, err, rawcheckpoint.ErrBackfillConflict)
		})
	}
}

// A configured alias whose name is not "sessions" is a transcript root of its
// own, even when its target is another home's sessions directory. The shared
// configuration resolves the alias before providers see it, which must not
// make capture adopt the sibling database.
func TestRawSyncHermesSessionsAliasFromConfigKeepsTranscriptRootRole(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "store")
	writeHermesProfileState(t, home, "database-session")
	sessions := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sessions, "transcript-only.jsonl"), []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
	link := filepath.Join(base, "alias")
	requireSymlinkOrSkip(t, sessions, link)
	anchor := filepath.Join(sessions, "state.db")

	assertTranscriptRoot := func(t *testing.T, provider parser.Provider) {
		t.Helper()
		discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
		require.NoError(t, err)
		require.True(t, discovery.Complete)
		require.Len(t, discovery.Sources, 1)
		assert.Equal(t, anchor, discovery.Sources[0].Key)
		plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), provider, discovery.Sources[0])
		require.NoError(t, err)
		require.True(t, ok)
		var locals []string
		for _, entry := range plan.Entries {
			locals = append(locals, entry.LocalPath)
		}
		assert.Equal(t, []string{filepath.Join(sessions, "transcript-only.jsonl")}, locals,
			"the plan must exclude the sibling %s", filepath.Join(home, "state.db"))
		assert.Empty(t, plan.SnapshotPath)
	}

	cfg := loadHermesRootConfig(t, link)
	require.Equal(t, []string{sessions}, cfg.AgentDirs[parser.AgentHermes], "config canonicalizes the alias")

	t.Run("watch", func(t *testing.T) {
		assertTranscriptRoot(t, hermesWatchProvider(t, cfg))
	})
	t.Run("initial backfill and resume", func(t *testing.T) {
		checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
		require.NoError(t, err)
		defer checkpoint.Close()
		require.NoError(t, checkpoint.SetDevice(t.Context(), "device-a"))
		spec, provider := hermesBackfillSpec(t, cfg, checkpoint)
		assertTranscriptRoot(t, provider)
		_, err = checkpoint.BeginBackfill(t.Context(), spec)
		require.NoError(t, err)
		resumed, provider := hermesBackfillSpec(t, loadHermesRootConfig(t, link), checkpoint)
		assert.Equal(t, spec, resumed)
		assertTranscriptRoot(t, provider)
	})
}

// Retargeting a configured link after a run started changes the canonical
// config entries, so resume is refused before any discovery rather than
// rebinding the saved root with a different role.
func TestRawSyncHermesRetargetedAliasRefusesResume(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	first := filepath.Join(base, "store-a", "sessions")
	second := filepath.Join(base, "store-b", "sessions")
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "one.jsonl"), []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
		writeHermesProfileState(t, filepath.Dir(dir), "parent-session")
	}
	link := filepath.Join(base, "alias")
	requireSymlinkOrSkip(t, first, link)
	checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	defer checkpoint.Close()
	require.NoError(t, checkpoint.SetDevice(t.Context(), "device-a"))
	spec, _ := hermesBackfillSpec(t, loadHermesRootConfig(t, link), checkpoint)
	_, err = checkpoint.BeginBackfill(t.Context(), spec)
	require.NoError(t, err)

	require.NoError(t, os.Remove(link))
	requireSymlinkOrSkip(t, second, link)
	resumed, _ := hermesBackfillSpec(t, loadHermesRootConfig(t, link), checkpoint)
	_, err = checkpoint.BeginBackfill(t.Context(), resumed)
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillConflict)
}

// hermesRawPlanLocals discovers the single source and returns its anchor and
// the local files its validated plan would upload.
func hermesRawPlanLocals(t *testing.T, provider parser.Provider) (string, []string) {
	t.Helper()
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), provider, discovery.Sources[0])
	require.NoError(t, err)
	require.True(t, ok)
	locals := make([]string, 0, len(plan.Entries))
	for _, entry := range plan.Entries {
		locals = append(locals, entry.LocalPath)
	}
	return discovery.Sources[0].Key, locals
}

// An explicit .../sessions/state.db keeps that directory as the home through
// the real configuration, a watch restart, a fresh backfill and a resumed
// backfill while the database is absent, and when it returns. The parent's
// database is never captured.
func TestRawSyncHermesExplicitStateDBFromConfigKeepsHome(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	parent := filepath.Join(base, "agents")
	home := filepath.Join(parent, "sessions")
	writeHermesProfileState(t, parent, "decoy-session")
	writeHermesProfileState(t, home, "home-session")
	transcript := filepath.Join(home, "sessions", "one.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o700))
	require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
	anchor := filepath.Join(home, "state.db")
	withDB := []string{transcript, anchor}
	withoutDB := []string{transcript}
	assertHome := func(t *testing.T, provider parser.Provider, want []string) {
		t.Helper()
		key, locals := hermesRawPlanLocals(t, provider)
		assert.Equal(t, anchor, key)
		assert.ElementsMatch(t, want, locals)
		assert.NotContains(t, locals, filepath.Join(parent, "state.db"))
	}
	checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	defer checkpoint.Close()
	require.NoError(t, checkpoint.SetDevice(t.Context(), "device-a"))

	cfg := loadHermesRootConfig(t, anchor)
	assertHome(t, hermesWatchProvider(t, cfg), withDB)
	started, provider := hermesBackfillSpecForRun(t, cfg, checkpoint, "run-present")
	assertHome(t, provider, withDB)
	_, err = checkpoint.BeginBackfill(t.Context(), started)
	require.NoError(t, err)

	require.NoError(t, os.Remove(anchor))
	t.Run("absent", func(t *testing.T) {
		cfg := loadHermesRootConfig(t, anchor)
		assertHome(t, hermesWatchProvider(t, cfg), withoutDB) // watch restart
		fresh, provider := hermesBackfillSpecForRun(t, cfg, checkpoint, "run-absent")
		assertHome(t, provider, withoutDB)
		_, err := checkpoint.BeginBackfill(t.Context(), fresh)
		require.NoError(t, err)
		resumed, provider := hermesBackfillSpecForRun(t, cfg, checkpoint, "run-present")
		assert.Equal(t, started, resumed)
		assertHome(t, provider, withoutDB)
		_, err = checkpoint.BeginBackfill(t.Context(), resumed)
		require.NoError(t, err)
	})

	writeHermesProfileState(t, home, "home-session")
	t.Run("returning", func(t *testing.T) {
		cfg := loadHermesRootConfig(t, anchor)
		assertHome(t, hermesWatchProvider(t, cfg), withDB)
		resumed, provider := hermesBackfillSpecForRun(t, cfg, checkpoint, "run-absent")
		assertHome(t, provider, withDB)
		_, err := checkpoint.BeginBackfill(t.Context(), resumed)
		require.NoError(t, err)
	})
	// An explicit state.db inside a profiles container selects that database
	// alone; its child profiles are only captured when the container itself
	// is selected, and then both selections keep their own role.
	t.Run("profiles directory", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		profiles := filepath.Join(base, ".hermes", "profiles")
		database := filepath.Join(profiles, "state.db")
		writeHermesProfileState(t, profiles, "profiles-session")
		child := filepath.Join(profiles, "child")
		writeHermesProfileState(t, child, "child-session")
		childTranscript := filepath.Join(child, "sessions", "c.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(childTranscript), 0o700))
		require.NoError(t, os.WriteFile(childTranscript, []byte("{}\n"), 0o600))
		childDatabase := filepath.Join(child, "state.db")
		explicitOnly := map[string][]string{database: {database}}
		store := openHermesTestCheckpoint(t)
		assertPlans := func(t *testing.T, provider parser.Provider, want map[string][]string) {
			t.Helper()
			plans, _, err := hermesRawPlansByKey(t, provider, store)
			require.NoError(t, err)
			if len(want) == 0 {
				assert.Empty(t, plans)
				return
			}
			for key, locals := range want {
				assert.ElementsMatch(t, locals, plans[key], key)
			}
			assert.Len(t, plans, len(want))
		}
		assertRoutes := func(t *testing.T, provider parser.Provider, want []string) {
			t.Helper()
			for _, path := range []string{database, childDatabase} {
				sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: path, WatchRoot: profiles})
				require.NoError(t, err)
				var keys []string
				for _, source := range sources {
					keys = append(keys, source.Key)
				}
				if slices.Contains(want, path) {
					assert.Equal(t, []string{path}, keys, path)
				} else {
					assert.Empty(t, keys, path)
				}
			}
		}

		cfg := loadHermesRootConfig(t, database)
		watch := hermesWatchProvider(t, cfg)
		assertPlans(t, watch, explicitOnly)
		assertRoutes(t, watch, []string{database})
		started, provider := hermesBackfillSpecForRun(t, cfg, store, "run-profiles-present")
		require.Len(t, started.Roots, 1)
		assert.False(t, started.Roots[0].HermesProfilesContainer, "an explicit database is not a profiles container")
		assertPlans(t, provider, explicitOnly)
		_, err = store.BeginBackfill(t.Context(), started)
		require.NoError(t, err)

		// A run saved with the container flag set on its explicit-only root,
		// as an earlier build wrote it, still resumes as that database alone.
		stale := started
		stale.RunID = "run-profiles-stale-flag"
		stale.Roots = slices.Clone(started.Roots)
		stale.Roots[0].HermesProfilesContainer = true
		_, err = store.BeginBackfill(t.Context(), stale)
		require.NoError(t, err)
		_, provider = hermesBackfillSpecForRun(t, cfg, store, stale.RunID)
		assertPlans(t, provider, explicitOnly)

		require.NoError(t, os.Remove(database))
		cfg = loadHermesRootConfig(t, database)
		assertPlans(t, hermesWatchProvider(t, cfg), nil)
		fresh, provider := hermesBackfillSpecForRun(t, cfg, store, "run-profiles-absent")
		assertPlans(t, provider, nil)
		_, err = store.BeginBackfill(t.Context(), fresh)
		require.NoError(t, err)
		resumed, provider := hermesBackfillSpecForRun(t, cfg, store, "run-profiles-present")
		assert.Equal(t, started, resumed)
		assertPlans(t, provider, nil)

		writeHermesProfileState(t, profiles, "profiles-session")
		cfg = loadHermesRootConfig(t, database)
		assertPlans(t, hermesWatchProvider(t, cfg), explicitOnly)
		resumed, provider = hermesBackfillSpecForRun(t, cfg, store, "run-profiles-absent")
		assert.Equal(t, fresh, resumed)
		assertPlans(t, provider, explicitOnly)

		joint := map[string][]string{database: {database}, childDatabase: {childDatabase, childTranscript}}
		cfg = loadHermesRootsConfig(t, profiles, database)
		watch = hermesWatchProvider(t, cfg)
		assertPlans(t, watch, joint)
		assertRoutes(t, watch, []string{database, childDatabase})
		spec, provider := hermesBackfillSpecForRun(t, cfg, store, "run-profiles-joint")
		assertPlans(t, provider, joint)
		_, err = store.BeginBackfill(t.Context(), spec)
		require.NoError(t, err)
		resumed, provider = hermesBackfillSpecForRun(t, loadHermesRootsConfig(t, profiles, database), store, "run-profiles-joint")
		assert.Equal(t, spec, resumed)
		assertPlans(t, provider, joint)
	})
}

// A bare .../sessions that links to another directory inside the same home is
// still that home's transcript directory. Raw watch covers the spelled home's
// database and log beside the physical transcripts, so a database change is
// captured without waiting for the periodic audit, and a nested target that is
// itself named sessions never makes its own parent the home. Local parsing
// keeps watching only the resolved root.
func TestRawSyncHermesSessionsLinkWithinHomeUsesParentHome(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		// nested targets are named sessions and have their own parent database.
		nested bool
	}{
		{"differently named", "transcripts", false},
		{"nested sessions", filepath.Join("x", "sessions"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			transcripts := filepath.Join(home, tc.target)
			require.NoError(t, os.MkdirAll(transcripts, 0o700))
			transcript := filepath.Join(transcripts, "one.jsonl")
			require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
			decoy := filepath.Join(filepath.Dir(transcripts), "state.db")
			if tc.nested {
				writeHermesProfileState(t, filepath.Dir(transcripts), "decoy-session")
			}
			link := filepath.Join(home, "sessions")
			requireSymlinkOrSkip(t, transcripts, link)
			anchor := filepath.Join(home, "state.db")

			cfg := loadHermesRootConfig(t, link)
			raw := hermesWatchProvider(t, cfg)
			key, locals := hermesRawPlanLocals(t, raw)
			assert.Equal(t, anchor, key)
			assert.ElementsMatch(t, []string{transcript, anchor}, locals)

			rawPlan, err := raw.WatchPlan(t.Context())
			require.NoError(t, err)
			var databaseWatched, transcriptsWatched bool
			for _, root := range rawPlan.Roots {
				if root.Path == home && !root.Recursive && slices.Contains(root.IncludeGlobs, "state.db") && slices.Contains(root.IncludeGlobs, "state.db-wal") {
					databaseWatched = true
				}
				if root.Recursive && root.Path == transcripts {
					transcriptsWatched = true
				}
			}
			assert.True(t, databaseWatched, "raw watch roots %+v cover %s", rawPlan.Roots, anchor)
			assert.True(t, transcriptsWatched, "raw watch roots %+v cover the transcripts", rawPlan.Roots)

			store := openHermesTestCheckpoint(t)
			_, rootIDs, _ := hermesRawPlansByKey(t, raw, store)
			capturer := rawcapture.New(store)
			auditor := rawwatch.NewAuditor(store, capturer, 64)
			t.Cleanup(auditor.Close)
			worker := rawwatch.NewWorker([]parser.Provider{raw}, capturer, auditor, nil)
			captured := func(sourceKey string) bool {
				t.Helper()
				_, found, err := store.CaptureBase(t.Context(), rawcheckpoint.SourceIdentity{
					Provider: parser.AgentHermes, ConfiguredRootID: rootIDs[anchor], SourceKey: sourceKey,
				})
				require.NoError(t, err)
				return found
			}
			// The anchor event runs first so no audit fallback can capture it.
			require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{anchor}}))
			assert.True(t, captured(anchor), "a state.db event captures the selected home")
			if tc.nested {
				require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{decoy}}))
				assert.False(t, captured(decoy), "the nested target's parent never becomes the home")
			}

			hermesFactories := 0
			for _, factory := range cfg.LocalProviderFactories() {
				if factory.Definition().Type != parser.AgentHermes {
					continue
				}
				hermesFactories++
				plan, err := factory.NewProvider(parser.ProviderConfig{Roots: cfg.AgentDirs[parser.AgentHermes]}).WatchPlan(t.Context())
				require.NoError(t, err)
				var watched []string
				for _, root := range plan.Roots {
					watched = append(watched, root.Path)
				}
				want := []string{transcripts}
				if tc.nested {
					want = []string{filepath.Dir(transcripts), transcripts}
				}
				assert.Equal(t, want, watched)
			}
			require.Equal(t, 1, hermesFactories)
		})
	}
}

// An explicit .../state.db that links to another home's state.db stays a
// selector for its own directory in raw sync, so watch, backfill and resume
// keep the configured home whether or not the link exists, the linked database
// fails the regular-file check, and nothing in the other home is watched or
// uploaded. Local sync keeps its contract: configuration resolves the link
// like any other path, so local discovery reads the link's target.
func TestRawSyncHermesExplicitStateDBLinkKeepsConfiguredHome(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	selected := filepath.Join(base, "selected", "sessions")
	unconfigured := filepath.Join(base, "unconfigured")
	mine := filepath.Join(selected, "sessions", "mine.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(mine), 0o700))
	require.NoError(t, os.WriteFile(mine, []byte(`{"role":"user","content":"mine"}`+"\n"), 0o600))
	writeHermesProfileState(t, unconfigured, "unconfigured-session")
	require.NoError(t, os.MkdirAll(filepath.Join(unconfigured, "sessions"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(unconfigured, "sessions", "theirs.jsonl"), []byte(`{"role":"user","content":"theirs"}`+"\n"), 0o600))
	link := filepath.Join(selected, "state.db")
	requireSymlinkOrSkip(t, filepath.Join(unconfigured, "state.db"), link)

	assertConfiguredHome := func(t *testing.T, cfg config.Config, linked bool) {
		t.Helper()
		// A present link resolves to its target and an absent one stays where
		// it was spelled, as configuration has always resolved paths.
		localRoot := link
		if linked {
			localRoot = filepath.Join(unconfigured, "state.db")
		}
		assert.Equal(t, []string{localRoot}, cfg.AgentDirs[parser.AgentHermes])
		if linked {
			assert.Contains(t,
				hermesSourceKeys(t, hermesLocalProvider(t, cfg)),
				parser.VirtualSourcePath(localRoot, "unconfigured-session"),
				"local discovery reads the link's target database")
		}
		providers, roots, err := rawSyncProvidersAndRoots(t.Context(), cfg)
		require.NoError(t, err)
		for _, root := range roots {
			assert.NotContains(t, root.Path, unconfigured, "no watch root in the unconfigured home")
		}
		var watch parser.Provider
		for _, provider := range providers {
			if provider.Definition().Type == parser.AgentHermes {
				watch = provider
			}
		}
		require.NotNil(t, watch)
		discovery, err := parser.DiscoverRawCaptureSources(t.Context(), watch)
		if linked {
			assert.False(t, discovery.Complete)
			require.ErrorContains(t, err, filepath.Join(selected, "state.db")+" is not a regular file")
			assert.Empty(t, discovery.Sources)
			return
		}
		key, locals := hermesRawPlanLocals(t, watch)
		assert.Equal(t, link, key)
		assert.Equal(t, []string{mine}, locals)
	}
	checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	defer checkpoint.Close()
	require.NoError(t, checkpoint.SetDevice(t.Context(), "device-a"))

	cfg := loadHermesRootConfig(t, link)
	assertConfiguredHome(t, cfg, true)
	started, _ := hermesBackfillSpecForRun(t, cfg, checkpoint, "run-linked")
	_, err = checkpoint.BeginBackfill(t.Context(), started)
	require.NoError(t, err)

	require.NoError(t, os.Remove(link))
	cfg = loadHermesRootConfig(t, link)
	assertConfiguredHome(t, cfg, false)
	resumed, provider := hermesBackfillSpecForRun(t, cfg, checkpoint, "run-linked")
	assert.Equal(t, started, resumed, "the selection is unchanged when the link disappears")
	_, err = checkpoint.BeginBackfill(t.Context(), resumed)
	require.NoError(t, err)
	key, locals := hermesRawPlanLocals(t, provider)
	assert.Equal(t, link, key)
	assert.Equal(t, []string{mine}, locals)
}

// A bare .../sessions that links outside its home stays that home's
// transcript directory: the spelled home's database is captured, the
// external transcripts are not uploaded until they are configured as their
// own root, and the other directory's database is never adopted. Nothing
// outside the home is watched as a Hermes home.
func TestRawSyncHermesBareSessionsLinkOutsideHomeKeepsSpelledHome(t *testing.T) {
	for _, targetName := range []string{"sessions", "transcripts"} {
		t.Run(targetName, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			other := filepath.Join(base, "other")
			writeHermesProfileState(t, other, "other-session")
			target := filepath.Join(other, targetName)
			require.NoError(t, os.MkdirAll(target, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(target, "outside.jsonl"), []byte(`{"role":"user","content":"outside"}`+"\n"), 0o600))
			link := filepath.Join(home, "sessions")
			requireSymlinkOrSkip(t, target, link)
			anchor := filepath.Join(home, "state.db")
			assertSpelledHome := func(t *testing.T, provider parser.Provider) {
				t.Helper()
				// Completeness and the warning text are owned by the provider
				// and stderr fixtures; this checks the raw-sync root rewrite.
				discovery, _ := parser.DiscoverRawCaptureSources(t.Context(), provider)
				require.Len(t, discovery.Sources, 1)
				assert.Equal(t, anchor, discovery.Sources[0].Key)
				plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), provider, discovery.Sources[0])
				require.NoError(t, err)
				require.True(t, ok)
				require.Len(t, plan.Entries, 1)
				assert.Equal(t, anchor, plan.Entries[0].LocalPath, "only the spelled home's database is planned")
			}

			cfg := loadHermesRootConfig(t, link)
			assert.Equal(t, []string{target}, cfg.AgentDirs[parser.AgentHermes], "local configuration keeps resolving the link")
			_, roots, err := rawSyncProvidersAndRoots(t.Context(), cfg)
			require.NoError(t, err)
			var hermesRoots []string
			for _, root := range roots {
				assert.False(t, root.Path == other || strings.HasPrefix(root.Path, other+string(filepath.Separator)), "watch root %s is outside the home", root.Path)
				if root.Path == home || root.Path == link {
					hermesRoots = append(hermesRoots, root.Path)
				}
			}
			assert.ElementsMatch(t, []string{home, link}, hermesRoots)
			assertSpelledHome(t, hermesWatchProvider(t, cfg))

			checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
			require.NoError(t, err)
			defer checkpoint.Close()
			require.NoError(t, checkpoint.SetDevice(t.Context(), "device-a"))
			spec, provider := hermesBackfillSpec(t, cfg, checkpoint)
			assertSpelledHome(t, provider)
			_, err = checkpoint.BeginBackfill(t.Context(), spec)
			require.NoError(t, err)
			resumed, provider := hermesBackfillSpec(t, loadHermesRootConfig(t, link), checkpoint)
			assert.Equal(t, spec, resumed)
			assertSpelledHome(t, provider)
		})
	}
}

// hermesRawPlansByKey discovers raw sources and returns each one's planned
// local files, the configured root ID it checkpoints under, and the
// discovery error.
func hermesRawPlansByKey(t *testing.T, provider parser.Provider, store *rawcheckpoint.Store) (map[string][]string, map[string]string, error) {
	t.Helper()
	discovery, discoveryErr := parser.DiscoverRawCaptureSources(t.Context(), provider)
	plans := make(map[string][]string)
	rootIDs := make(map[string]string)
	for _, source := range discovery.Sources {
		plan, ok, err := parser.ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, ok)
		for _, entry := range plan.Entries {
			plans[source.Key] = append(plans[source.Key], entry.LocalPath)
		}
		root, err := store.ResolveConfiguredRoot(t.Context(), parser.AgentHermes, plan.ConfiguredRoot)
		require.NoError(t, err)
		rootIDs[source.Key] = root.ID
	}
	return plans, rootIDs, discoveryErr
}

func openHermesTestCheckpoint(t *testing.T) *rawcheckpoint.Store {
	t.Helper()
	store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	return store
}

// A spelled home that is itself named sessions keeps its own database when
// its sessions link points outside it, instead of re-entering the sessions
// role or selecting its parent.
func TestRawSyncHermesOutsideLinkFromHomeNamedSessions(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "root", "sessions")
	writeHermesProfileState(t, home, "home-session")
	writeHermesProfileState(t, filepath.Join(base, "root"), "grandparent-session")
	other := filepath.Join(base, "other")
	writeHermesProfileState(t, other, "other-session")
	target := filepath.Join(other, "transcripts")
	require.NoError(t, os.MkdirAll(target, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(target, "outside.jsonl"), []byte("{}\n"), 0o600))
	link := filepath.Join(home, "sessions")
	requireSymlinkOrSkip(t, target, link)
	anchor := filepath.Join(home, "state.db")
	store := openHermesTestCheckpoint(t)

	cfg := loadHermesRootConfig(t, link)
	_, roots, err := rawSyncProvidersAndRoots(t.Context(), cfg)
	require.NoError(t, err)
	for _, root := range roots {
		assert.False(t, strings.HasPrefix(root.Path, other), "watch root %s is outside the home", root.Path)
	}
	plans, _, err := hermesRawPlansByKey(t, hermesWatchProvider(t, cfg), store)
	require.ErrorContains(t, err, "add "+target+" to hermes_sessions_dirs")
	assert.Equal(t, map[string][]string{anchor: {anchor}}, plans)

	spec, provider := hermesBackfillSpec(t, cfg, store)
	plans, _, _ = hermesRawPlansByKey(t, provider, store)
	assert.Equal(t, map[string][]string{anchor: {anchor}}, plans)
	_, err = store.BeginBackfill(t.Context(), spec)
	require.NoError(t, err)
}

// Configuring an outside sessions directory both through a home's sessions
// link and directly keeps two scopes: the home's own database, and the
// outside home with its transcripts, under separate checkpoint roots.
func TestRawSyncHermesDualSelectionKeepsEachScope(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	writeHermesProfileState(t, home, "home-session")
	other := filepath.Join(base, "other")
	writeHermesProfileState(t, other, "other-session")
	outside := filepath.Join(other, "sessions")
	require.NoError(t, os.MkdirAll(outside, 0o700))
	transcript := filepath.Join(outside, "outside.jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte("{}\n"), 0o600))
	link := filepath.Join(home, "sessions")
	requireSymlinkOrSkip(t, outside, link)
	homeAnchor := filepath.Join(home, "state.db")
	otherAnchor := filepath.Join(other, "state.db")
	want := map[string][]string{homeAnchor: {homeAnchor}, otherAnchor: {transcript, otherAnchor}}
	store := openHermesTestCheckpoint(t)
	assertScopes := func(t *testing.T, provider parser.Provider) {
		t.Helper()
		plans, rootIDs, _ := hermesRawPlansByKey(t, provider, store)
		assert.Equal(t, want, plans)
		assert.NotEqual(t, rootIDs[homeAnchor], rootIDs[otherAnchor], "each selection checkpoints under its own root")
	}

	cfg := loadHermesRootsConfig(t, link, outside)
	assertScopes(t, hermesWatchProvider(t, cfg))
	spec, provider := hermesBackfillSpec(t, cfg, store)
	assert.Len(t, spec.Roots, 2)
	assertScopes(t, provider)
	_, err = store.BeginBackfill(t.Context(), spec)
	require.NoError(t, err)
	resumed, provider := hermesBackfillSpec(t, loadHermesRootsConfig(t, link, outside), store)
	assert.Equal(t, spec, resumed)
	assertScopes(t, provider)
}

// Retargeting a home's outside sessions link to another outside directory
// keeps the same authorized home, so watch keeps its checkpoint root and a
// started backfill resumes with the same selection.
func TestRawSyncHermesOutsideLinkRetargetKeepsHome(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	writeHermesProfileState(t, home, "home-session")
	first := filepath.Join(base, "first", "sessions")
	second := filepath.Join(base, "second", "sessions")
	for _, dir := range []string{first, second} {
		writeHermesProfileState(t, filepath.Dir(dir), "decoy-session")
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	link := filepath.Join(home, "sessions")
	requireSymlinkOrSkip(t, first, link)
	anchor := filepath.Join(home, "state.db")
	store := openHermesTestCheckpoint(t)

	cfg := loadHermesRootConfig(t, link)
	plans, rootIDs, _ := hermesRawPlansByKey(t, hermesWatchProvider(t, cfg), store)
	assert.Equal(t, map[string][]string{anchor: {anchor}}, plans)
	spec, _ := hermesBackfillSpec(t, cfg, store)
	_, err = store.BeginBackfill(t.Context(), spec)
	require.NoError(t, err)

	require.NoError(t, os.Remove(link))
	requireSymlinkOrSkip(t, second, link)
	cfg = loadHermesRootConfig(t, link)
	retargeted, retargetedIDs, _ := hermesRawPlansByKey(t, hermesWatchProvider(t, cfg), store)
	assert.Equal(t, plans, retargeted)
	assert.Equal(t, rootIDs, retargetedIDs, "the home keeps its checkpoint root")
	resumed, provider := hermesBackfillSpec(t, cfg, store)
	assert.Equal(t, spec, resumed)
	_, err = store.BeginBackfill(t.Context(), resumed)
	require.NoError(t, err)
	retargeted, _, _ = hermesRawPlansByKey(t, provider, store)
	assert.Equal(t, plans, retargeted)
}

// A sessions link to a directory inside the home that holds its own
// database is still the ambiguous layout, refused with the explicit spelling.
func TestRawSyncHermesInHomeSessionsLinkWithOwnDatabaseIsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	writeHermesProfileState(t, home, "home-session")
	store := filepath.Join(home, "store")
	writeHermesProfileState(t, store, "store-session")
	link := filepath.Join(home, "sessions")
	requireSymlinkOrSkip(t, store, link)
	checkpoint := openHermesTestCheckpoint(t)

	cfg := loadHermesRootConfig(t, link)
	for _, provider := range []parser.Provider{hermesWatchProvider(t, cfg), func() parser.Provider {
		_, provider := hermesBackfillSpec(t, cfg, checkpoint)
		return provider
	}()} {
		plans, _, err := hermesRawPlansByKey(t, provider, checkpoint)
		require.ErrorContains(t, err, "configure "+filepath.Join(store, "state.db"))
		assert.Empty(t, plans)
	}
}

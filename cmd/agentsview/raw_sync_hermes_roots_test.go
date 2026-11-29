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
	"go.kenn.io/agentsview/internal/rawcheckpoint"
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

		// A saved explicit-only run that carries the container flag is kept
		// compatible on purpose: it still resumes as that database alone.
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
			require.True(t, databaseWatched, "raw watch roots %+v cover %s", rawPlan.Roots, anchor)
			assert.True(t, transcriptsWatched, "raw watch roots %+v cover the transcripts", rawPlan.Roots)

			// Route events through the provider on the watch roots it actually
			// declares. A database event on the spelled home's database root
			// selects that home; a database in the nested target's parent never
			// does, even when its own watch root reports it.
			route := func(path, watchRoot string) []string {
				t.Helper()
				sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), raw, parser.ChangedPathRequest{Path: path, WatchRoot: watchRoot})
				require.NoError(t, err)
				var keys []string
				for _, source := range sources {
					keys = append(keys, source.Key)
				}
				return keys
			}
			assert.Equal(t, []string{anchor}, route(anchor, home), "a state.db event selects the spelled home")
			if tc.nested {
				var parentWatched bool
				for _, root := range rawPlan.Roots {
					if root.Path == filepath.Dir(decoy) {
						parentWatched = true
						assert.Empty(t, route(decoy, root.Path), "the nested target's parent never becomes the home")
					}
				}
				assert.True(t, parentWatched, "raw watch roots %+v observe the nested target's parent", rawPlan.Roots)
			}

			local := hermesLocalProvider(t, cfg)
			localPlan, err := local.WatchPlan(t.Context())
			require.NoError(t, err)
			var localWatched []string
			for _, root := range localPlan.Roots {
				localWatched = append(localWatched, root.Path)
			}
			wantLocal := []string{transcripts}
			if tc.nested {
				wantLocal = []string{filepath.Dir(transcripts), transcripts}
			}
			assert.Equal(t, wantLocal, localWatched, "local watch covers only the resolved root")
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
			// The warning text belongs to the diagnostics fixtures.
			assert.False(t, discovery.Complete)
			require.Error(t, err)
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
// outside the home is watched as a Hermes home. The warning text is owned by
// the provider and stderr fixtures; this checks the raw-sync root rewrite.
//
// Each case fails on a mistake the others do not: the target's name reaching
// the rewrite (sessions and transcripts), a spelled home that is itself named
// sessions being treated as a transcript root or replaced by its parent, and a
// retargeted link losing the home's checkpoint root or refusing resume.
func TestRawSyncHermesOutsideSessionsLinkKeepsSpelledHome(t *testing.T) {
	for _, tc := range []struct {
		name string
		// homeDir is the spelled home, relative to the test base.
		homeDir    string
		targetName string
		// retarget moves the link to another outside directory after the run
		// started.
		retarget bool
	}{
		{"target named sessions", "home", "sessions", false},
		{"target named transcripts", "home", "transcripts", false},
		{"home named sessions", filepath.Join("root", "sessions"), "transcripts", false},
		{"retargeted link", "home", "sessions", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			home := filepath.Join(base, tc.homeDir)
			writeHermesProfileState(t, home, "home-session")
			if parent := filepath.Dir(home); parent != base {
				writeHermesProfileState(t, parent, "grandparent-session")
			}
			other := filepath.Join(base, "other")
			writeHermesProfileState(t, other, "other-session")
			target := filepath.Join(other, tc.targetName)
			require.NoError(t, os.MkdirAll(target, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(target, "outside.jsonl"), []byte(`{"role":"user","content":"outside"}`+"\n"), 0o600))
			link := filepath.Join(home, "sessions")
			requireSymlinkOrSkip(t, target, link)
			anchor := filepath.Join(home, "state.db")
			store := openHermesTestCheckpoint(t)
			// assertSpelledHome returns the checkpoint root IDs of the plans.
			assertSpelledHome := func(t *testing.T, provider parser.Provider) map[string]string {
				t.Helper()
				plans, rootIDs, _ := hermesRawPlansByKey(t, provider, store)
				assert.Equal(t, map[string][]string{anchor: {anchor}}, plans, "only the spelled home's database is planned")
				return rootIDs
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
			rootIDs := assertSpelledHome(t, hermesWatchProvider(t, cfg))

			spec, provider := hermesBackfillSpec(t, cfg, store)
			assertSpelledHome(t, provider)
			_, err = store.BeginBackfill(t.Context(), spec)
			require.NoError(t, err)

			if tc.retarget {
				second := filepath.Join(base, "second", tc.targetName)
				writeHermesProfileState(t, filepath.Dir(second), "decoy-session")
				require.NoError(t, os.MkdirAll(second, 0o700))
				require.NoError(t, os.Remove(link))
				requireSymlinkOrSkip(t, second, link)
				retargeted := assertSpelledHome(t, hermesWatchProvider(t, loadHermesRootConfig(t, link)))
				assert.Equal(t, rootIDs, retargeted, "the home keeps its checkpoint root")
			}
			resumed, provider := hermesBackfillSpec(t, loadHermesRootConfig(t, link), store)
			assert.Equal(t, spec, resumed)
			assertSpelledHome(t, provider)
			_, err = store.BeginBackfill(t.Context(), resumed)
			require.NoError(t, err)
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

// requireHermesRawPlans asserts the complete set of raw sources a provider
// plans, each with exactly the local files it would upload.
func requireHermesRawPlans(t *testing.T, provider parser.Provider, store *rawcheckpoint.Store, want map[string][]string) {
	t.Helper()
	plans, _, err := hermesRawPlansByKey(t, provider, store)
	require.NoError(t, err)
	for key, locals := range want {
		assert.ElementsMatch(t, locals, plans[key], key)
	}
	assert.Len(t, plans, len(want), "planned sources %v", plans)
}

// A root's raw role comes from how it was spelled, never from the name its
// link resolves to. A directory that only resolves to .hermes/profiles is not
// a profiles container: an ordinary alias to a database-only home must upload
// that home, and a bare sessions link to a contained directory with that name
// must still select its parent home rather than expand the target's children.
//
// The old resolved-name check fails both cases: the alias case plans nothing
// and saves the container bit, and the link case plans the child profile's
// database instead of the home's.
func TestRawSyncHermesResolvedProfilesNameDoesNotMakeContainer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, base string) (spelled, resolved string, want map[string][]string)
	}{
		{"ordinary alias to a database-only home", func(t *testing.T, base string) (string, string, map[string][]string) {
			t.Helper()
			profiles := filepath.Join(base, ".hermes", "profiles")
			writeHermesProfileState(t, profiles, "profiles-session")
			alias := filepath.Join(base, "alias")
			requireSymlinkOrSkip(t, profiles, alias)
			anchor := filepath.Join(profiles, "state.db")
			return alias, profiles, map[string][]string{anchor: {anchor}}
		}},
		{"in-home sessions link", func(t *testing.T, base string) (string, string, map[string][]string) {
			t.Helper()
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			target := filepath.Join(home, ".hermes", "profiles")
			transcript := filepath.Join(target, "one.jsonl")
			writeHermesProfileState(t, filepath.Join(target, "alpha"), "alpha-session")
			require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
			link := filepath.Join(home, "sessions")
			requireSymlinkOrSkip(t, target, link)
			anchor := filepath.Join(home, "state.db")
			return link, target, map[string][]string{anchor: {transcript, anchor}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			spelled, resolved, want := tc.setup(t, base)
			cfg := loadHermesRootConfig(t, spelled)
			require.Equal(t, []string{resolved}, cfg.AgentDirs[parser.AgentHermes], "config canonicalizes the spelling")
			store := openHermesTestCheckpoint(t)

			requireHermesRawPlans(t, hermesWatchProvider(t, cfg), store, want)
			spec, provider := hermesBackfillSpec(t, cfg, store)
			require.Len(t, spec.Roots, 1)
			assert.False(t, spec.Roots[0].HermesProfilesContainer, "the saved selection is not a container")
			requireHermesRawPlans(t, provider, store, want)
			_, err = store.BeginBackfill(t.Context(), spec)
			require.NoError(t, err)
			resumed, provider := hermesBackfillSpec(t, loadHermesRootConfig(t, spelled), store)
			assert.Equal(t, spec, resumed)
			requireHermesRawPlans(t, provider, store, want)
		})
	}
}

// Replacing a standalone alias with its direct .../sessions target keeps the
// same resolved directory and saved root, yet moves the root from a transcript-
// only directory to its parent home. The selectors differ (an explicit
// .../sessions/state.db against a bare .../sessions), so the begin step must
// refuse the resume before any discovery instead of rebinding the saved root
// to the parent's database.
//
// The old collapse kept one normalized entry for both, so the resume succeeded
// and would then capture the parent home.
func TestRawSyncHermesResumeRefusesAliasReplacedByDirectSessions(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	writeHermesProfileState(t, home, "home-session")
	sessions := filepath.Join(home, "sessions")
	transcript := filepath.Join(sessions, "transcript-only.jsonl")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
	alias := filepath.Join(base, "alias")
	requireSymlinkOrSkip(t, sessions, alias)
	checkpoint := openHermesTestCheckpoint(t)

	initial := loadHermesRootConfig(t, alias)
	spec, provider := hermesBackfillSpec(t, initial, checkpoint)
	require.Len(t, spec.Roots, 1)
	key, locals := hermesRawPlanLocals(t, provider)
	require.Equal(t, filepath.Join(sessions, "state.db"), key, "the alias is a transcript-only root")
	require.Equal(t, []string{transcript}, locals)
	_, err = checkpoint.BeginBackfill(t.Context(), spec)
	require.NoError(t, err)

	changed := loadHermesRootConfig(t, sessions)
	require.Equal(t, initial.AgentDirs[parser.AgentHermes], changed.AgentDirs[parser.AgentHermes], "config resolves both to one directory")
	resumed, _ := hermesBackfillSpecForRun(t, changed, checkpoint, spec.RunID)
	assert.Equal(t, spec.Roots, resumed.Roots, "the same saved root")
	_, err = checkpoint.BeginBackfill(t.Context(), resumed)
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillConflict,
		"the direct sessions spelling would upload %s", filepath.Join(home, "state.db"))
}

// An ordinary alias and a bare in-home sessions link to the same differently
// named directory collapse to one configured root. Each stays its own
// selector, so both scopes work in either order and upload the same transcript
// bytes under their own source identities: the link selects its parent home
// and that home's database, the alias selects the directory itself.
//
// The old collapse takes the first spelling's role, so the alias-first order
// plans no source for the home and fails. The link-first order already passed
// before the first-order fix and guards against fixing one by dropping the
// other.
func TestRawSyncHermesAliasAndInHomeSessionsLinkCaptureHome(t *testing.T) {
	for _, tc := range []struct {
		name       string
		aliasFirst bool
	}{
		{"alias first", true},
		{"link first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			transcripts := filepath.Join(home, "transcripts")
			transcript := filepath.Join(transcripts, "one.jsonl")
			require.NoError(t, os.MkdirAll(transcripts, 0o700))
			require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
			link := filepath.Join(home, "sessions")
			requireSymlinkOrSkip(t, transcripts, link)
			alias := filepath.Join(base, "alias")
			requireSymlinkOrSkip(t, transcripts, alias)
			anchor := filepath.Join(home, "state.db")
			aliasAnchor := filepath.Join(transcripts, "state.db")
			want := map[string][]string{anchor: {transcript, anchor}, aliasAnchor: {transcript}}

			spelled, entries := []string{link, alias}, []string{link, transcripts}
			if tc.aliasFirst {
				spelled, entries = []string{alias, link}, []string{transcripts, link}
			}
			cfg := loadHermesRootsConfig(t, spelled...)
			require.Equal(t, []string{transcripts}, cfg.AgentDirs[parser.AgentHermes], "both spellings share one physical root")
			store := openHermesTestCheckpoint(t)
			assertScopes := func(t *testing.T, provider parser.Provider) {
				t.Helper()
				requireHermesRawPlans(t, provider, store, want)
				_, rootIDs, _ := hermesRawPlansByKey(t, provider, store)
				require.NotEmpty(t, rootIDs[anchor])
				assert.Equal(t, rootIDs[anchor], rootIDs[aliasAnchor], "one configured root owns both sources")
				route := func(path, watchRoot string) []string {
					t.Helper()
					sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: path, WatchRoot: watchRoot})
					require.NoError(t, err)
					var keys []string
					for _, source := range sources {
						keys = append(keys, source.Key)
					}
					return keys
				}
				assert.ElementsMatch(t, []string{anchor, aliasAnchor}, route(transcript, transcripts), "a transcript event reaches both scopes")
				assert.Equal(t, []string{anchor}, route(anchor, home), "a database event reaches the home only")
			}

			watch := hermesWatchProvider(t, cfg)
			assertScopes(t, watch)
			plan, err := watch.WatchPlan(t.Context())
			require.NoError(t, err)
			var watched []string
			for _, root := range plan.Roots {
				watched = append(watched, root.Path)
			}
			assert.Contains(t, watched, home, "the home's database is watched")
			assert.Contains(t, watched, transcripts, "the transcripts are watched")

			spec, provider := hermesBackfillSpec(t, cfg, store)
			require.Len(t, spec.Roots, 1, "one physical root")
			assert.False(t, spec.Roots[0].HermesProfilesContainer)
			var paths, targets []string
			for _, entry := range spec.Entries {
				paths, targets = append(paths, entry.Path), append(targets, entry.Target)
			}
			assert.Equal(t, entries, paths, "each selector keeps its own entry in config order")
			assert.Equal(t, []string{transcripts, transcripts}, targets, "each entry is bound to the directory")
			assertScopes(t, provider)
			_, err = store.BeginBackfill(t.Context(), spec)
			require.NoError(t, err)
			resumed, provider := hermesBackfillSpec(t, loadHermesRootsConfig(t, spelled...), store)
			assert.Equal(t, spec, resumed)
			assertScopes(t, provider)
			_, err = store.BeginBackfill(t.Context(), resumed)
			require.NoError(t, err)
		})
	}
}

// Two bare sessions links and a plain directory reach two physical roots, so
// the saved ordered roots and the entries are the same whichever link points
// where. Retargeting the second link onto the plain directory's root changes
// nothing a root list or an entry path can show, so each bare entry is pinned
// to the directory it resolved to, and the resume is refused before any
// discovery. The unchanged configuration still resumes.
func TestRawSyncHermesResumeRefusesBareLinkRetargetedOntoAnotherSelectedRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	outer := filepath.Join(base, "outer")
	inner := filepath.Join(outer, "inner")
	first := filepath.Join(inner, "first")
	second := filepath.Join(outer, "second")
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	innerLink := filepath.Join(inner, "sessions")
	outerLink := filepath.Join(outer, "sessions")
	requireSymlinkOrSkip(t, first, innerLink)
	requireSymlinkOrSkip(t, first, outerLink)
	selectors := []string{innerLink, outerLink, second}
	store := openHermesTestCheckpoint(t)

	spec, _ := hermesBackfillSpec(t, loadHermesRootsConfig(t, selectors...), store)
	require.Len(t, spec.Roots, 2, "the links share a root")
	_, err = store.BeginBackfill(t.Context(), spec)
	require.NoError(t, err)

	unchanged, _ := hermesBackfillSpec(t, loadHermesRootsConfig(t, selectors...), store)
	assert.Equal(t, spec, unchanged)
	_, err = store.BeginBackfill(t.Context(), unchanged)
	require.NoError(t, err, "an unchanged multi-root configuration resumes")

	require.NoError(t, os.Remove(outerLink))
	requireSymlinkOrSkip(t, second, outerLink)
	retargeted, _ := hermesBackfillSpec(t, loadHermesRootsConfig(t, selectors...), store)
	assert.Equal(t, spec.Roots, retargeted.Roots, "the ordered saved roots cannot show the swap")
	var before, after []string
	for _, entry := range spec.Entries {
		before = append(before, entry.Path)
	}
	for _, entry := range retargeted.Entries {
		after = append(after, entry.Path)
	}
	assert.Equal(t, before, after, "neither can the entry paths")
	_, err = store.BeginBackfill(t.Context(), retargeted)
	require.ErrorIs(t, err, rawcheckpoint.ErrBackfillConflict)
}

// A profiles container and a real bare .../sessions directory that resolve to
// one physical root keep both scopes in either order: the container's own
// lexical selector expands its profiles, and the bare directory stays its
// parent home, never a container, even though the saved root carries the
// container flag. Retargeting the container link changes the selection, so the
// resume is refused.
func TestRawSyncHermesContainerAndRealBareSessionsKeepBothScopes(t *testing.T) {
	for _, tc := range []struct {
		name           string
		containerFirst bool
	}{
		{"container first", true},
		{"bare first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			sessions := filepath.Join(home, "sessions")
			writeHermesProfileState(t, filepath.Join(sessions, "alpha"), "alpha-session")
			transcript := filepath.Join(sessions, "one.jsonl")
			require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
			container := filepath.Join(base, ".hermes", "profiles")
			require.NoError(t, os.MkdirAll(filepath.Dir(container), 0o700))
			requireSymlinkOrSkip(t, sessions, container)
			anchor := filepath.Join(home, "state.db")
			alpha := filepath.Join(sessions, "alpha", "state.db")
			want := map[string][]string{anchor: {transcript, anchor}, alpha: {alpha}}

			spelled, entries := []string{sessions, container}, []string{sessions, container}
			if tc.containerFirst {
				spelled, entries = []string{container, sessions}, []string{container, sessions}
			}
			cfg := loadHermesRootsConfig(t, spelled...)
			require.Equal(t, []string{sessions}, cfg.AgentDirs[parser.AgentHermes], "both spellings share one physical root")
			store := openHermesTestCheckpoint(t)

			requireHermesRawPlans(t, hermesWatchProvider(t, cfg), store, want)
			spec, provider := hermesBackfillSpec(t, cfg, store)
			require.Len(t, spec.Roots, 1, "one physical root")
			assert.True(t, spec.Roots[0].HermesProfilesContainer, "the container selector sets the root's flag")
			var paths, targets []string
			for _, entry := range spec.Entries {
				paths, targets = append(paths, entry.Path), append(targets, entry.Target)
			}
			assert.Equal(t, entries, paths, "each scope keeps its own selector")
			assert.Equal(t, []string{sessions, sessions}, targets, "the bare directory is pinned, and so is the linked container")
			requireHermesRawPlans(t, provider, store, want)
			_, err = store.BeginBackfill(t.Context(), spec)
			require.NoError(t, err)
			resumed, provider := hermesBackfillSpec(t, loadHermesRootsConfig(t, spelled...), store)
			assert.Equal(t, spec, resumed)
			requireHermesRawPlans(t, provider, store, want)
			_, err = store.BeginBackfill(t.Context(), resumed)
			require.NoError(t, err)

			replacement := filepath.Join(base, "replacement")
			writeHermesProfileState(t, filepath.Join(replacement, "other"), "other-session")
			require.NoError(t, os.Remove(container))
			requireSymlinkOrSkip(t, replacement, container)
			selected, err := selectRawSyncBackfillProviders(loadHermesRootsConfig(t, spelled...), []string{"hermes"})
			require.NoError(t, err)
			_, err = rawSyncBackfillSpec(t.Context(), store, rawSyncBackfillConfig{RunID: spec.RunID, DeviceID: "device-a", Server: "https://sync.example.test"}, selected)
			require.ErrorIs(t, err, rawcheckpoint.ErrBackfillConflict, "a retargeted container link is refused")
		})
	}
}

// A watcher keeps the configured root it bound at load when a bare sessions
// link inside the home is retargeted afterwards: the link is its selector, not
// the root identity. Its plan still reads the link's live target (an outside
// target is never followed), as before, so only the identity and watch roots
// are asserted.
func TestRawSyncHermesRunningWatchKeepsLinkedRootAfterRetarget(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	writeHermesProfileState(t, home, "home-session")
	first, second := filepath.Join(home, "first"), filepath.Join(home, "second")
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	link := filepath.Join(home, "sessions")
	requireSymlinkOrSkip(t, first, link)
	anchor := filepath.Join(home, "state.db")
	store := openHermesTestCheckpoint(t)
	watch := hermesWatchProvider(t, loadHermesRootConfig(t, link))
	watched := func() []string {
		plan, err := watch.WatchPlan(t.Context())
		require.NoError(t, err)
		var paths []string
		for _, root := range plan.Roots {
			paths = append(paths, root.Path)
		}
		return paths
	}
	_, before, _ := hermesRawPlansByKey(t, watch, store)
	require.NotEmpty(t, before[anchor])
	watchedBefore := watched()
	assert.Contains(t, watchedBefore, first)

	require.NoError(t, os.Remove(link))
	requireSymlinkOrSkip(t, second, link)
	_, after, _ := hermesRawPlansByKey(t, watch, store)
	assert.Equal(t, before, after, "the home keeps the configured root bound at load")
	assert.Equal(t, watchedBefore, watched(), "the watch roots stay where configuration bound them")
}

// A selection saved before entries were pinned resumes only where its entry
// already proved the role: an explicit state.db, and a profiles container with
// its saved flag. An ordinary home, a real bare sessions directory and a bare
// sessions link all saved the same unpinned value as an alias of the same
// directory, so the new run cannot tell which one the old run meant and must
// start under a new run ID.
func TestRawSyncHermesOldSelectionsResumeOnlyWhenRoleIsProven(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup returns the configured root.
		setup  func(t *testing.T, base string) string
		proven bool
	}{
		{"explicit state.db", func(t *testing.T, base string) string {
			t.Helper()
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			return filepath.Join(home, "state.db")
		}, true},
		{"linked profiles container", func(t *testing.T, base string) string {
			t.Helper()
			store := filepath.Join(base, "store")
			writeHermesProfileState(t, filepath.Join(store, "alpha"), "alpha-session")
			link := filepath.Join(base, ".hermes", "profiles")
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
			requireSymlinkOrSkip(t, store, link)
			return link
		}, true},
		{"ordinary home", func(t *testing.T, base string) string {
			t.Helper()
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			return home
		}, false},
		{"real bare sessions directory", func(t *testing.T, base string) string {
			t.Helper()
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			sessions := filepath.Join(home, "sessions")
			require.NoError(t, os.MkdirAll(sessions, 0o700))
			return sessions
		}, false},
		{"bare sessions link", func(t *testing.T, base string) string {
			t.Helper()
			home := filepath.Join(base, "home")
			writeHermesProfileState(t, home, "home-session")
			target := filepath.Join(home, "transcripts")
			require.NoError(t, os.MkdirAll(target, 0o700))
			link := filepath.Join(home, "sessions")
			requireSymlinkOrSkip(t, target, link)
			return link
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root := tc.setup(t, base)
			store := openHermesTestCheckpoint(t)
			current, _ := hermesBackfillSpec(t, loadHermesRootConfig(t, root), store)
			saved := current
			saved.Entries = slices.Clone(current.Entries)
			for index := range saved.Entries {
				saved.Entries[index].Target = ""
			}
			if tc.proven {
				require.Equal(t, current.Entries, saved.Entries, "a proven role needs no pin")
			} else {
				require.NotEqual(t, current.Entries, saved.Entries, "the current selection pins the entry")
			}
			_, err = store.BeginBackfill(t.Context(), saved)
			require.NoError(t, err)

			resumed, _ := hermesBackfillSpecForRun(t, loadHermesRootConfig(t, root), store, saved.RunID)
			_, err = store.BeginBackfill(t.Context(), resumed)
			if tc.proven {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, rawcheckpoint.ErrBackfillConflict)
		})
	}
}

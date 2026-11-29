package main

import (
	"os"
	"path/filepath"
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
		var factory parser.ProviderFactory
		for _, candidate := range cfg.LocalProviderFactories() {
			if candidate.Definition().Type == parser.AgentHermes {
				factory = candidate
			}
		}
		require.NotNil(t, factory)
		sources, err := factory.NewProvider(parser.ProviderConfig{Roots: cfg.AgentDirs[parser.AgentHermes]}).Discover(t.Context())
		require.NoError(t, err)
		assert.Len(t, sources, 2, "both profiles' sessions are discovered")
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

		resumed, provider := hermesBackfillSpec(t, loadHermesRootConfig(t, link), checkpoint)
		assert.Equal(t, spec, resumed)
		assert.ElementsMatch(t, want, hermesRawSourceKeys(t, provider))
	})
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

// A state.db linked to a file with another name stays a selector for its
// directory, and raw capture does not follow a linked database, so the home
// fails closed as incomplete discovery instead of capturing another
// directory.
func TestRawSyncHermesLinkedStateDBFileFailsClosed(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "sessions"), 0o700))
	store := filepath.Join(base, "db-store")
	writeHermesProfileState(t, store, "linked-session")
	target := filepath.Join(store, "hermes.sqlite")
	require.NoError(t, os.Rename(filepath.Join(store, "state.db"), target))
	writeHermesProfileState(t, base, "decoy-session")
	requireSymlinkOrSkip(t, target, filepath.Join(home, "state.db"))

	cfg := loadHermesRootConfig(t, filepath.Join(home, "state.db"))
	t.Logf("configured roots after loading: %v", cfg.AgentDirs[parser.AgentHermes])

	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), hermesWatchProvider(t, cfg))
	t.Logf("discovery: complete=%v err=%v sources=%v", discovery.Complete, err, discovery.Sources)
	assert.False(t, discovery.Complete)
	for _, source := range discovery.Sources {
		assert.NotEqual(t, filepath.Join(base, "state.db"), source.Key, "the decoy parent database is never captured")
		assert.NotEqual(t, filepath.Join(store, "state.db"), source.Key)
	}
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
}

// A bare .../sessions that links to a differently named directory inside the
// same home is still that home's transcript directory.
func TestRawSyncHermesSessionsLinkWithinHomeUsesParentHome(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	writeHermesProfileState(t, home, "home-session")
	transcripts := filepath.Join(home, "transcripts")
	require.NoError(t, os.MkdirAll(transcripts, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(transcripts, "one.jsonl"), []byte(`{"role":"user","content":"hello"}`+"\n"), 0o600))
	link := filepath.Join(home, "sessions")
	requireSymlinkOrSkip(t, transcripts, link)

	cfg := loadHermesRootConfig(t, link)
	key, locals := hermesRawPlanLocals(t, hermesWatchProvider(t, cfg))

	assert.Equal(t, filepath.Join(home, "state.db"), key)
	assert.ElementsMatch(t, []string{filepath.Join(transcripts, "one.jsonl"), filepath.Join(home, "state.db")}, locals)
}

// An explicit .../state.db that links to another home's state.db stays a
// selector for its own directory: configuration resolves only that directory,
// so watch, backfill and resume keep the configured home whether or not the
// link exists, the linked database fails the regular-file check, and nothing
// in the other home is watched or uploaded.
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
		require.Equal(t, []string{link}, cfg.AgentDirs[parser.AgentHermes])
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
			assert.ErrorContains(t, err, filepath.Join(selected, "state.db")+" is not a regular file")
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
				discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
				assert.False(t, discovery.Complete, "external transcripts keep the pass incomplete")
				assert.ErrorContains(t, err, "add "+target+" to hermes_sessions_dirs")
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
	assert.ErrorContains(t, err, "add "+target+" to hermes_sessions_dirs")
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
		assert.ErrorContains(t, err, "configure "+filepath.Join(store, "state.db"))
		assert.Empty(t, plans)
	}
}

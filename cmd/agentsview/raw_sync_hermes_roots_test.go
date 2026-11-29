package main

import (
	"os"
	"path/filepath"
	"strconv"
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
	dataDir := testDataDir(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HERMES_SESSIONS_DIR", "")
	body := "hermes_sessions_dirs = [" + strconv.Quote(root) + "]\n"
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

// A state.db link to a file with another name resolves before providers see
// it, and raw capture does not follow a linked database, so the root fails
// closed instead of capturing another directory as the home.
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

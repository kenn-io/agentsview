package remotesync_test

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/parser/windsurf"
	"go.kenn.io/agentsview/internal/remotesync"
)

func resolveTargetsForTest(t *testing.T, cfg config.Config) remotesync.TargetSet {
	t.Helper()
	targets, err := remotesync.ResolveTargets(t.Context(), cfg)
	require.NoError(t, err)
	return targets
}

func TestResolveTargetsExcludesNonLocalStructuredSessionSources(t *testing.T) {
	const localMachine = "0123456789abcdef0123456789abcdef"
	const foreignMachine = "remote-host"
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dataDir := filepath.Join(home, "data")
	localRoot := filepath.Join(home, "local-copilot")
	localStructuredRoot := filepath.Join(home, "local-structured-copilot")
	foreignRoot := filepath.Join(localRoot, "session-state", "foreign-copilot")
	for _, dir := range []string{dataDir, localRoot, localStructuredRoot, foreignRoot} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	localSession := filepath.Join(localRoot, "session-state", "local.jsonl")
	foreignSession := filepath.Join(foreignRoot, "foreign.jsonl")
	require.NoError(t, os.WriteFile(localSession, []byte("local\n"), 0o600))
	require.NoError(t, os.WriteFile(foreignSession, []byte("foreign\n"), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	for _, def := range parser.Registry {
		if def.DefaultRootEnvVar != "" {
			t.Setenv(def.DefaultRootEnvVar, "")
		}
		if def.EnvVar != "" {
			t.Setenv(def.EnvVar, "")
		}
	}
	for _, envVar := range config.MetaHarnessEnvVars() {
		t.Setenv(envVar, "")
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		fmt.Appendf(nil, `
copilot_dirs = [%q]

[[session_sources]]
agent = "copilot"
dir = %q

[[session_sources]]
agent = "copilot"
dir = %q
machine = %q
`, localRoot, localStructuredRoot, foreignRoot, foreignMachine),
		0o600,
	))

	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "telemetry-install-id"), []byte(localMachine), 0o600))
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	require.Equal(t, localMachine, cfg.InstallationID)
	targets := resolveTargetsForTest(t, cfg)

	assert.ElementsMatch(t, []string{localRoot, localStructuredRoot},
		targets.Dirs[parser.AgentCopilot])
	assert.NotContains(t, targets.Dirs[parser.AgentCopilot], foreignRoot,
		"a source attributed to another machine must not be re-exported as local")
	assert.Contains(t, targets.ForbiddenRoots, foreignRoot)
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	var manifestPaths []string
	for _, file := range manifest.Files {
		manifestPaths = append(manifestPaths, file.Path)
	}
	assert.Contains(t, manifestPaths, localSession)
	assert.NotContains(t, manifestPaths, foreignSession,
		"an allowed ancestor must not re-export its nested foreign source")
}

func TestResolveTargetsFiltersAndIncludesSpecialFiles(t *testing.T) {
	root := t.TempDir()
	claudeDir := filepath.Join(root, "claude")
	missingDir := filepath.Join(root, "missing")
	codexDir := filepath.Join(root, ".codex", "sessions")
	crushDB := filepath.Join(root, "crush.db")
	require.NoError(t, os.WriteFile(crushDB, nil, 0o600))
	devinDir := filepath.Join(root, "devin")
	warpDir := filepath.Join(root, "warp")
	aiderRoot := filepath.Join(root, "code")
	aiderHistory := filepath.Join(aiderRoot, "repo", aider.AiderHistoryFileName())
	windsurfUserRoot := filepath.Join(root, "Windsurf", "User")
	windsurfWorkspaceRoot := filepath.Join(windsurfUserRoot, "workspaceStorage")
	windsurfWorkspaceDir := filepath.Join(windsurfWorkspaceRoot, "workspace-a")
	windsurfStateDB := filepath.Join(windsurfWorkspaceDir, windsurf.WindsurfStateDBName)
	windsurfStateWAL := windsurfStateDB + "-wal"
	windsurfStateSHM := windsurfStateDB + "-shm"
	windsurfWorkspaceJSON := filepath.Join(windsurfWorkspaceDir, "workspace.json")
	windsurfSecret := filepath.Join(windsurfWorkspaceDir, "extension-secret.json")
	require.NoError(t, os.MkdirAll(claudeDir, 0o755))
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.MkdirAll(devinDir, 0o755))
	require.NoError(t, os.MkdirAll(warpDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(aiderHistory), 0o755))
	require.NoError(t, os.MkdirAll(windsurfWorkspaceDir, 0o755))
	require.NoError(t, os.WriteFile(aiderHistory, []byte("# aider\n"), 0o644))
	require.NoError(t, os.WriteFile(windsurfStateDB, []byte("state"), 0o644))
	require.NoError(t, os.WriteFile(windsurfStateWAL, []byte("wal"), 0o644))
	require.NoError(t, os.WriteFile(windsurfStateSHM, []byte("shm"), 0o644))
	require.NoError(t, os.WriteFile(windsurfWorkspaceJSON, []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(windsurfSecret, []byte("secret"), 0o644))
	codexIndex := filepath.Join(root, ".codex", parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(codexIndex, []byte("{}\n"), 0o644))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir, missingDir},
			parser.AgentCodex:  {codexDir},
			parser.AgentCrush:  {crushDB},
			parser.AgentDevin:  {devinDir, t.TempDir()},
			parser.AgentGoose:  {missingDir},
			parser.AgentWarp:   {warpDir},
			parser.AgentAider:  {aiderRoot},
			parser.AgentZed:    {filepath.Join(root, "zed")},
			parser.AgentWindsurf: {
				windsurfUserRoot,
			},
		},
	})

	assert.Equal(t, []string{claudeDir}, targets.Dirs[parser.AgentClaude])
	assert.Equal(t, []string{codexDir}, targets.Dirs[parser.AgentCodex])
	assert.ElementsMatch(t, []string{"Charm Crush", "Devin", "Warp"}, targets.UnsupportedAgents)
	assert.NotContains(t, targets.Dirs, parser.AgentDevin)
	assert.NotContains(t, targets.Dirs, parser.AgentWarp)
	assert.Equal(t, []string{aiderHistory}, targets.Dirs[parser.AgentAider])
	assert.NotContains(t, targets.Dirs, parser.AgentZed)
	assert.Equal(t, []string{windsurfUserRoot}, targets.Dirs[parser.AgentWindsurf])
	assert.NotContains(t, targets.Dirs[parser.AgentWindsurf], windsurfWorkspaceRoot)
	assert.ElementsMatch(t, []string{
		windsurfStateDB,
		windsurfWorkspaceJSON,
	}, targets.Files[parser.AgentWindsurf])
	assert.NotContains(t, targets.Files[parser.AgentWindsurf], windsurfStateWAL)
	assert.NotContains(t, targets.Files[parser.AgentWindsurf], windsurfStateSHM)
	assert.NotContains(t, targets.Files[parser.AgentWindsurf], windsurfSecret)
	assert.Contains(t, targets.ProviderExtraFiles[parser.AgentCodex], codexIndex)
}

func TestResolveTargetsExcludesRemoteSyncExcludedAgentState(t *testing.T) {
	root := t.TempDir()
	chatDB := filepath.Join(root, "chat.db")
	for _, path := range []string{
		chatDB,
		chatDB + "-wal",
		chatDB + "-shm",
		chatDB + "-journal",
	} {
		require.NoError(t, os.WriteFile(path, []byte("sqlite"), 0o644))
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "credentials.json"), []byte("secret"), 0o600,
	))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentTrae: {root},
		},
	})

	assert.NotContains(t, targets.Dirs, parser.AgentTrae)
	assert.NotContains(t, targets.Files, parser.AgentTrae)
	assert.Equal(t, []string{filepath.Clean(root)}, targets.ForbiddenRoots,
		"excluded-provider roots must remain as transfer boundaries")
}

// TestResolveTargetsExcludesAugureDesktopState pins the Augure Desktop
// remote-sync exclusion: the fork's roots hold a raw WAL-backed state.db
// plus non-transcript application state, so the whole root stays local and
// is advertised only as a forbidden boundary.
func TestResolveTargetsExcludesAugureDesktopState(t *testing.T) {
	root := t.TempDir()
	stateDB := filepath.Join(root, "state.db")
	for _, path := range []string{
		stateDB,
		stateDB + "-wal",
		stateDB + "-shm",
		stateDB + "-journal",
	} {
		require.NoError(t, os.WriteFile(path, []byte("sqlite"), 0o644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sessions"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "application_state.json"), []byte("state"), 0o600,
	))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAugureDesktop: {root},
		},
	})

	assert.NotContains(t, targets.Dirs, parser.AgentAugureDesktop)
	assert.NotContains(t, targets.Files, parser.AgentAugureDesktop)
	assert.Equal(t, []string{filepath.Clean(root)}, targets.ForbiddenRoots,
		"excluded-provider roots must remain as transfer boundaries")
}

func TestResolveTargetsExcludesTraeProfile(t *testing.T) {
	root := t.TempDir()
	traeRoot := filepath.Join(root, "TRAE", "User")
	claudeRoot := filepath.Join(root, "claude")
	require.NoError(t, os.MkdirAll(traeRoot, 0o755))
	require.NoError(t, os.MkdirAll(claudeRoot, 0o755))

	targets := resolveTargetsForTest(t, config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentTrae:   {traeRoot},
		parser.AgentClaude: {claudeRoot},
	}})
	assert.NotContains(t, targets.Dirs, parser.AgentTrae)
	assert.Equal(t, []string{claudeRoot}, targets.Dirs[parser.AgentClaude])
}

// TestResolveTargetsOmitsAllowedTargetsInsideForbiddenRoots pins the fix
// for overlapping directory overrides: an allowed agent's root nested
// inside an excluded agent's root must be omitted from the advertised
// TargetSet — not advertised and then rejected — so an honest client
// echoing the advertised set syncs the remaining targets instead of
// failing the whole request with 403.
func TestResolveTargetsOmitsAllowedTargetsInsideForbiddenRoots(t *testing.T) {
	base := t.TempDir()
	traeRoot := filepath.Join(base, "trae")
	nestedClaude := filepath.Join(traeRoot, "claude")
	outsideClaude := filepath.Join(base, "claude")
	require.NoError(t, os.MkdirAll(nestedClaude, 0o755))
	require.NoError(t, os.MkdirAll(outsideClaude, 0o755))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentTrae:   {traeRoot},
			parser.AgentClaude: {nestedClaude, outsideClaude},
		},
	})

	assert.Equal(t, []string{outsideClaude}, targets.Dirs[parser.AgentClaude],
		"nested root must be dropped from the advertised set, siblings kept")
	assert.Equal(t, []string{traeRoot}, targets.ForbiddenRoots)

	selected, ok := remotesync.SelectAllowedTargets(targets, targets)
	require.True(t, ok,
		"a client echoing the advertised set must not be rejected")
	assert.Equal(t, []string{outsideClaude}, selected.Dirs[parser.AgentClaude])
}

// TestResolveTargetsDropsFileScopedAgentWhenSessionFilesForbidden guards
// the file-scoped pairing invariant: when a forbidden root swallows a
// file-scoped agent's curated session files but not its advertised root,
// both halves must be dropped — otherwise the agent would degrade to a
// raw directory target and expose settings and caches its file scoping
// exists to keep unreachable.
func TestResolveTargetsDropsFileScopedAgentWhenSessionFilesForbidden(
	t *testing.T,
) {
	base := t.TempDir()
	rooRoot := filepath.Join(base, "globalStorage", "rooveterinaryinc.roo-cline")
	tasksDir := filepath.Join(rooRoot, "tasks")
	taskDir := filepath.Join(tasksDir, "task-1")
	require.NoError(t, os.MkdirAll(taskDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(taskDir, "history_item.json"),
		[]byte(`{"id":"task-1","ts":1,"task":"t"}`), 0o644,
	))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentTrae:    {tasksDir},
			parser.AgentRooCode: {rooRoot},
		},
	})

	assert.Equal(t, []string{tasksDir}, targets.ForbiddenRoots)
	assert.NotContains(t, targets.Dirs, parser.AgentRooCode,
		"file-scoped root must not survive as a raw directory target")
	assert.NotContains(t, targets.Files, parser.AgentRooCode)
}

// TestResolveTargetsPoolsideNarrowsToTrajectories ensures the HTTP
// remote-sync resolver narrows Poolside's application-data root to
// only the trajectories/ subdirectory, preventing unrelated config,
// caches, or credentials from being archived.
func TestResolveTargetsPoolsideNarrowsToTrajectories(t *testing.T) {
	root := t.TempDir()
	trajectoriesDir := filepath.Join(root, "trajectories")
	settingsFile := filepath.Join(root, "config.json")
	require.NoError(t, os.MkdirAll(trajectoriesDir, 0o755))
	require.NoError(t, os.WriteFile(settingsFile, []byte(`{"api_key":"sk-secret"}`), 0o644))

	targets := resolveTargetsForTest(t, config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentPoolside: {root},
	}})

	require.Len(t, targets.Dirs[parser.AgentPoolside], 1,
		"Poolside must resolve to exactly one directory (trajectories/)")
	assert.Equal(t, trajectoriesDir, targets.Dirs[parser.AgentPoolside][0],
		"resolved target must be the trajectories/ subdirectory, not the parent root")
	assert.NotContains(t, targets.Dirs[parser.AgentPoolside], root,
		"the application-data root itself must not be an archived target")
}

// TestResolveTargetsPoolsideSkipsMissingTrajectories ensures the HTTP
// resolver emits nothing when the trajectories/ subdirectory does not
// exist.
func TestResolveTargetsPoolsideSkipsMissingTrajectories(t *testing.T) {
	root := t.TempDir()

	targets := resolveTargetsForTest(t, config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentPoolside: {root},
	}})

	assert.NotContains(t, targets.Dirs, parser.AgentPoolside,
		"a Poolside root without trajectories/ must not produce a target")
}

// TestResolveTargetsPoolsideTrajectoriesRoot verifies the HTTP resolver
// handles a configured root that IS already the trajectories/ directory,
// using it as-is without producing trajectories/trajectories/.
func TestResolveTargetsPoolsideTrajectoriesRoot(t *testing.T) {
	trajectoriesDir := filepath.Join(t.TempDir(), "trajectories")
	require.NoError(t, os.MkdirAll(trajectoriesDir, 0o755))

	targets := resolveTargetsForTest(t, config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentPoolside: {trajectoriesDir},
	}})

	require.Len(t, targets.Dirs[parser.AgentPoolside], 1)
	assert.Equal(t, trajectoriesDir, targets.Dirs[parser.AgentPoolside][0],
		"a trajectories/ root must be used as-is, not appended to")
}

func TestResolveTargetsExpandsHermesProfilesWithDatabaseFiles(t *testing.T) {
	profilesRoot := filepath.Join(t.TempDir(), ".hermes", "profiles")
	withSessions := filepath.Join(profilesRoot, "research")
	databaseOnly := filepath.Join(profilesRoot, "database-only")
	require.NoError(t, os.MkdirAll(filepath.Join(withSessions, "sessions"), 0o755))
	require.NoError(t, os.MkdirAll(databaseOnly, 0o755))
	for _, path := range []string{
		filepath.Join(withSessions, "state.db"),
		filepath.Join(withSessions, "state.db-wal"),
		filepath.Join(withSessions, "state.db-shm"),
		filepath.Join(withSessions, "state.db-journal"),
		filepath.Join(databaseOnly, "state.db"),
	} {
		require.NoError(t, os.WriteFile(path, []byte("sqlite"), 0o644))
	}

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {profilesRoot},
		},
	})

	assert.ElementsMatch(t, []string{
		filepath.Join(withSessions, "sessions"),
		filepath.Join(databaseOnly, "state.db"),
	}, targets.Dirs[parser.AgentHermes])
	assert.Equal(t, []string{filepath.Join(withSessions, "state.db")}, targets.ProviderExtraFiles[parser.AgentHermes])
}

func TestResolveTargetsIncludesFlatCustomHermesRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "custom", "hermes-archive")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "child.jsonl"), []byte("{}\n"), 0o644,
	))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {root},
		},
	})

	assert.Equal(t, []string{root}, targets.Dirs[parser.AgentHermes])
	assert.Empty(t, targets.ExtraFiles)
}

func TestResolveTargetsLeavesAutomaticOrcaHomesLocal(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENTSVIEW_DATA_DIR", filepath.Join(home, "data"))
	t.Setenv("ANTIGRAVITY_DIR", "")
	t.Setenv("ORCA_USER_DATA_PATH", filepath.Join(home, "orca"))
	t.Setenv("ORCA_USER_DATA", filepath.Join(home, "orca"))
	standard := filepath.Join(home, ".gemini", "antigravity")
	chats := filepath.Join(home, "orca", "agy-sessions")
	shared := filepath.Join(home, "orca", "antigravity-chat", "antigravity-acp")
	one, two := filepath.Join(chats, "one"), filepath.Join(chats, "two")
	for _, dir := range []string{standard, shared, filepath.Join(one, "conversations"), filepath.Join(two, "conversations")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	require.Contains(t, cfg.ResolveDirs(parser.AgentAntigravity), chats)
	targets := resolveTargetsForTest(t, cfg)
	assert.Equal(t, []string{standard}, targets.Dirs[parser.AgentAntigravity])

	t.Run("explicit sources", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		for _, root := range []string{chats, one} {
			data := fmt.Appendf(nil, "[[session_sources]]\nagent = \"antigravity\"\ndir = %q\n", root)
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), data, 0o600))
			selected, err := config.LoadMinimal()
			require.NoError(t, err)
			got := resolveTargetsForTest(t, selected)
			want := []string{standard, one}
			if root == chats {
				want = append(want, two)
			}
			assert.ElementsMatch(t, want, got.Dirs[parser.AgentAntigravity])
		}
	})

	t.Run("default alias", func(t *testing.T) {
		if err := os.Symlink(shared, filepath.Join(home, ".gemini", "antigravity-ide")); err != nil {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		aliased, err := config.LoadMinimal()
		require.NoError(t, err)
		got := resolveTargetsForTest(t, aliased)
		assert.Equal(t, []string{standard}, got.Dirs[parser.AgentAntigravity])
	})

	t.Run("overlapping roots", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		t.Setenv("HOME", dataDir)
		t.Setenv("USERPROFILE", dataDir)
		require.NoError(t, os.MkdirAll(filepath.Join(dataDir, ".gemini"), 0o700))
		if err := os.Symlink(two, filepath.Join(dataDir, ".gemini", "antigravity-ide")); err != nil && runtime.GOOS != "windows" {
			require.NoError(t, err)
		}
		require.NoError(t, os.WriteFile(filepath.Join(one, "conversations", "selected.pb"), []byte("selected chat"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(two, "login.json"), []byte("private sibling"), 0o600))
		// This would match Kimi's layout without the forbidden sibling root.
		require.NoError(t, os.WriteFile(filepath.Join(two, "wire.jsonl"), []byte("private sibling"), 0o600))
		data := fmt.Appendf(nil, "[[session_sources]]\nagent = \"antigravity\"\ndir = %q\n", one)
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), data, 0o600))
		selected, err := config.LoadMinimal()
		require.NoError(t, err)
		selected.AgentDirs = map[parser.AgentType][]string{
			parser.AgentAntigravity: selected.ResolveDirs(parser.AgentAntigravity),
			parser.AgentKimi:        {filepath.Dir(chats)},
		}
		got := resolveTargetsForTest(t, selected)
		require.Contains(t, got.Dirs[parser.AgentKimi], filepath.Dir(chats))
		assert.Equal(t, []string{one}, got.Dirs[parser.AgentAntigravity])
		_, allowed := remotesync.SelectAllowedFiles(got, []string{filepath.Join(two, "login.json")})
		assert.False(t, allowed)
		var buf bytes.Buffer
		require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, got))
		assert.True(t, bytes.Contains(buf.Bytes(), []byte("selected chat")))
		assert.False(t, bytes.Contains(buf.Bytes(), []byte("private sibling")))
	})

	t.Setenv("ANTIGRAVITY_DIR", chats)
	cfg, err = config.LoadMinimal()
	require.NoError(t, err)
	targets = resolveTargetsForTest(t, cfg)
	assert.ElementsMatch(t, []string{one, two}, targets.Dirs[parser.AgentAntigravity])
}

func TestResolveTargetsExpandsAntigravityCLIMetaHarnessContainer(t *testing.T) {
	container := filepath.Join(t.TempDir(), ".t3", "userdata", "providers", "antigravity")
	acpA := filepath.Join(container, "inst-a", "antigravity-acp")
	acpB := filepath.Join(container, "inst-b", "antigravity-acp")
	cfgA := filepath.Join(container, "inst-a", "config")
	for _, dir := range []string{
		filepath.Join(acpA, "conversations"),
		filepath.Join(acpB, "conversations"),
		cfgA,
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	// Put a config file in sibling config/ and real SQLite summary DBs in each instance.
	require.NoError(t, os.WriteFile(filepath.Join(cfgA, "config.json"), []byte(`{}`), 0o600))
	for _, root := range []string{acpA, acpB} {
		dbtest.SetAntigravityTitle(t, root, "Session Title")
	}

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {container},
		},
	})

	assert.Equal(t, []string{acpA, acpB}, targets.Dirs[parser.AgentAntigravityCLI])
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	paths := make([]string, 0, len(manifest.Files))
	for _, entry := range manifest.Files {
		paths = append(paths, entry.Path)
	}
	assert.Contains(t, paths, filepath.Join(acpA, parser.AntigravitySummariesDBName))
	assert.Contains(t, paths, filepath.Join(acpB, parser.AntigravitySummariesDBName))
	assert.NotContains(t, paths, filepath.Join(acpA, parser.AntigravitySummariesDBName+"-wal"),
		"snapshotted summary DB WAL must not appear as a loose manifest entry")
	assert.NotContains(t, paths, filepath.Join(cfgA, "config.json"),
		"sibling instance config directory must stay out of antigravity-cli remote sync targets")
}

func TestResolveTargetsFailsClosedOnUnreadableAntigravityCLIContainer(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 requires non-root unix")
	}
	container := filepath.Join(t.TempDir(), ".t3", "userdata", "providers", "antigravity")
	require.NoError(t, os.MkdirAll(container, 0o755))
	require.NoError(t, os.Chmod(container, 0o000))
	t.Cleanup(func() { _ = os.Chmod(container, 0o755) })

	_, err := remotesync.ResolveTargets(t.Context(), config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {container},
		},
	})
	require.Error(t, err)
}

func TestResolveTargetsSkipsSessionlessHermesProfileCredentials(t *testing.T) {
	profileRoot := filepath.Join(t.TempDir(), ".hermes", "profiles", "sessions")
	require.NoError(t, os.MkdirAll(profileRoot, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(profileRoot, ".env"), []byte("TOKEN=secret\n"), 0o600,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(profileRoot, "auth.json"), []byte(`{"token":"secret"}`), 0o600,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(profileRoot, "debug.jsonl"), []byte("not a session\n"), 0o600,
	))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {profileRoot},
		},
	})

	assert.NotContains(t, targets.Dirs, parser.AgentHermes)
	assert.Empty(t, targets.ExtraFiles)
}

func TestResolveTargetsSkipsAiderHomeRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.UserHomeDir does not use HOME on Windows")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	aiderHistory := filepath.Join(home, "repo", aider.AiderHistoryFileName())
	require.NoError(t, os.MkdirAll(filepath.Dir(aiderHistory), 0o755))
	require.NoError(t, os.WriteFile(aiderHistory, []byte("# aider\n"), 0o644))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAider: {home + string(filepath.Separator)},
		},
	})

	assert.NotContains(t, targets.Dirs, parser.AgentAider)
}

func TestSelectAllowedTargetsReturnsResolvedValues(t *testing.T) {
	allowed := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentClaude:   {"/srv/claude", "/srv/claude-extra"},
			parser.AgentWindsurf: {"/srv/Windsurf/User"},
		},
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {
				"/srv/Windsurf/User/workspaceStorage/a/state.vscdb",
				"/srv/Windsurf/User/workspaceStorage/a/workspace.json",
			},
		},
		ExtraFiles: []string{"/srv/.codex/session_index.jsonl"},
	}
	requested := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentClaude:   {"/srv/claude-extra"},
			parser.AgentWindsurf: {"/srv/Windsurf/User"},
		},
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {
				"/srv/Windsurf/User/workspaceStorage/a/state.vscdb",
			},
		},
		ExtraFiles: []string{"/srv/.codex/session_index.jsonl"},
	}

	selected, ok := remotesync.SelectAllowedTargets(allowed, requested)

	require.True(t, ok)
	assert.Equal(t, []string{"/srv/claude-extra"}, selected.Dirs[parser.AgentClaude])
	assert.Equal(t, []string{"/srv/Windsurf/User"}, selected.Dirs[parser.AgentWindsurf])
	assert.Equal(t, []string{
		"/srv/Windsurf/User/workspaceStorage/a/state.vscdb",
	}, selected.Files[parser.AgentWindsurf])
	assert.Equal(t, []string{"/srv/.codex/session_index.jsonl"}, selected.ExtraFiles)
}

func TestSelectAllowedTargetsPreservesCuratedSelectionOrder(t *testing.T) {
	allowed := remotesync.TargetSet{
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {"/srv/editor/a/state.vscdb", "/srv/editor/b/state.vscdb"},
		},
		ExtraFiles: []string{"/srv/shared/a.json", "/srv/shared/b.json"},
		ProviderExtraFiles: map[parser.AgentType][]string{
			parser.AgentCodex: {"/srv/codex/a.jsonl", "/srv/codex/b.jsonl"},
		},
	}
	requested := remotesync.TargetSet{
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {"/srv/editor/b/state.vscdb", "/srv/editor/a/state.vscdb", "/srv/editor/b/state.vscdb"},
		},
		ExtraFiles: []string{"/srv/shared/b.json", "/srv/shared/a.json", "/srv/shared/b.json"},
		ProviderExtraFiles: map[parser.AgentType][]string{
			parser.AgentCodex: {"/srv/codex/b.jsonl", "/srv/codex/a.jsonl", "/srv/codex/b.jsonl"},
		},
	}

	selected, ok := remotesync.SelectAllowedTargets(allowed, requested)

	require.True(t, ok)
	assert.Equal(t, []string{"/srv/editor/b/state.vscdb", "/srv/editor/a/state.vscdb", "/srv/editor/b/state.vscdb"}, selected.Files[parser.AgentWindsurf])
	assert.Equal(t, []string{"/srv/shared/b.json", "/srv/shared/a.json", "/srv/shared/b.json"}, selected.ExtraFiles)
	assert.Equal(t, []string{"/srv/codex/b.jsonl", "/srv/codex/a.jsonl", "/srv/codex/b.jsonl"}, selected.ProviderExtraFiles[parser.AgentCodex])
}

func TestSelectAllowedTargetsRequiresExactProviderFile(t *testing.T) {
	allowed := remotesync.TargetSet{
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {"/srv/editor/state.vscdb"},
		},
		ProviderExtraFiles: map[parser.AgentType][]string{
			parser.AgentCodex: {"/srv/codex/index.jsonl"},
		},
	}
	for _, tt := range []struct {
		name      string
		requested remotesync.TargetSet
	}{
		{
			name: "normalized spelling",
			requested: remotesync.TargetSet{Files: map[parser.AgentType][]string{
				parser.AgentWindsurf: {"/srv/editor/state.vscdb", "/srv/editor/./state.vscdb"},
			}},
		},
		{
			name: "other provider file",
			requested: remotesync.TargetSet{Files: map[parser.AgentType][]string{
				parser.AgentClaude: {"/srv/editor/state.vscdb"},
			}},
		},
		{
			name: "other provider extra file",
			requested: remotesync.TargetSet{ProviderExtraFiles: map[parser.AgentType][]string{
				parser.AgentClaude: {"/srv/codex/index.jsonl"},
			}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := remotesync.SelectAllowedTargets(allowed, tt.requested)
			assert.False(t, ok)
		})
	}
}

func TestSelectAllowedTargetsRetainsForbiddenRootsAndRejectsForbiddenDelta(t *testing.T) {
	root := t.TempDir()
	allowedRoot := filepath.Join(root, "sessions")
	forbiddenRoot := filepath.Join(allowedRoot, ".forbidden-provider")
	secret := filepath.Join(forbiddenRoot, "chat.db")
	keep := filepath.Join(allowedRoot, "session.jsonl")
	require.NoError(t, os.MkdirAll(forbiddenRoot, 0o755))
	require.NoError(t, os.WriteFile(keep, []byte("session"), 0o644))
	require.NoError(t, os.WriteFile(secret, []byte("authentication state"), 0o600))

	allowed := remotesync.TargetSet{
		Dirs:           map[parser.AgentType][]string{parser.AgentClaude: {allowedRoot}},
		ForbiddenRoots: []string{forbiddenRoot},
	}
	selected, ok := remotesync.SelectAllowedTargets(allowed, remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentClaude: {allowedRoot}},
	})

	require.True(t, ok)
	assert.Equal(t, []string{forbiddenRoot}, selected.ForbiddenRoots,
		"archive and manifest writers need the server-resolved boundary")
	_, ok = remotesync.SelectAllowedFiles(allowed, []string{secret})
	assert.False(t, ok,
		"the delta request must reject a forbidden file even under an allowed root")
}

func TestSelectAllowedTargetsRejectsFileScopedDirOnlyRequest(t *testing.T) {
	allowed := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentWindsurf: {"/srv/Windsurf/User"},
		},
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {
				"/srv/Windsurf/User/workspaceStorage/a/state.vscdb",
			},
		},
	}
	requested := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentWindsurf: {"/srv/Windsurf/User"},
		},
	}

	_, ok := remotesync.SelectAllowedTargets(allowed, requested)

	assert.False(t, ok)
	assert.False(t, remotesync.TargetSetAllowed(allowed, requested))
}

func TestSelectAllowedTargetsRejectsUnresolvedValues(t *testing.T) {
	allowed := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"/srv/claude"},
		},
	}
	requested := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"/etc"},
		},
	}

	_, ok := remotesync.SelectAllowedTargets(allowed, requested)

	assert.False(t, ok)
	assert.False(t, remotesync.TargetSetAllowed(allowed, requested))
}

func TestSelectAllowedFiles(t *testing.T) {
	allowed := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"/srv/.claude/projects"},
			parser.AgentAider:  {"/srv/proj/.aider.chat.history.md"},
			parser.AgentCodex: {
				`C:\srv\.codex\sessions`,
				`\\server\share\.codex\sessions`,
			},
		},
		ExtraFiles: []string{"/srv/.codex/session_index.jsonl"},
	}
	tests := []struct {
		name  string
		files []string
		ok    bool
	}{
		{"under allowed dir", []string{"/srv/.claude/projects/p/s.jsonl"}, true},
		{"nested under allowed dir", []string{"/srv/.claude/projects/a/b/subagents/agent-c.jsonl"}, true},
		{"exact extra file", []string{"/srv/.codex/session_index.jsonl"}, true},
		{"exact allowed dir root", []string{"/srv/.claude/projects"}, false},
		{"exact aider file root", []string{"/srv/proj/.aider.chat.history.md"}, true},
		{"windows drive path under allowed dir", []string{
			`C:\srv\.codex\sessions\2026\rollout-s.jsonl`,
		}, true},
		{"unc path under allowed unc root", []string{
			`\\server\share\.codex\sessions\2026\rollout-s.jsonl`,
		}, true},
		{"posix path colliding with drive root archive name", []string{
			"/__drive_C/srv/.codex/sessions/rollout-example.jsonl",
		}, false},
		{"posix path colliding with unc root archive name", []string{
			"/__unc/server/share/.codex/sessions/rollout-example.jsonl",
		}, false},
		{"outside allowed dirs", []string{"/etc/passwd"}, false},
		{"prefix sibling escape", []string{"/srv/.claude/projects-evil/x"}, false},
		{"dot dot traversal", []string{"/srv/.claude/projects/../../etc/passwd"}, false},
		{"relative path rejected", []string{"srv/.claude/projects/p/s.jsonl"}, false},
		{"one bad entry rejects all", []string{
			"/srv/.claude/projects/p/s.jsonl", "/etc/passwd",
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			selected, ok := remotesync.SelectAllowedFiles(allowed, tt.files)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.files, selected)
			} else {
				assert.Nil(t, selected)
			}
		})
	}
}

func TestSelectAllowedFilesCuratedSelection(t *testing.T) {
	allowed := remotesync.TargetSet{
		Files: map[parser.AgentType][]string{
			parser.AgentRooCode:  {"/srv/roo/tasks/session-a/ui_messages.json"},
			parser.AgentZed:      {"/srv/zed/threads/threads.db"},
			parser.AgentWindsurf: {"/srv/editor/state.vscdb"},
		},
		ExtraFiles: []string{"/srv/shared/index.json"},
		ProviderExtraFiles: map[parser.AgentType][]string{
			parser.AgentCodex: {"/srv/codex/session_index.jsonl"},
		},
	}
	for _, tt := range []struct {
		name  string
		files []string
		want  []string
		ok    bool
	}{
		{
			name: "verbatim snapshot and extra files keep request order",
			files: []string{
				"/srv/codex/session_index.jsonl", "/srv/zed/threads/threads.db",
				"/srv/shared/index.json", "/srv/roo/tasks/session-a/ui_messages.json",
				"/srv/zed/threads/threads.db",
			},
			want: []string{
				"/srv/codex/session_index.jsonl", "/srv/zed/threads/threads.db",
				"/srv/shared/index.json", "/srv/roo/tasks/session-a/ui_messages.json",
				"/srv/zed/threads/threads.db",
			},
			ok: true,
		},
		{name: "normalized spelling", files: []string{"/srv/zed/threads/threads.db", "/srv/zed/threads/./threads.db"}},
		{name: "sanitized file", files: []string{"/srv/zed/threads/threads.db", "/srv/editor/state.vscdb"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			selected, ok := remotesync.SelectAllowedFiles(allowed, tt.files)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, selected)
		})
	}
}

func TestSelectAllowedFilesRejectsSymlinkAncestorEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on windows")
	}
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.jsonl")
	require.NoError(t, os.WriteFile(victim, []byte("secret"), 0o644))

	root := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	nested := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	legit := filepath.Join(nested, "s.jsonl")
	require.NoError(t, os.WriteFile(legit, []byte("session"), 0o644))

	allowed := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	}

	_, ok := remotesync.SelectAllowedFiles(allowed, []string{
		filepath.Join(root, "link", "victim.jsonl"),
	})
	assert.False(t, ok, "symlinked ancestor must not validate")

	// An in-root symlink pointing back inside the root is rejected
	// too: manifests never list paths behind symlinks, so delta
	// validation must not accept them either.
	require.NoError(t, os.Symlink(nested, filepath.Join(root, "alias")))
	_, ok = remotesync.SelectAllowedFiles(allowed, []string{
		filepath.Join(root, "alias", "s.jsonl"),
	})
	assert.False(t, ok, "in-root symlink component must not validate")

	// A symlinked component merely NAMED with a ".." prefix must not
	// be mistaken for a parent escape and skip the symlink walk.
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "..alias")))
	_, ok = remotesync.SelectAllowedFiles(allowed, []string{
		filepath.Join(root, "..alias", "victim.jsonl"),
	})
	assert.False(t, ok, "dot-dot-prefixed symlink component must not validate")

	// A root that is itself a symlink streams nothing in manifests or
	// full archives, so delta requests under it are rejected.
	rootLink := filepath.Join(t.TempDir(), "root-link")
	require.NoError(t, os.Symlink(root, rootLink))
	_, ok = remotesync.SelectAllowedFiles(remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentClaude: {rootLink}},
	}, []string{filepath.Join(rootLink, "project", "s.jsonl")})
	assert.False(t, ok, "symlinked root must not validate")

	selected, ok := remotesync.SelectAllowedFiles(allowed, []string{legit})
	require.True(t, ok)
	assert.Equal(t, []string{legit}, selected)
}

func TestSelectAllowedFilesRejectsFileScopedAgentDirs(t *testing.T) {
	allowed := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentClaude:   {"/home/u/.claude/projects"},
			parser.AgentWindsurf: {"/home/u/Windsurf/User"},
		},
		Files: map[parser.AgentType][]string{
			parser.AgentWindsurf: {
				"/home/u/Windsurf/User/workspaceStorage/a/state.vscdb",
			},
		},
	}

	// A raw file under the Windsurf root must not validate as a delta:
	// the full archive streams only a sanitized subset for Windsurf.
	_, ok := remotesync.SelectAllowedFiles(allowed, []string{
		"/home/u/Windsurf/User/workspaceStorage/a/state.vscdb",
	})
	assert.False(t, ok, "raw file under file-scoped agent dir must be rejected")
	_, ok = remotesync.SelectAllowedFiles(allowed, []string{
		"/home/u/Windsurf/User/workspaceStorage/a/extension-secret.json",
	})
	assert.False(t, ok, "secret under file-scoped agent dir must be rejected")

	// Non-file-scoped agents still accept files under their dirs.
	selected, ok := remotesync.SelectAllowedFiles(allowed, []string{
		"/home/u/.claude/projects/p/s.jsonl",
	})
	require.True(t, ok)
	assert.Equal(t, []string{"/home/u/.claude/projects/p/s.jsonl"}, selected)
}

func TestRooCodeRemoteSyncExportsOnlySessionFiles(t *testing.T) {
	root := t.TempDir()
	rooRoot := filepath.Join(root, "globalStorage", "rooveterinaryinc.roo-cline")
	task1 := filepath.Join(rooRoot, "tasks", "task-1")
	task2 := filepath.Join(rooRoot, "tasks", "task-2")
	settingsDir := filepath.Join(rooRoot, "settings")
	checkpoints := filepath.Join(task1, "checkpoints")
	cacheDir := filepath.Join(rooRoot, "cache")
	require.NoError(t, os.MkdirAll(task1, 0o755))
	require.NoError(t, os.MkdirAll(task2, 0o755))
	require.NoError(t, os.MkdirAll(settingsDir, 0o755))
	require.NoError(t, os.MkdirAll(checkpoints, 0o755))
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))

	task1History := filepath.Join(task1, "history_item.json")
	task1Messages := filepath.Join(task1, "ui_messages.json")
	task2History := filepath.Join(task2, "history_item.json")
	mcpSettings := filepath.Join(settingsDir, "mcp_settings.json")
	checkpointBlob := filepath.Join(checkpoints, "checkpoint.bin")
	cacheBlob := filepath.Join(cacheDir, "models.json")
	require.NoError(t, os.WriteFile(task1History,
		[]byte(`{"id":"task-1","ts":1,"task":"t"}`), 0o644))
	require.NoError(t, os.WriteFile(task1Messages, []byte(`[]`), 0o644))
	require.NoError(t, os.WriteFile(task2History,
		[]byte(`{"id":"task-2","ts":2,"task":"t"}`), 0o644))
	require.NoError(t, os.WriteFile(mcpSettings,
		[]byte(`{"mcpServers":{"s":{"env":{"API_KEY":"sk-secret"}}}}`), 0o644))
	require.NoError(t, os.WriteFile(checkpointBlob, []byte("checkpoint"), 0o644))
	require.NoError(t, os.WriteFile(cacheBlob, []byte("cache"), 0o644))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentRooCode: {rooRoot},
		},
	})

	// The root stays in Dirs for target bookkeeping, but the export
	// is file-scoped to the discovered session files only.
	assert.Equal(t, []string{rooRoot}, targets.Dirs[parser.AgentRooCode])
	assert.ElementsMatch(t, []string{
		task1History,
		task1Messages,
		task2History,
	}, targets.Files[parser.AgentRooCode])

	// Full transfer: the archive must contain the session files and
	// nothing else from the RooCode tree.
	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, targets))
	names := []string{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	joined := strings.Join(names, "\n")
	assert.Contains(t, joined, "task-1/history_item.json")
	assert.Contains(t, joined, "task-1/ui_messages.json")
	assert.Contains(t, joined, "task-2/history_item.json")
	assert.NotContains(t, joined, "mcp_settings.json")
	assert.NotContains(t, joined, "checkpoint")
	assert.NotContains(t, joined, "cache")

	// Delta transfer: raw files under the RooCode root must not
	// validate as delta requests, and the root is not a delta root.
	_, ok := remotesync.SelectAllowedFiles(targets, []string{mcpSettings})
	assert.False(t, ok, "settings under the RooCode root must be rejected")
	_, ok = remotesync.SelectAllowedFiles(targets, []string{checkpointBlob})
	assert.False(t, ok, "checkpoint data under the RooCode root must be rejected")
	assert.NotContains(t, targets.DeltaAllowedRoots(), rooRoot)

	// The export is verbatim, so the curated files ride the
	// manifest/delta path: the manifest lists exactly them, they are
	// valid delta requests and delta roots, and no separate per-sync
	// full archive remains (the file-scoped split is empty).
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	manifestPaths := make([]string, 0, len(manifest.Files))
	for _, entry := range manifest.Files {
		manifestPaths = append(manifestPaths, entry.Path)
	}
	assert.ElementsMatch(t, []string{
		task1History,
		task1Messages,
		task2History,
	}, manifestPaths)

	dirScoped, fileScoped := targets.SplitFileScoped()
	assert.True(t, fileScoped.IsEmpty(),
		"a verbatim agent must not fall back to per-sync full archives")
	assert.Equal(t, targets.Files, dirScoped.Files)

	files, ok := remotesync.SelectAllowedFiles(targets, []string{task1Messages})
	require.True(t, ok, "a curated transcript must validate as a delta request")
	var delta bytes.Buffer
	require.NoError(t, remotesync.WriteArchiveFiles(t.Context(),
		&delta, targets, files))
	deltaNames := []string{}
	dr := tar.NewReader(&delta)
	for {
		hdr, err := dr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		deltaNames = append(deltaNames, hdr.Name)
	}
	require.Len(t, deltaNames, 1,
		"one changed transcript must transfer alone")
	assert.Contains(t, deltaNames[0], "task-1/ui_messages.json")
}

// A transcript deleted between the client's target fetch and its next
// request must not fail validation: targets are re-resolved per
// request, so the stale client set names a file the fresh resolution
// no longer contains. Session-shaped paths under a still-allowed root
// are authorized (the writers tolerate the missing file); everything
// else under the root stays rejected.
func TestRooCodeRemoteSyncToleratesVanishedSessionFile(t *testing.T) {
	root := t.TempDir()
	rooRoot := filepath.Join(root, "globalStorage", "rooveterinaryinc.roo-cline")
	task1 := filepath.Join(rooRoot, "tasks", "task-1")
	task2 := filepath.Join(rooRoot, "tasks", "task-2")
	require.NoError(t, os.MkdirAll(task1, 0o755))
	require.NoError(t, os.MkdirAll(task2, 0o755))
	task1History := filepath.Join(task1, "history_item.json")
	task1Messages := filepath.Join(task1, "ui_messages.json")
	task2History := filepath.Join(task2, "history_item.json")
	require.NoError(t, os.WriteFile(task1History,
		[]byte(`{"id":"task-1","ts":1,"task":"t"}`), 0o644))
	require.NoError(t, os.WriteFile(task1Messages, []byte(`[]`), 0o644))
	require.NoError(t, os.WriteFile(task2History,
		[]byte(`{"id":"task-2","ts":2,"task":"t"}`), 0o644))

	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentRooCode: {rooRoot},
		},
	}
	staleClientTargets := resolveTargetsForTest(t, cfg)
	require.Contains(t, staleClientTargets.Files[parser.AgentRooCode],
		task1Messages)

	// The whole task vanishes on the remote before the next request.
	require.NoError(t, os.RemoveAll(task1))
	freshServerTargets := resolveTargetsForTest(t, cfg)
	assert.NotContains(t, freshServerTargets.Files[parser.AgentRooCode],
		task1Messages)

	// Target validation must still accept the stale set, and the full
	// archive must stream the surviving files while skipping the
	// vanished ones.
	selected, ok := remotesync.SelectAllowedTargets(
		freshServerTargets, staleClientTargets,
	)
	require.True(t, ok,
		"a vanished session file must not fail the whole request")
	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, selected))
	names := []string{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	joined := strings.Join(names, "\n")
	assert.Contains(t, joined, "task-2/history_item.json")
	assert.NotContains(t, joined, "task-1")

	// The manifest tolerates the vanished entries the same way.
	manifest, err := remotesync.BuildManifest(t.Context(), selected)
	require.NoError(t, err)
	require.Len(t, manifest.Files, 1)
	assert.Equal(t, task2History, manifest.Files[0].Path)

	// Delta requests for the vanished file validate and stream nothing.
	files, ok := remotesync.SelectAllowedFiles(
		freshServerTargets, []string{task1Messages},
	)
	require.True(t, ok,
		"a vanished session file must validate as a delta request")
	var delta bytes.Buffer
	require.NoError(t, remotesync.WriteArchiveFiles(t.Context(),
		&delta, freshServerTargets, files))
	dr := tar.NewReader(&delta)
	_, err = dr.Next()
	assert.Equal(t, io.EOF, err, "the vanished file streams nothing")

	// The shape authorization stays strict: nothing else under the
	// root validates, present or not.
	for _, path := range []string{
		filepath.Join(rooRoot, "settings", "mcp_settings.json"),
		filepath.Join(rooRoot, "tasks", "task-1", "checkpoint.bin"),
		filepath.Join(rooRoot, "tasks", "_marker", "history_item.json"),
		filepath.Join(rooRoot, "history_item.json"),
	} {
		_, ok := remotesync.SelectAllowedFiles(freshServerTargets, []string{path})
		assert.False(t, ok, "non-session path must stay rejected: %s", path)
		stale := staleClientTargets
		stale.Files = map[parser.AgentType][]string{
			parser.AgentRooCode: {path},
		}
		_, ok = remotesync.SelectAllowedTargets(freshServerTargets, stale)
		assert.False(t, ok,
			"non-session target must stay rejected: %s", path)
	}
}

func TestRooCodeRemoteSyncSkipsRootWithoutSessions(t *testing.T) {
	root := t.TempDir()
	rooRoot := filepath.Join(root, "globalStorage", "rooveterinaryinc.roo-cline")
	settingsDir := filepath.Join(rooRoot, "settings")
	require.NoError(t, os.MkdirAll(settingsDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(settingsDir, "mcp_settings.json"),
		[]byte(`{"mcpServers":{}}`), 0o644))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentRooCode: {rooRoot},
		},
	})

	// With no discovered sessions there is nothing to export — the
	// root must not fall back to a recursive directory target.
	assert.NotContains(t, targets.Dirs, parser.AgentRooCode)
	assert.NotContains(t, targets.Files, parser.AgentRooCode)
}

func TestClineRemoteSyncExportsOnlySessionFiles(t *testing.T) {
	root := t.TempDir()
	clineRoot := filepath.Join(root, ".cline")
	sess1 := filepath.Join(clineRoot, "data", "sessions", "sess-1")
	sess2 := filepath.Join(clineRoot, "data", "sessions", "sess-2")
	settingsDir := filepath.Join(clineRoot, "settings")
	checkpoints := filepath.Join(clineRoot, "data", "checkpoints")
	require.NoError(t, os.MkdirAll(sess1, 0o755))
	require.NoError(t, os.MkdirAll(sess2, 0o755))
	require.NoError(t, os.MkdirAll(settingsDir, 0o755))
	require.NoError(t, os.MkdirAll(checkpoints, 0o755))

	sess1Meta := filepath.Join(sess1, "sess-1.json")
	sess1Messages := filepath.Join(sess1, "sess-1.messages.json")
	sess2Meta := filepath.Join(sess2, "sess-2.json")
	mcpSettings := filepath.Join(settingsDir, "mcp_settings.json")
	checkpointBlob := filepath.Join(checkpoints, "checkpoint.bin")
	require.NoError(t, os.WriteFile(sess1Meta,
		[]byte(`{"session_id":"sess-1","started_at":"2026-09-10T10:00:00Z"}`), 0o644))
	require.NoError(t, os.WriteFile(sess1Messages, []byte(`{"messages":[]}`), 0o644))
	require.NoError(t, os.WriteFile(sess2Meta,
		[]byte(`{"session_id":"sess-2","started_at":"2026-09-10T11:00:00Z"}`), 0o644))
	require.NoError(t, os.WriteFile(mcpSettings,
		[]byte(`{"mcpServers":{"s":{"env":{"API_KEY":"sk-secret"}}}}`), 0o644))
	require.NoError(t, os.WriteFile(checkpointBlob, []byte("checkpoint"), 0o644))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot},
		},
	})

	assert.Equal(t, []string{clineRoot}, targets.Dirs[parser.AgentCline])
	assert.ElementsMatch(t, []string{
		sess1Meta,
		sess1Messages,
		sess2Meta,
	}, targets.Files[parser.AgentCline])

	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, targets))
	names := []string{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	joined := strings.Join(names, "\n")
	assert.Contains(t, joined, "data/sessions/sess-1/sess-1.json")
	assert.Contains(t, joined, "data/sessions/sess-1/sess-1.messages.json")
	assert.Contains(t, joined, "data/sessions/sess-2/sess-2.json")
	assert.NotContains(t, joined, "mcp_settings.json")
	assert.NotContains(t, joined, "checkpoint")

	_, ok := remotesync.SelectAllowedFiles(targets, []string{mcpSettings})
	assert.False(t, ok, "settings under the Cline root must be rejected")
	_, ok = remotesync.SelectAllowedFiles(targets, []string{checkpointBlob})
	assert.False(t, ok, "checkpoint data under the Cline root must be rejected")
	assert.NotContains(t, targets.DeltaAllowedRoots(), clineRoot)
}

func TestClineRemoteSyncArchiveRejectsBackslashSessionIDs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("backslashes in directory names are not supported on Windows")
	}
	root := t.TempDir()
	clineRoot := filepath.Join(root, ".cline")
	validSess := filepath.Join(clineRoot, "data", "sessions", "sess-valid")
	require.NoError(t, os.MkdirAll(validSess, 0o755))
	validMeta := filepath.Join(validSess, "sess-valid.json")
	validMsgs := filepath.Join(validSess, "sess-valid.messages.json")
	require.NoError(t, os.WriteFile(validMeta,
		[]byte(`{"session_id":"sess-valid","started_at":"2026-09-10T10:00:00Z"}`), 0o644))
	require.NoError(t, os.WriteFile(validMsgs, []byte(`{"messages":[]}`), 0o644))

	// Hostile session with a backslash in the session directory name
	hostileSess := filepath.Join(clineRoot, "data", "sessions", `sess\escape`)
	require.NoError(t, os.MkdirAll(hostileSess, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(hostileSess, `sess\escape.json`),
		[]byte(`{"session_id":"sess\\escape","started_at":"2026-09-10T10:00:00Z"}`), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(hostileSess, `sess\escape.messages.json`),
		[]byte(`{"messages":[]}`), 0o644))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot},
		},
	})

	assert.Contains(t, targets.Files[parser.AgentCline], validMeta)
	assert.Contains(t, targets.Files[parser.AgentCline], validMsgs)
	for _, file := range targets.Files[parser.AgentCline] {
		assert.NotContains(t, file, "escape",
			"session with backslash in ID must not be resolved as fresh target")
	}

	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, targets))
	tr := tar.NewReader(&buf)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	joined := strings.Join(names, "\n")
	assert.Contains(t, joined, "data/sessions/sess-valid/sess-valid.json")
	assert.Contains(t, joined, "data/sessions/sess-valid/sess-valid.messages.json")
	assert.NotContains(t, joined, "escape",
		"session with backslash in ID must not be archived")
}

func TestClineRemoteSyncToleratesVanishedSessionFile(t *testing.T) {
	// 1. Configured-root layout (e.g. ~/.cline)
	root := t.TempDir()
	clineRoot := filepath.Join(root, ".cline")
	sess1 := filepath.Join(clineRoot, "data", "sessions", "sess-1")
	sess2 := filepath.Join(clineRoot, "data", "sessions", "sess-2")
	require.NoError(t, os.MkdirAll(sess1, 0o755))
	require.NoError(t, os.MkdirAll(sess2, 0o755))
	sess1Meta := filepath.Join(sess1, "sess-1.json")
	sess1Messages := filepath.Join(sess1, "sess-1.messages.json")
	sess1Teammate := filepath.Join(sess1, "scout__t1.messages.json")
	sess2Meta := filepath.Join(sess2, "sess-2.json")
	require.NoError(t, os.WriteFile(sess1Meta,
		[]byte(`{"session_id":"sess-1","started_at":"2026-09-10T10:00:00Z"}`), 0o644))
	require.NoError(t, os.WriteFile(sess1Messages, []byte(`{"messages":[]}`), 0o644))
	require.NoError(t, os.WriteFile(sess1Teammate, []byte(`{"messages":[]}`), 0o644))
	require.NoError(t, os.WriteFile(sess2Meta,
		[]byte(`{"session_id":"sess-2","started_at":"2026-09-10T11:00:00Z"}`), 0o644))

	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot},
		},
	}
	staleClientTargets := resolveTargetsForTest(t, cfg)
	require.Contains(t, staleClientTargets.Files[parser.AgentCline], sess1Messages)
	require.Contains(t, staleClientTargets.Files[parser.AgentCline], sess1Teammate)

	require.NoError(t, os.RemoveAll(sess1))
	freshServerTargets := resolveTargetsForTest(t, cfg)
	assert.NotContains(t, freshServerTargets.Files[parser.AgentCline], sess1Messages)

	selected, ok := remotesync.SelectAllowedTargets(
		freshServerTargets, staleClientTargets,
	)
	require.True(t, ok, "a vanished session file under configured root must not fail request")
	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, selected))
	names := []string{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	joined := strings.Join(names, "\n")
	assert.Contains(t, joined, "sess-2/sess-2.json")
	assert.NotContains(t, joined, "sess-1")

	files, ok := remotesync.SelectAllowedFiles(
		freshServerTargets, []string{sess1Messages, sess1Teammate},
	)
	require.True(t, ok, "vanished session and teammate files must validate as delta request")
	var delta bytes.Buffer
	require.NoError(t, remotesync.WriteArchiveFiles(t.Context(), &delta, freshServerTargets, files))
	dr := tar.NewReader(&delta)
	_, err := dr.Next()
	assert.Equal(t, io.EOF, err, "vanished file streams nothing")

	// Non-session paths must stay rejected
	for _, path := range []string{
		filepath.Join(clineRoot, "settings", "mcp_settings.json"),
		filepath.Join(clineRoot, "data", "checkpoints", "checkpoint.bin"),
		filepath.Join(clineRoot, "data", "sessions", "_meta", "sess-1.json"),
		filepath.Join(clineRoot, "sessions", "sess-1", "sess-1.json"),
		filepath.Join(clineRoot, "sess-1.json"),
	} {
		_, ok := remotesync.SelectAllowedFiles(freshServerTargets, []string{path})
		assert.False(t, ok, "non-session path must stay rejected: %s", path)
	}

	// 2. Direct-sessions-root layout (e.g. ~/.cline/data/sessions)
	directRoot := filepath.Join(root, "direct", "sessions")
	directSess1 := filepath.Join(directRoot, "dsess-1")
	directSess2 := filepath.Join(directRoot, "dsess-2")
	require.NoError(t, os.MkdirAll(directSess1, 0o755))
	require.NoError(t, os.MkdirAll(directSess2, 0o755))
	dsess1Meta := filepath.Join(directSess1, "dsess-1.json")
	dsess1Teammate := filepath.Join(directSess1, "scout__t1.messages.json")
	dsess2Meta := filepath.Join(directSess2, "dsess-2.json")
	require.NoError(t, os.WriteFile(dsess1Meta,
		[]byte(`{"session_id":"dsess-1","started_at":"2026-09-10T10:00:00Z"}`), 0o644))
	require.NoError(t, os.WriteFile(dsess1Teammate, []byte(`{"messages":[]}`), 0o644))
	require.NoError(t, os.WriteFile(dsess2Meta,
		[]byte(`{"session_id":"dsess-2","started_at":"2026-09-10T11:00:00Z"}`), 0o644))

	directCfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {directRoot},
		},
	}
	staleDirectTargets := resolveTargetsForTest(t, directCfg)
	require.Contains(t, staleDirectTargets.Files[parser.AgentCline], dsess1Meta)
	require.Contains(t, staleDirectTargets.Files[parser.AgentCline], dsess1Teammate)

	require.NoError(t, os.RemoveAll(directSess1))
	freshDirectTargets := resolveTargetsForTest(t, directCfg)
	assert.NotContains(t, freshDirectTargets.Files[parser.AgentCline], dsess1Meta)
	assert.NotContains(t, freshDirectTargets.Files[parser.AgentCline], dsess1Teammate)

	_, ok = remotesync.SelectAllowedTargets(freshDirectTargets, staleDirectTargets)
	require.True(t, ok, "a vanished session file under direct sessions root must not fail request")

	_, ok = remotesync.SelectAllowedFiles(freshDirectTargets, []string{dsess1Teammate})
	require.True(t, ok, "vanished teammate under direct sessions root must validate")

	// Non-session paths under direct sessions root must stay rejected
	for _, path := range []string{
		filepath.Join(directRoot, "sessions", "dsess-1", "dsess-1.json"),
		filepath.Join(directRoot, "data", "sessions", "dsess-1", "dsess-1.json"),
		filepath.Join(directRoot, "dsess-1.json"),
	} {
		_, ok := remotesync.SelectAllowedFiles(freshDirectTargets, []string{path})
		assert.False(t, ok, "non-session path under direct root must stay rejected: %s", path)
	}
}

func TestClineRemoteSyncPreservesRootWhenEmpty(t *testing.T) {
	root := t.TempDir()
	clineRoot := filepath.Join(root, ".cline")
	sessionsDir := filepath.Join(clineRoot, "data", "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot},
		},
	}
	targets := resolveTargetsForTest(t, cfg)
	assert.Contains(t, targets.Dirs[parser.AgentCline], clineRoot)
	require.Contains(t, targets.Files, parser.AgentCline, "must retain files entry for Cline")
	assert.Empty(t, targets.Files[parser.AgentCline], "file slice must be empty when no sessions exist")

	// Verify a stale client request for a deleted session can still be authorized for eviction
	staleTargets := remotesync.TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot},
		},
		Files: map[parser.AgentType][]string{
			parser.AgentCline: {filepath.Join(sessionsDir, "old-sess", "old-sess.json")},
		},
	}
	selected, ok := remotesync.SelectAllowedTargets(targets, staleTargets)
	require.True(t, ok, "stale session file under empty Cline root must remain authorized for eviction")
	assert.Empty(t, selected.Files[parser.AgentCline])
}

func TestCursorRemoteTargetsExcludeChatsRoot(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	projects := filepath.Join(home, ".cursor", "projects")
	chats := filepath.Join(home, ".cursor", "chats")
	require.NoError(t, os.MkdirAll(projects, 0o755))
	require.NoError(t, os.MkdirAll(chats, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(chats, "workspace", "session"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(chats, "workspace", "session", "store.db"),
		[]byte("store"),
		0o644,
	))

	root, meta, err := parser.ResolveProviderRoot(parser.AgentCursor, projects)
	require.NoError(t, err)
	require.NotEmpty(t, meta)
	assert.True(t, samePathForTest(t, meta, chats))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {root},
		},
		ProviderMetadata: map[parser.AgentType]map[string][]string{
			parser.AgentCursor: {root: {meta}},
		},
	})
	require.Contains(t, targets.Dirs, parser.AgentCursor)
	assert.Contains(t, targets.Dirs[parser.AgentCursor], root)
	for _, dir := range targets.Dirs[parser.AgentCursor] {
		assert.False(t, samePathForTest(t, dir, meta), "chats metadata must not be a transfer dir: %s", dir)
		assert.NotEqual(t, "chats", filepath.Base(dir))
	}
	for _, files := range targets.Files {
		for _, file := range files {
			assert.NotContains(t, file, string(filepath.Separator)+"chats"+string(filepath.Separator))
			assert.NotContains(t, filepath.Base(file), "store.db")
		}
	}
}

func samePathForTest(t *testing.T, a, b string) bool {
	t.Helper()
	aAbs, err := filepath.Abs(a)
	require.NoError(t, err)
	bAbs, err := filepath.Abs(b)
	require.NoError(t, err)
	return filepath.Clean(aAbs) == filepath.Clean(bAbs) ||
		strings.EqualFold(filepath.Clean(aAbs), filepath.Clean(bAbs))
}

func TestClineRemoteSyncRejectsSymlinkedAncestorsAndSessions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on Windows")
	}
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	outsideSessions := filepath.Join(outsideDir, "outside_sessions", "sess-outside")
	require.NoError(t, os.MkdirAll(outsideSessions, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(outsideSessions, "sess-outside.json"),
		[]byte(`{"session_id":"sess-outside"}`),
		0o644,
	))

	// Case 1: data is a symlink pointing outside targetRoot.
	root1, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	clineRoot1 := filepath.Join(root1, ".cline")
	require.NoError(t, os.MkdirAll(clineRoot1, 0o755))
	outsideData := filepath.Join(outsideDir, "data")
	require.NoError(t, os.MkdirAll(filepath.Join(outsideData, "sessions", "sess-outside"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(outsideData, "sessions", "sess-outside", "sess-outside.json"),
		[]byte(`{"session_id":"sess-outside"}`),
		0o644,
	))
	require.NoError(t, os.Symlink(outsideData, filepath.Join(clineRoot1, "data")))

	targets1 := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot1},
		},
	})
	assert.Empty(t, targets1.Dirs[parser.AgentCline])
	assert.Empty(t, targets1.Files[parser.AgentCline])

	// Case 2: data/sessions is a symlink pointing outside targetRoot.
	root2, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	clineRoot2 := filepath.Join(root2, ".cline")
	require.NoError(t, os.MkdirAll(filepath.Join(clineRoot2, "data"), 0o755))
	require.NoError(t, os.Symlink(filepath.Dir(outsideSessions), filepath.Join(clineRoot2, "data", "sessions")))

	targets2 := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot2},
		},
	})
	assert.Empty(t, targets2.Dirs[parser.AgentCline])
	assert.Empty(t, targets2.Files[parser.AgentCline])

	// Case 3: session dir within data/sessions is a symlink pointing outside targetRoot.
	root3, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	clineRoot3 := filepath.Join(root3, ".cline")
	sessionsDir3 := filepath.Join(clineRoot3, "data", "sessions")
	validSessionDir := filepath.Join(sessionsDir3, "sess-valid")
	require.NoError(t, os.MkdirAll(validSessionDir, 0o755))
	validMeta := filepath.Join(validSessionDir, "sess-valid.json")
	require.NoError(t, os.WriteFile(validMeta, []byte(`{"session_id":"sess-valid"}`), 0o644))
	require.NoError(t, os.Symlink(outsideSessions, filepath.Join(sessionsDir3, "sess-outside")))

	targets3 := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot3},
		},
	})
	assert.Contains(t, targets3.Dirs[parser.AgentCline], clineRoot3)
	assert.Contains(t, targets3.Files[parser.AgentCline], validMeta)
	for _, file := range targets3.Files[parser.AgentCline] {
		assert.NotContains(t, file, "sess-outside", "symlinked session escaping root must be rejected")
	}
}

func TestClineRemoteSyncRejectsSymlinkedRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on Windows")
	}
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	realCline := filepath.Join(outsideDir, "real-cline")
	realSessions := filepath.Join(realCline, "data", "sessions", "sess-outside")
	require.NoError(t, os.MkdirAll(realSessions, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(realSessions, "sess-outside.json"),
		[]byte(`{"session_id":"sess-outside"}`),
		0o644,
	))

	// Case 1: The configured Cline root itself is a symlink.
	home1, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	symlinkedRoot := filepath.Join(home1, ".cline")
	require.NoError(t, os.Symlink(realCline, symlinkedRoot))

	goTargets1 := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {symlinkedRoot},
		},
	})
	assert.Empty(t, goTargets1.Dirs[parser.AgentCline])
	assert.Empty(t, goTargets1.Files[parser.AgentCline])

	// Case 2: The direct sessions root is a symlink.
	home2, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	symlinkedDirect := filepath.Join(home2, "direct-sessions")
	require.NoError(t, os.Symlink(filepath.Join(realCline, "data", "sessions"), symlinkedDirect))

	goTargets2 := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {symlinkedDirect},
		},
	})
	assert.Empty(t, goTargets2.Dirs[parser.AgentCline])
	assert.Empty(t, goTargets2.Files[parser.AgentCline])
}

func TestClineRemoteSyncRejectsSymlinkedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on Windows")
	}
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	secretFile := filepath.Join(outsideDir, "secret.json")
	require.NoError(t, os.WriteFile(secretFile, []byte(`{"secret":true}`), 0o644))

	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	clineRoot := filepath.Join(home, ".cline")
	sessionsDir := filepath.Join(clineRoot, "data", "sessions")

	// sess-valid: normal regular metadata and messages, plus teammate messages and symlink.
	sessValid := filepath.Join(sessionsDir, "sess-valid")
	require.NoError(t, os.MkdirAll(sessValid, 0o755))
	validMeta := filepath.Join(sessValid, "sess-valid.json")
	require.NoError(t, os.WriteFile(validMeta, []byte(`{"session_id":"sess-valid"}`), 0o644))
	validMsgs := filepath.Join(sessValid, "sess-valid.messages.json")
	require.NoError(t, os.WriteFile(validMsgs, []byte(`{"messages":[]}`), 0o644))
	validTm := filepath.Join(sessValid, "sess-valid__team__agent.messages.json")
	require.NoError(t, os.WriteFile(validTm, []byte(`{"messages":[]}`), 0o644))
	require.NoError(t, os.Symlink(secretFile, filepath.Join(sessValid, "sess-valid__symlink.messages.json")))
	require.NoError(t, os.WriteFile(filepath.Join(sessValid, "sess-valid__bad__.messages.json"), []byte(`{"messages":[]}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sessValid, "_sess-valid__skip.messages.json"), []byte(`{"messages":[]}`), 0o644))

	// sess-symlink-meta: metadata file is a symlink pointing outside root.
	sessMetaLink := filepath.Join(sessionsDir, "sess-symlink-meta")
	require.NoError(t, os.MkdirAll(sessMetaLink, 0o755))
	require.NoError(t, os.Symlink(secretFile, filepath.Join(sessMetaLink, "sess-symlink-meta.json")))
	require.NoError(t, os.WriteFile(filepath.Join(sessMetaLink, "sess-symlink-meta.messages.json"), []byte(`{"messages":[]}`), 0o644))

	// sess-symlink-msgs: the primary messages file is a symlink, so the whole
	// session must be rejected rather than emitting its metadata alone.
	sessMsgsLink := filepath.Join(sessionsDir, "sess-symlink-msgs")
	require.NoError(t, os.MkdirAll(sessMsgsLink, 0o755))
	validMeta2 := filepath.Join(sessMsgsLink, "sess-symlink-msgs.json")
	require.NoError(t, os.WriteFile(validMeta2, []byte(`{"session_id":"sess-symlink-msgs"}`), 0o644))
	require.NoError(t, os.Symlink(secretFile, filepath.Join(sessMsgsLink, "sess-symlink-msgs.messages.json")))

	goTargets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCline: {clineRoot},
		},
	})
	expectedFiles := []string{validMeta, validMsgs, validTm}
	assert.ElementsMatch(t, expectedFiles, goTargets.Files[parser.AgentCline])
}

// TestResolveTargetsForbidsCodexCloudMirror keeps the Codex cloud mirror,
// with its fetcher state files, out of remote host sync.
func TestResolveTargetsForbidsCodexCloudMirror(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "account"), 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "account", "thread.state.json"), []byte("{}"), 0o600,
	))

	targets := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodexCloud: {root},
		},
	})

	assert.True(t, parser.RemoteSyncExcludedAgent(parser.AgentCodexCloud))
	assert.NotContains(t, targets.Dirs, parser.AgentCodexCloud)
	assert.NotContains(t, targets.Files, parser.AgentCodexCloud)
	assert.Equal(t, []string{filepath.Clean(root)}, targets.ForbiddenRoots)
}

func TestResolveTargetsSessionInputsOnly(t *testing.T) {
	for _, tc := range []struct {
		agent  parser.AgentType
		login  string
		inputs []string
	}{
		{parser.AgentClaude, "project/credentials.jsonl", []string{"project/session.jsonl", "project/session/tool-results/result.txt"}},
		{parser.AgentCodex, "auth.json", []string{"2026/04/01/rollout-session.jsonl"}},
		{parser.AgentAmp, "access-token.json", []string{"T-example.json"}},
		{parser.AgentPi, "project/unrelated.jsonl", []string{"project/session.jsonl"}},
		{parser.AgentKiro, "cli/config.json", []string{"cli/a.jsonl", "cli/a.json", "workspace/sess_a/messages.jsonl", "workspace/sess_a/session.json"}},
		{parser.AgentKiroIDE, "workspace-sessions/ws/auth.json", []string{"workspace-sessions/ws/sessions.json", "workspace-sessions/ws/a.json", "ws/a.chat"}},
		{parser.AgentDeepSeekTUI, "unrelated.json", []string{"session_123.json"}},
		{parser.AgentCortex, "unrelated.json", []string{"example.json", "example.history.jsonl"}},
		{parser.AgentQwenPaw, "project/sessions/auth.json", []string{"project/sessions/example.json"}},
		{parser.AgentOpenHands, "task/events/token.json", []string{"task/base_state.json", "task/events/1.json"}},
		{parser.AgentCopilot, "session-state/task/settings.json", []string{"session-state/task/workspace.yaml"}},
		{parser.AgentOpenCode, "storage/session/project/config.json", []string{"storage/project/id.json", "storage/message/ses_a/msg_b.json", "storage/part/msg_b/prt_c.json"}},
		{parser.AgentAntigravity, "mcp_oauth_tokens.json", []string{"conversations/a.pb", "brain/a/task.md", "annotations/a.pbtxt"}},
		{parser.AgentAntigravityCLI, "antigravity-oauth-token", []string{"conversations/a.pb", "implicit/b.pb", "history.jsonl", "cache/last_conversations.json"}},
		{parser.AgentOpenCode, "auth.json", []string{"storage/session/project/a.json"}},
		{parser.AgentKilo, "auth.json", []string{"storage/session/project/a.json"}},
		{parser.AgentMiMoCode, "auth.json", []string{"storage/session_diff/project/a.json"}},
		{parser.AgentIcodemate, "auth.json", []string{"storage/session_diff/project/a.json"}},
		{parser.AgentIcodemate, "log/app.log", []string{"project/a.jsonl", "project/a/subagents/w/agent-b.jsonl", "project/a/tool-results/c.txt"}},
		{parser.AgentIcodemate, "log/history/debug.jsonl", []string{"project/a.jsonl"}},
		{parser.AgentIcodemate, "log/tool-results/notes.txt", []string{"project/a.jsonl", "project/a/subagents/agent-b/tool-results/c.txt"}},
		{parser.AgentIcodemate, "log/debug.jsonl", []string{"storage/session_diff/project/a.json"}},
		{parser.AgentIcodemate, "storage/cache/state.json", []string{"project/a.jsonl"}},
		{parser.AgentIcodemate, "config.json", nil},
		{parser.AgentOpenClaw, "main/agent/auth-profiles.json", []string{"main/sessions/a.jsonl"}},
		{parser.AgentQClaw, "main/agent/openclaw-agent.sqlite", []string{"main/sessions/a.jsonl", "main/sessions/b.jsonl.deleted.2026-02-19T08-59-24.951Z"}},
		{parser.AgentQClaw, "main/sessions/usage.2026.jsonl", []string{"main/sessions/a.jsonl"}},
		{parser.AgentOpenClaw, "main/sessions/cache/debug.jsonl", []string{"main/sessions/a.jsonl.full.bak"}},
		{parser.AgentShelley, "shelley.json", nil},
		{parser.AgentCopilot, "config.json", []string{"session-state/a/events.jsonl", "session-state/b.jsonl"}},
		{parser.AgentReasonix, "config.toml", []string{"sessions/a.jsonl", "archive/b.jsonl", "projects/p/sessions/c.jsonl"}},
		{parser.AgentPositron, "globalStorage/state.vscdb", []string{"workspaceStorage/h/workspace.json", "workspaceStorage/h/chatSessions/a.jsonl"}},
	} {
		t.Run(string(tc.agent)+"/"+tc.login, func(t *testing.T) {
			root := t.TempDir()
			var want []string
			for _, name := range tc.inputs {
				path := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				body := `{"type":"session","session_id":"example","messages":[]}`
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
				want = append(want, path)
			}
			login := filepath.Join(root, tc.login)
			require.NoError(t, os.MkdirAll(filepath.Dir(login), 0o700))
			require.NoError(t, os.WriteFile(login, []byte("private login"), 0o600))
			targets := resolveTargetsForTest(t, config.Config{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}})
			manifest, err := remotesync.BuildManifest(t.Context(), targets)
			require.NoError(t, err)
			var got []string
			for _, f := range manifest.Files {
				got = append(got, f.Path)
			}
			assert.ElementsMatch(t, want, got)
			_, ok := remotesync.SelectAllowedFiles(targets, []string{login})
			assert.False(t, ok)
			selected, ok := remotesync.SelectAllowedFiles(targets, want)
			assert.True(t, ok)
			assert.ElementsMatch(t, want, selected)
			var buf bytes.Buffer
			require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, targets))
			var archived []string
			for tr := tar.NewReader(&buf); ; {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				require.NoError(t, err)
				if hdr.Typeflag == tar.TypeReg {
					archived = append(archived, filepath.FromSlash(remotesync.RemapToRemotePath(".", root, filepath.FromSlash(hdr.Name))))
				}
			}
			assert.ElementsMatch(t, want, archived)
		})
	}
}

func TestRemoteSyncOverlappingHomes(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".gemini")
	ide := filepath.Join(root, "antigravity")
	cli := filepath.Join(root, "antigravity-cli")
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}, parser.AgentAntigravity: {ide}, parser.AgentAntigravityCLI: {cli}}}
	inputs := []string{"projects.json", "trustedFolders.json", "tmp/project/chats/session-a.jsonl", "tmp/project/chats/parent/worker.jsonl", "antigravity/conversations/a.pb", "antigravity-cli/history.jsonl"}
	excluded := []string{"tmp/project/chats/parent/notes.json", "oauth_creds.json", "antigravity/mcp_oauth_tokens.json", "antigravity-cli/antigravity-oauth-token", "antigravity/old/brain/unrelated.txt"}
	for _, names := range [][]string{inputs, excluded} {
		for i, name := range names {
			path := filepath.Join(root, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(name), 0o600))
			names[i] = path
		}
	}
	targets := resolveTargetsForTest(t, cfg)
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	var got []string
	for _, f := range manifest.Files {
		got = append(got, f.Path)
	}
	assert.ElementsMatch(t, inputs, got)
	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, targets))
	for _, path := range excluded {
		assert.NotContains(t, buf.String(), filepath.Base(path))
		_, ok := remotesync.SelectAllowedFiles(targets, []string{path})
		assert.False(t, ok)
	}
}

func TestRemoteSyncOrphanWAL(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	wal := filepath.Join(root, "opencode.db-wal")
	require.NoError(t, os.WriteFile(wal, []byte("private login"), 0o600))
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}}
	targets := resolveTargetsForTest(t, cfg)
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	assert.Empty(t, manifest.Files)
	_, err = remotesync.PlanArchive(t.Context(), cfg, remotesync.ArchiveRequest{TargetSet: targets, DeltaFiles: []string{wal}})
	require.ErrorIs(t, err, remotesync.ErrFileNotAllowed)
	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, targets))
	assert.NotContains(t, buf.String(), "private login")
}

func TestRemoteSyncUnreadableAntigravityContainer(t *testing.T) {
	root := filepath.Join(t.TempDir(), "agy-sessions")
	require.NoError(t, os.Mkdir(root, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(root, 0o700)) })
	if _, err := os.ReadDir(root); err == nil {
		t.Skip("can read mode 000")
	}
	_, err := remotesync.ResolveTargets(t.Context(), config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravity: {root}}})
	require.ErrorIs(t, err, os.ErrPermission)
}

func TestRemoteSyncUnreadableSiblingHome(t *testing.T) {
	root := t.TempDir()
	for _, home := range []string{"good", "bad"} {
		dir := filepath.Join(root, home, "conversations")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.pb"), []byte(home), 0o600))
	}
	bad := filepath.Join(root, "bad")
	require.NoError(t, os.Chmod(bad, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(bad, 0o700)) })
	if _, err := os.ReadDir(bad); err == nil {
		t.Skip("can read mode 000")
	}
	targets := resolveTargetsForTest(t, config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravity: {root}}})
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	require.Len(t, manifest.Files, 1)
	assert.Equal(t, filepath.Join(root, "good", "conversations", "a.pb"), manifest.Files[0].Path)
	require.NoError(t, remotesync.WriteArchive(t.Context(), io.Discard, targets))
}

func TestRemoteSyncIncludesCopilotRotatedJournals(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessDir := filepath.Join(root, "session-state", "rot-remote-1")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))

	head := filepath.Join(sessDir, "events.jsonl")
	seg1 := filepath.Join(sessDir, "events.1.jsonl")
	seg2 := filepath.Join(sessDir, "events.2.jsonl")
	secret := filepath.Join(sessDir, "events.token.jsonl")
	unrelated := filepath.Join(sessDir, "events.debug.jsonl")
	for _, p := range []string{head, seg1, seg2, secret, unrelated} {
		require.NoError(t, os.WriteFile(p, []byte("{}\n"), 0o600))
	}

	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}}
	targets := resolveTargetsForTest(t, cfg)
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)

	var paths []string
	for _, f := range manifest.Files {
		paths = append(paths, f.Path)
	}
	assert.ElementsMatch(t, []string{head, seg1, seg2}, paths)
	assert.NotContains(t, paths, secret)
	assert.NotContains(t, paths, unrelated)

	_, err = remotesync.PlanArchive(t.Context(), cfg, remotesync.ArchiveRequest{
		TargetSet:  targets,
		DeltaFiles: []string{seg1, seg2, head},
	})
	require.NoError(t, err)
	for _, disallowed := range []string{secret, unrelated} {
		_, err = remotesync.PlanArchive(t.Context(), cfg, remotesync.ArchiveRequest{
			TargetSet:  targets,
			DeltaFiles: []string{disallowed},
		})
		require.ErrorIs(t, err, remotesync.ErrFileNotAllowed)
	}

	var buf bytes.Buffer
	require.NoError(t, remotesync.WriteArchive(t.Context(), &buf, targets))
	tr := tar.NewReader(&buf)
	var archived []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		archived = append(archived, filepath.Base(hdr.Name))
	}
	assert.ElementsMatch(t, []string{"events.jsonl", "events.1.jsonl", "events.2.jsonl"}, archived)
}

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
)

func TestDefault_OrcaAntigravityHomes(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	t.Setenv("ORCA_USER_DATA_PATH", "")
	t.Setenv("ORCA_USER_DATA", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("APPDATA", filepath.Join(home, "Roaming"))
	desktop := filepath.Join(home, ".config", "orca")
	switch runtime.GOOS {
	case "darwin":
		desktop = filepath.Join(home, "Library", "Application Support", "orca")
	case "windows":
		desktop = filepath.Join(home, "Roaming", "orca")
	}
	cfg, err := Default()
	require.NoError(t, err)
	dirs := cfg.ResolveDirs(parser.AgentAntigravity)
	assert.Contains(t, dirs, filepath.Join(home, ".gemini", "antigravity"))
	assert.Contains(t, dirs, filepath.Join(home, ".gemini", "antigravity-ide"))
	assert.False(t, cfg.IsUserConfigured(parser.AgentAntigravity))

	provider, ok := providers.New(parser.AgentAntigravity, parser.ProviderConfig{Roots: dirs})
	require.True(t, ok)
	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	container := filepath.Join(desktop, "agy-sessions")
	var watched []string
	for _, root := range plan.Roots {
		if root.Recursive {
			watched = append(watched, root.Path)
		}
	}
	assert.Contains(t, watched, container, "watch for the first chat before Orca creates its folder")

	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	chat := filepath.Join(container, "0123456789abcdef0123456789abcdef", "conversations", id+".db")
	shared := filepath.Join(home, ".orca", "antigravity-chat", "antigravity-acp", "brain",
		"bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee", ".system_generated", "logs", "transcript.jsonl")
	for _, path := range []string{chat, shared} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	assert.ElementsMatch(t, []string{chat, shared}, []string{sources[0].DisplayPath, sources[1].DisplayPath})
}

func TestOrcaAntigravityOverrides(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	t.Setenv("ANTIGRAVITY_DIR", "")
	t.Setenv("ORCA_USER_DATA_PATH", filepath.Join(home, "custom"))
	t.Setenv("ORCA_USER_DATA", filepath.Join(home, "custom"))
	cfg, err := Default()
	require.NoError(t, err)
	assert.Equal(t, []string{
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-ide"),
		filepath.Join(home, "custom", "agy-sessions"),
		filepath.Join(home, "custom", "antigravity-chat", "antigravity-acp"),
	}, cfg.ResolveDirs(parser.AgentAntigravity))

	custom := filepath.Join(home, "other")
	cfg = loadMinimalWithConfig(t, map[string]any{"antigravity_dirs": []string{custom}})
	assert.Equal(t, []string{custom}, cfg.ResolveDirs(parser.AgentAntigravity))
	t.Setenv("ANTIGRAVITY_DIR", filepath.Join(home, "env"))
	cfg.loadEnv()
	assert.Equal(t, []string{filepath.Join(home, "env")}, cfg.ResolveDirs(parser.AgentAntigravity))
}

func TestDefault_IncludesAntigravityCLIMetaHarnessContainer(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	t.Setenv("T3CODE_HOME", "")

	cfg, err := Default()
	require.NoError(t, err)
	dirs := cfg.ResolveDirs(parser.AgentAntigravityCLI)

	assert.Equal(t, []string{
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".t3", "userdata", "providers", "antigravity"),
	}, dirs)
}

func TestDefault_T3CodeHomeRedirectsAntigravityCLIContainer(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	customT3 := filepath.Join(canonicalTempDir(t), "custom-t3")
	t.Setenv("T3CODE_HOME", customT3)

	cfg, err := Default()
	require.NoError(t, err)
	dirs := cfg.ResolveDirs(parser.AgentAntigravityCLI)

	assert.Equal(t, []string{
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(customT3, "userdata", "providers", "antigravity"),
	}, dirs)
}

func TestDefault_RelativeT3CodeHomeFallsBackToHome(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	t.Setenv("T3CODE_HOME", "relative/t3")

	cfg, err := Default()
	require.NoError(t, err)
	dirs := cfg.ResolveDirs(parser.AgentAntigravityCLI)

	assert.Contains(t, dirs, filepath.Join(home, ".t3", "userdata", "providers", "antigravity"))
}

func TestDefault_AntigravityCLIEnvReplacesMetaHarnessRoots(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	t.Setenv("T3CODE_HOME", "")
	custom := filepath.Join(canonicalTempDir(t), "custom-antigravity-cli")
	t.Setenv("ANTIGRAVITY_CLI_DIR", custom)

	cfg, err := Default()
	require.NoError(t, err)
	cfg.loadEnv()

	assert.Equal(t, []string{custom}, cfg.ResolveDirs(parser.AgentAntigravityCLI))
}

func TestLoad_AntigravityCLIConfigDirsReplaceMetaHarnessRoots(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CLI_DIR", "")
	t.Setenv("T3CODE_HOME", "")
	custom := filepath.Join(canonicalTempDir(t), "custom-harness-antigravity")
	require.NoError(t, os.MkdirAll(custom, 0o755))

	cfg := loadMinimalWithConfig(t, map[string]any{
		"agents": map[string]any{
			"antigravity-cli": map[string]any{
				"dirs": []string{custom},
			},
		},
	})

	assert.Equal(t, []string{custom}, cfg.ResolveDirs(parser.AgentAntigravityCLI))
	assert.True(t, cfg.IsUserConfigured(parser.AgentAntigravityCLI))
}

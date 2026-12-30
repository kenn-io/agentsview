package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func readConfigFile(t *testing.T, dir string) Config {
	t.Helper()
	var fileCfg Config
	_, err := toml.DecodeFile(
		filepath.Join(dir, configFileName), &fileCfg,
	)
	require.NoError(t, err, "parsing config file")
	return fileCfg
}

func TestSaveSettingsKeepsComments(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	const note = "# Keep this token here\ngithub_token  = 'keep'\n"
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(note+"claude_project_dirs = []\n"), 0o600))
	require.NoError(t, cfg.SaveSettings(map[string]any{"zoom_level": ZoomLevel120}))
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Contains(t, string(data), note)
}

func TestConfigWritersKeepComments(t *testing.T) {
	const note = "# Local port\nport  =  9191 # custom\n"
	for _, tt := range []struct {
		name, extra string
		save        func(*Config) error
	}{
		{"terminal", "", func(c *Config) error { return c.SaveTerminalConfig(TerminalConfig{Mode: "clipboard"}) }},
		{"github", "", func(c *Config) error { return c.SaveGithubToken("new") }},
		{"vector", "[vector]\nenabled = false\n", (*Config).SaveVectorSetup},
		{"embeddings", "[vector.embeddings]\nmodel = 'embeddinggemma'\nmax_input_chars = 1234 # keep\n", func(c *Config) error {
			return c.SaveVectorEmbeddingsServer("https://embed.example/v1", "embeddinggemma", 768, "", "", false)
		}},
		{"recall", "[recall.extract]\nenabled = true\n", func(c *Config) error { return c.SaveRecallExtract(RecallExtractSetup{}) }},
		{"cursor secret", "cursor_secret = ''\n", (*Config).ensureCursorSecret},
		{"auth token", "auth_token = ''\n", (*Config).EnsureAuthToken},
		{"migration", "claude_project_dirs = []\n", (*Config).migrateAgentTables},
		{"chatgpt", "", func(c *Config) error {
			return c.UpdateChatGPT(func(settings *ChatGPTConfig) error { settings.SkipRegular = true; return nil })
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			cfg, err := Default()
			require.NoError(t, err)
			cfg.DataDir = dir
			require.NoError(t, os.WriteFile(cfg.configPath(), []byte(note+tt.extra), 0o600))
			require.NoError(t, tt.save(&cfg))
			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			assert.Contains(t, string(data), note)
			assert.NotEqual(t, note+tt.extra, string(data))
			if tt.name == "embeddings" {
				assert.Contains(t, string(data), "max_input_chars = 1234 # keep")
			}
		})
	}
}

func TestSaveSettingsUnsafeEditLeavesFileAlone(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	const original = "# Local settings\nport = 9191\n"
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(original), 0o600))
	err := cfg.SaveGithubToken("invalid\xff")
	require.ErrorContains(t, err, "UTF-8")
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
	assert.Empty(t, cfg.GithubToken)
}

func TestSaveSettingsDisablesMixedCaseAuth(t *testing.T) {
	for _, key := range []string{"Remote_Access", "REQUIRE_AUTH"} {
		t.Run(key, func(t *testing.T) {
			dir := setupTestEnv(t)
			writeRawConfig(t, dir, key+" = true\n")
			cfg, err := LoadMinimal()
			require.NoError(t, err)
			require.True(t, cfg.RequireAuth)
			require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": false}))
			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			assert.NotContains(t, string(data), key)
			reloaded, err := LoadMinimal()
			require.NoError(t, err)
			assert.False(t, reloaded.RequireAuth)
		})
	}
}

func TestSaveSettingsDisablesLegacyRemoteAccess(t *testing.T) {
	dir := setupTestEnv(t)
	const note = "# Local port\nport  =  9191\n"
	writeRawConfig(t, dir, note+"remote_access = true\nrequire_auth = true\n")
	cfg, err := LoadMinimal()
	require.NoError(t, err)
	require.True(t, cfg.RequireAuth)
	require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": false}))
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Contains(t, string(data), note)
	assert.NotContains(t, string(data), "remote_access")
	assert.NotContains(t, string(data), "true")
	reloaded, err := LoadMinimal()
	require.NoError(t, err)
	assert.False(t, reloaded.RequireAuth)
}

func TestSaveSettingsPersistsChartPalette(t *testing.T) {
	dir := setupTestEnv(t)
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir
	require.NoError(t, cfg.SaveSettings(map[string]any{
		"chart_palette": ChartPaletteMatplotlib,
	}))
	assert.Equal(t, ChartPaletteMatplotlib, cfg.ChartPalette)
	fileCfg := readConfigFile(t, dir)
	assert.Equal(t, ChartPaletteMatplotlib, fileCfg.ChartPalette)
}

func TestSaveSettingsPersistsZoomLevelAndPreservesUnrelatedTables(t *testing.T) {
	dir := setupTestEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte(
		"github_token = \"keep\"\n[proxy]\nmode = \"caddy\"\n"), 0o600))
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir

	require.NoError(t, cfg.SaveSettings(map[string]any{
		"zoom_level": ZoomLevel120,
	}))
	require.NotNil(t, cfg.ZoomLevel)
	assert.Equal(t, ZoomLevel120, *cfg.ZoomLevel)

	fileCfg := readConfigFile(t, dir)
	require.NotNil(t, fileCfg.ZoomLevel)
	assert.Equal(t, ZoomLevel120, *fileCfg.ZoomLevel)
	assert.Equal(t, "keep", fileCfg.GithubToken)
	assert.Equal(t, "caddy", fileCfg.Proxy.Mode)
}

func TestSaveSettingsRejectsInvalidZoomWithoutChangingSelectionOrDisk(t *testing.T) {
	dir := setupTestEnv(t)
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir
	require.NoError(t, cfg.SaveSettings(map[string]any{
		"zoom_level": ZoomLevel120,
	}))
	before, err := os.ReadFile(filepath.Join(dir, configFileName))
	require.NoError(t, err)

	err = cfg.SaveSettings(map[string]any{
		"zoom_level": ZoomLevel(101),
	})
	require.EqualError(t, err,
		"zoom_level must be one of 67, 75, 80, 90, 100, 110, 120, 125, 130, 150, 175, 200 (got 101)")
	require.NotNil(t, cfg.ZoomLevel)
	assert.Equal(t, ZoomLevel120, *cfg.ZoomLevel)
	after, err := os.ReadFile(filepath.Join(dir, configFileName))
	require.NoError(t, err)
	assert.Equal(t, before, after)

	err = cfg.SaveSettings(map[string]any{"zoom_level": 120})
	assert.EqualError(t, err, "zoom_level must use the typed configuration value")
}

func TestSaveSettingsRejectsInvalidChartPaletteWithoutChangingSelection(t *testing.T) {
	dir := setupTestEnv(t)
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir
	require.NoError(t, cfg.SaveSettings(map[string]any{
		"chart_palette": ChartPaletteMatplotlib,
	}))

	err = cfg.SaveSettings(map[string]any{
		"chart_palette": ChartPalette("neon"),
	})
	require.EqualError(t, err,
		`chart_palette must be "agentsview", "matplotlib", or "colorblind" (got "neon")`)
	assert.Equal(t, ChartPaletteMatplotlib, cfg.ChartPalette)
	fileCfg := readConfigFile(t, dir)
	assert.Equal(t, ChartPaletteMatplotlib, fileCfg.ChartPalette)
}

func TestSaveSettingsPersistsDisabledAgents(t *testing.T) {
	dir := setupTestEnv(t)
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir

	require.NoError(t, cfg.SaveSettings(map[string]any{
		"disabled_agents": []parser.AgentType{
			parser.AgentGemini,
			parser.AgentClaude,
			parser.AgentGemini,
		},
	}))

	assert.Equal(t, []parser.AgentType{parser.AgentClaude, parser.AgentGemini},
		cfg.DisabledAgents,
	)
	fileCfg := readConfigFile(t, dir)
	assert.Equal(t, cfg.DisabledAgents, fileCfg.DisabledAgents)
}

func TestCursorSecret_GeneratedAndPersisted(t *testing.T) {
	dir := setupTestEnv(t)

	// First load: should generate a secret
	cfg1, err := LoadMinimal()
	require.NoError(t, err, "first load failed")
	require.NotEmpty(t, cfg1.CursorSecret, "cursor secret was not generated")
	require.Equal(t, dir, cfg1.DataDir)

	// Verify file existence and content
	fileCfg := readConfigFile(t, dir)

	assert.Equal(t, cfg1.CursorSecret, fileCfg.CursorSecret)

	// Second load: should read the same secret
	cfg2, err := LoadMinimal()
	require.NoError(t, err, "second load failed")
	assert.Equal(t, cfg1.CursorSecret, cfg2.CursorSecret)
}

func TestFirstStartPreservesConfigComments(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	const original = "# Local settings\nport  =  8080 # custom port\n\n[vector]\nenabled = false"
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(original), 0o600))

	require.NoError(t, cfg.ensureCursorSecret())
	require.NoError(t, cfg.EnsureAuthToken())

	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Contains(t, string(data), original)
	saved := readConfigFile(t, cfg.DataDir)
	assert.NotEmpty(t, saved.CursorSecret)
	assert.NotEmpty(t, saved.AuthToken)
}

func TestFirstStartFillsEmptySecretsAfterEscapes(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	const original = `name = "\e\x41"
cursor_secret = ''
auth_token = ""
`
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(original), 0o600))

	require.NoError(t, cfg.ensureCursorSecret())
	require.NoError(t, cfg.EnsureAuthToken())

	saved := readConfigFile(t, cfg.DataDir)
	assert.NotEmpty(t, saved.CursorSecret)
	assert.NotEmpty(t, saved.AuthToken)
}

func TestFirstStartPreservesByteOrderMark(t *testing.T) {
	t.Parallel()
	for name, mark := range map[string]string{"UTF-8": "\uFEFF", "UTF-16LE": "\xff\xfe", "UTF-16BE": "\xfe\xff"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{DataDir: t.TempDir()}
			const original = "# Local settings\n[vector]\nenabled = false"
			require.NoError(t, os.WriteFile(cfg.configPath(), []byte(mark+original), 0o600))
			require.NoError(t, cfg.ensureCursorSecret())

			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			assert.Equal(t, mark+"cursor_secret = \""+cfg.CursorSecret+"\"\n"+original, string(data))
			assert.Equal(t, cfg.CursorSecret, readConfigFile(t, cfg.DataDir).CursorSecret)
		})
	}
}

func TestCursorSecret_RegeneratedIfMissing(t *testing.T) {
	dir := setupTestEnv(t)

	initialContent := "cursor_secret = \"\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte(initialContent), 0o600))

	cfg, err := LoadMinimal()
	require.NoError(t, err)
	require.NotEmpty(t, cfg.CursorSecret, "cursor secret should have been regenerated")

	// Verify it was updated in the file
	fileCfg := readConfigFile(t, dir)
	assert.NotEmpty(t, fileCfg.CursorSecret, "cursor secret was not updated in the file")
}

func TestCursorSecret_LoadErrorOnInvalidConfig(t *testing.T) {
	dir := setupTestEnv(t)

	require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte("[invalid toml = ="), 0o600))

	_, err := LoadMinimal()
	require.Error(t, err, "expected error loading invalid config")
}

func TestCursorSecret_PreservesOtherFields(t *testing.T) {
	dir := setupTestEnv(t)

	require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte("github_token = \"my-token\"\n"), 0o600))

	cfg, err := LoadMinimal()
	require.NoError(t, err)

	assert.NotEmpty(t, cfg.CursorSecret, "cursor secret not generated")
	assert.Equal(t, "my-token", cfg.GithubToken)

	// Verify file content has both
	fileCfg := readConfigFile(t, dir)

	assert.NotEmpty(t, fileCfg.CursorSecret, "cursor_secret missing in file")
	assert.Equal(t, "my-token", fileCfg.GithubToken, "github_token lost/changed in file")
}

func TestSaveSettingsFrictionPreservesTable(t *testing.T) {
	dir := setupTestEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte("[friction]\nenabled = false\ntimezone = \"UTC\"\nseat_patterns = [\"sessions/{seat}/*\"]\n[friction.kata]\nauto_file = true\n"), 0o600))
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir
	require.NoError(t, cfg.SaveSettings(map[string]any{"friction_enabled": true}))
	assert.True(t, cfg.Friction.Enabled)
	fileCfg := readConfigFile(t, dir)
	assert.True(t, fileCfg.Friction.Enabled)
	assert.Equal(t, "UTC", fileCfg.Friction.Timezone)
	assert.Equal(t, []string{"sessions/{seat}/*"}, fileCfg.Friction.SeatPatterns)
	assert.True(t, fileCfg.Friction.Kata.AutoFile)
}

func TestLoadMinimalByteOrderMarks(t *testing.T) {
	dir := setupTestEnv(t)
	for _, mark := range []string{"\xff\xfe", "\xfe\xff"} {
		writeRawConfig(t, dir, mark+"port = 9191\n")
		cfg, err := LoadMinimal()
		if assert.NoError(t, err) {
			assert.Equal(t, 9191, cfg.Port)
		}
	}
}

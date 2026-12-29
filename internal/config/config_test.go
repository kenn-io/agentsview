package config

import (
	"bytes"
	"flag"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/parser/providers"
)

const configFileName = "config.toml"

func TestCodeBuddyDefaultAndOverride(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	for _, appData := range []string{"", "relative", canonicalTempDir(t)} {
		t.Run(appData, func(t *testing.T) {
			t.Setenv("LOCALAPPDATA", appData)
			t.Setenv("CODEBUDDY_DIR", "")
			t.Setenv("CODEBUDDY_CONFIG_DIR", "")
			cfg, err := Default()
			require.NoError(t, err)
			dirs := cfg.ResolveDirs(parser.AgentCodeBuddy)
			require.Len(t, dirs, 5)
			expected := filepath.Join(home, "AppData", "Local", "CodeBuddyExtension", "Data")
			if runtime.GOOS == "windows" && filepath.IsAbs(appData) {
				expected = filepath.Join(appData, "CodeBuddyExtension", "Data")
			}
			assert.Equal(t, expected, dirs[0])
			assert.Equal(t, filepath.Join(home, "Library", "Application Support", "CodeBuddyExtension", "Data"), dirs[1])
			assert.Equal(t, filepath.Join(home, ".local", "share", "CodeBuddyExtension", "Data"), dirs[2])
			assert.Equal(t, filepath.Join(home, ".config", "CodeBuddyExtension", "Data"), dirs[3])
			assert.Equal(t, filepath.Join(home, ".codebuddy", "projects"), dirs[4])

			customHome := canonicalTempDir(t)
			t.Setenv("CODEBUDDY_CONFIG_DIR", customHome)
			cfg, err = Default()
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(customHome, "projects"), cfg.ResolveDirs(parser.AgentCodeBuddy)[4])

			t.Setenv("CODEBUDDY_CONFIG_DIR", "relative-home")
			cfg, err = Default()
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(home, ".codebuddy", "projects"), cfg.ResolveDirs(parser.AgentCodeBuddy)[4])

			custom := canonicalTempDir(t)
			t.Setenv("CODEBUDDY_DIR", custom)
			cfg.loadEnv()
			assert.Equal(t, []string{custom}, cfg.ResolveDirs(parser.AgentCodeBuddy))
		})
	}
}

func skipIfNotUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(
			"skipping: Unix permissions not reliable on Windows",
		)
	}
	if os.Getuid() == 0 {
		t.Skip(
			"skipping: running as root bypasses permissions",
		)
	}
}

func writeConfig(t *testing.T, dir string, data any) {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, toml.NewEncoder(&buf).Encode(data), "marshal config")
	require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), buf.Bytes(), 0o600), "write config")
}

// Use physical fixture paths so expected roots do not depend on the host's
// temporary-directory symlinks. Tests create intentional aliases separately.
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func absoluteTestPath(t *testing.T, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	require.NoError(t, err)
	return absolute
}

func setupTestEnv(t *testing.T) string {
	t.Helper()
	dir := canonicalTempDir(t)

	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	return dir
}

func TestChartPaletteDefaultsAndLoads(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want ChartPalette
	}{
		{name: "omitted", want: ChartPaletteAgentsview},
		{name: "agentsview", toml: `chart_palette = "agentsview"`, want: ChartPaletteAgentsview},
		{name: "matplotlib", toml: `chart_palette = "matplotlib"`, want: ChartPaletteMatplotlib},
		{name: "colorblind", toml: `chart_palette = "colorblind"`, want: ChartPaletteColorblind},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Default()
			require.NoError(t, err)
			require.NoError(t, cfg.applyConfigTOML(tt.toml))
			assert.Equal(t, tt.want, cfg.ResolvedChartPalette())
		})
	}
}

func TestChartPaletteRejectsInvalidValue(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unknown",
			toml: `chart_palette = "neon"`,
			want: `chart_palette must be "agentsview", "matplotlib", or "colorblind" (got "neon")`,
		},
		{
			name: "explicit empty",
			toml: `chart_palette = ""`,
			want: `chart_palette must be "agentsview", "matplotlib", or "colorblind" (got "")`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Default()
			require.NoError(t, err)
			err = cfg.applyConfigTOML(tt.toml)
			require.EqualError(t, err, tt.want)
		})
	}
}

func TestZoomLevelConfig(t *testing.T) {
	for _, level := range []int{67, 75, 80, 90, 100, 110, 120, 125, 130, 150, 175, 200} {
		t.Run(strconv.Itoa(level), func(t *testing.T) {
			cfg, err := Default()
			require.NoError(t, err)
			require.NoError(t, cfg.applyConfigTOML("zoom_level = "+strconv.Itoa(level)))
			require.NotNil(t, cfg.ZoomLevel)
			assert.Equal(t, ZoomLevel(level), *cfg.ZoomLevel)
		})
	}

	cfg, err := Default()
	require.NoError(t, err)
	assert.Nil(t, cfg.ZoomLevel)
	require.NoError(t, cfg.applyConfigTOML("zoom_level = 100"))
	require.NotNil(t, cfg.ZoomLevel)
	assert.Equal(t, ZoomLevel100, *cfg.ZoomLevel)
}

func TestZoomLevelConfigRejectsInvalidValuesWithoutMutation(t *testing.T) {
	for _, toml := range []string{
		"zoom_level = 0",
		"zoom_level = 101",
		"zoom_level = -1",
		"zoom_level = 100.5",
		`zoom_level = "120"`,
		"zoom_level = true",
	} {
		t.Run(strings.ReplaceAll(toml, " ", "_"), func(t *testing.T) {
			cfg, err := Default()
			require.NoError(t, err)
			zoom := ZoomLevel120
			cfg.ZoomLevel = &zoom
			err = cfg.applyConfigTOML(toml)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "zoom_level")
			require.NotNil(t, cfg.ZoomLevel)
			assert.Equal(t, ZoomLevel120, *cfg.ZoomLevel)
		})
	}
}

func TestToolResultImagesConfig(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want ToolResultImages
	}{
		{name: "missing defaults to keep", want: ToolResultImagesKeep},
		{name: "keep trims and folds", toml: `tool_result_images = " KEEP "`, want: ToolResultImagesKeep},
		{name: "offload", toml: `tool_result_images = "offload"`, want: ToolResultImagesOffload},
		{name: "drop trims and folds", toml: `tool_result_images = " Drop "`, want: ToolResultImagesDrop},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Default()
			require.NoError(t, err)
			require.NoError(t, cfg.applyConfigTOML(tt.toml))
			assert.Equal(t, tt.want, cfg.ToolResultImages)
		})
	}

	cfg, err := Default()
	require.NoError(t, err)
	require.EqualError(t, cfg.applyConfigTOML(`tool_result_images = "discard"`),
		`tool_result_images must be "keep", "drop", or "offload" (got "discard")`)

	dir := setupTestEnv(t)
	cfg.DataDir = dir
	require.NoError(t, cfg.SaveSettings(map[string]any{
		"tool_result_images": ToolResultImagesOffload,
	}))
	assert.Equal(t, ToolResultImagesOffload, cfg.ToolResultImages)
	loaded, err := LoadMinimal()
	require.NoError(t, err)
	assert.Equal(t, ToolResultImagesOffload, loaded.ToolResultImages)
}

func setTestHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

type configFixture struct {
	Dir string
}

func newConfigFixture(t *testing.T) configFixture {
	t.Helper()
	return configFixture{Dir: setupTestEnv(t)}
}

func (f configFixture) Path(name string) string {
	return filepath.Join(f.Dir, name)
}

func (f configFixture) WriteTOML(t *testing.T, data any) {
	t.Helper()
	writeConfig(t, f.Dir, data)
}

func (f configFixture) WriteConfigText(t *testing.T, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(f.Path(configFileName), []byte(text), 0o600),
		"write config")
}

func (f configFixture) WriteLegacyJSON(t *testing.T, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(f.Path("config.json"), []byte(text), 0o600),
		"write legacy config")
}

func (f configFixture) LoadMinimal(t *testing.T) Config {
	t.Helper()
	cfg, err := LoadMinimal()
	require.NoError(t, err)
	return cfg
}

func (f configFixture) LoadMinimalErr(t *testing.T) error {
	t.Helper()
	_, err := LoadMinimal()
	return err
}

func (f configFixture) LoadFile(t *testing.T) Config {
	t.Helper()
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = f.Dir
	require.NoError(t, cfg.loadFile(), "loadFile")
	return cfg
}

func (f configFixture) ReadTOMLMap(t *testing.T) map[string]any {
	t.Helper()
	got, err := os.ReadFile(f.Path(configFileName))
	require.NoError(t, err)
	var result map[string]any
	_, err = toml.Decode(string(got), &result)
	require.NoError(t, err)
	return result
}

func loadMinimalWithConfig(t *testing.T, data any) Config {
	t.Helper()
	f := newConfigFixture(t)
	f.WriteTOML(t, data)
	return f.LoadMinimal(t)
}

func loadMinimalErrWithConfig(t *testing.T, data any) error {
	t.Helper()
	f := newConfigFixture(t)
	f.WriteTOML(t, data)
	return f.LoadMinimalErr(t)
}

func loadPFlagsWithConfig(
	t *testing.T,
	data any,
	args ...string,
) Config {
	t.Helper()
	f := newConfigFixture(t)
	f.WriteTOML(t, data)
	cfg, err := loadConfigFromPFlags(t, args...)
	require.NoError(t, err, "loading config")
	return cfg
}

func runConcurrent(t *testing.T, workers int, fn func(i int) error) {
	t.Helper()
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func() {
			defer wg.Done()
			<-start
			if err := fn(i); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func requireAllSameNonEmpty[T comparable](t *testing.T, values []T) {
	t.Helper()
	require.NotEmpty(t, values)
	for _, value := range values {
		require.NotZero(t, value)
		assert.Equal(t, values[0], value)
	}
}

func requireErrorContains(t *testing.T, err error, substrs ...string) {
	t.Helper()
	require.Error(t, err)
	for _, substr := range substrs {
		assert.Contains(t, err.Error(), substr)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func assertLogContains(t *testing.T, buf *bytes.Buffer, substrs ...string) {
	t.Helper()
	logged := buf.String()
	for _, substr := range substrs {
		assert.Contains(t, logged, substr)
	}
}

func loadConfigFromFlags(t *testing.T, args ...string) (Config, error) {
	t.Helper()
	if os.Getenv("AGENTSVIEW_DATA_DIR") == "" {
		t.Setenv("AGENTSVIEW_DATA_DIR", canonicalTempDir(t))
	}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	RegisterServeFlags(fs)
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	return Load(fs)
}

func loadConfigFromPFlags(t *testing.T, args ...string) (Config, error) {
	t.Helper()
	if os.Getenv("AGENTSVIEW_DATA_DIR") == "" {
		t.Setenv("AGENTSVIEW_DATA_DIR", canonicalTempDir(t))
	}
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	RegisterServePFlags(fs)
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	return LoadPFlags(fs)
}

func TestLoad_WriteTimeout(t *testing.T) {
	t.Run("defaults to 30s when unset", func(t *testing.T) {
		cfg, err := loadConfigFromFlags(t)
		require.NoError(t, err)
		assert.Equal(t, 30*time.Second, cfg.WriteTimeout)
	})

	cases := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"raised for slow aggregates", "120s", 120 * time.Second},
		{"zero disables the deadline", "0s", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name+" (flag)", func(t *testing.T) {
			cfg, err := loadConfigFromFlags(t, "-write-timeout", tc.value)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.WriteTimeout)
		})
		t.Run(tc.name+" (pflag)", func(t *testing.T) {
			cfg, err := loadConfigFromPFlags(t, "--write-timeout", tc.value)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.WriteTimeout)
		})
	}
}

func TestLoadMinimal_LoadsAgentBinaryConfig(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[agent.claude]
binary = "/opt/agents/claude"

[agent.gemini]
binary = "/usr/local/bin/gemini"
sandbox = "sandbox-exec"
allow_unsafe = true
`)

	cfg := f.LoadMinimal(t)

	assert.Equal(t, "/opt/agents/claude", cfg.Agent["claude"].Binary)
	assert.Equal(t, "/usr/local/bin/gemini", cfg.Agent["gemini"].Binary)
	assert.Equal(t, "sandbox-exec", cfg.Agent["gemini"].Sandbox)
	assert.True(t, cfg.Agent["gemini"].AllowUnsafe)
}

func TestLoadReadOnlyReadsLegacyJSONWithoutMigrating(t *testing.T) {
	f := newConfigFixture(t)
	jsonPath := f.Path("config.json")
	f.WriteLegacyJSON(t, `{
		"codex_sessions_dirs": ["/legacy/codex"],
		"result_content_blocked_categories": ["Read", "Search"]
	}`)

	cfg, err := LoadReadOnly()
	require.NoError(t, err)

	assert.Equal(t, []string{absoluteTestPath(t, "/legacy/codex")},
		cfg.ResolveDirs(parser.AgentCodex))
	assert.Equal(t, []string{"Read", "Search"},
		cfg.ResultContentBlockedCategories)
	assert.FileExists(t, jsonPath)
	assert.NoFileExists(t, f.Path(configFileName))
	assert.NoFileExists(t, jsonPath+".bak")
}

func TestDefault_IncludesCodexArchivedSessionsDir(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	cfg, err := Default()
	require.NoError(t, err)

	dirs := cfg.ResolveDirs(parser.AgentCodex)
	require.Len(t, dirs, 2)
	assert.True(t, strings.HasSuffix(dirs[0], filepath.Join(".codex", "sessions")), "dirs[0] = %q", dirs[0])
	assert.True(t, strings.HasSuffix(dirs[1], filepath.Join(".codex", "archived_sessions")), "dirs[1] = %q", dirs[1])
}

func TestDefault_SkipsAiderUntilConfigured(t *testing.T) {
	t.Setenv("AIDER_DIR", "")
	cfg, err := Default()
	require.NoError(t, err)

	// Aider has no safe default root: a passive viewer must not enumerate
	// $HOME (macOS privacy prompts), so it stays unresolved until the user
	// opts in via AIDER_DIR or aider_dirs.
	assert.Empty(t, cfg.ResolveDirs(parser.AgentAider))
	assert.False(t, cfg.IsUserConfigured(parser.AgentAider))
}

func TestDefault_IncludesDevinLocalShareRoots(t *testing.T) {
	cfg, err := Default()
	require.NoError(t, err)

	dirs := cfg.ResolveDirs(parser.AgentDevin)
	require.Len(t, dirs, 2)
	assert.True(t, strings.HasSuffix(dirs[0], filepath.Join("Library", "Application Support", "devin")), "dirs[0] = %q", dirs[0])
	assert.True(t, strings.HasSuffix(dirs[1], filepath.Join(".local", "share", "devin")), "dirs[1] = %q", dirs[1])
	assert.False(t, cfg.IsUserConfigured(parser.AgentDevin))
}

func TestDefault_IncludesHermesProfilesRoot(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".hermes", "sessions"), 0o755))

	cfg, err := Default()
	require.NoError(t, err)
	dirs := cfg.ResolveDirs(parser.AgentHermes)

	assert.Contains(t, dirs, filepath.Join(home, ".hermes", "sessions"))
	assert.Contains(t, dirs, filepath.Join(home, ".hermes", "profiles"))
	assert.Contains(t, dirs, filepath.Join(home, "AppData", "Local", "hermes", "sessions"))
}

func TestDefault_HermesEnvReplacesDefaultAndProfilesRoots(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	custom := filepath.Join(canonicalTempDir(t), "hermes-sessions")
	t.Setenv("HERMES_SESSIONS_DIR", custom)

	cfg, err := Default()
	require.NoError(t, err)
	cfg.loadEnv()

	assert.Equal(t, []string{custom}, cfg.ResolveDirs(parser.AgentHermes))
}

func TestLoad_HermesConfigDirsReplaceAllDefaultRoots(t *testing.T) {
	t.Setenv("HERMES_SESSIONS_DIR", "")
	custom := filepath.Join(canonicalTempDir(t), "hermes-sessions")

	cfg := loadMinimalWithConfig(t, map[string]any{
		"hermes_sessions_dirs": []string{custom},
	})

	assert.Equal(t, []string{custom}, cfg.ResolveDirs(parser.AgentHermes))
	assert.True(t, cfg.IsUserConfigured(parser.AgentHermes))
}

func TestLoadEnv_GoosePathRootUsesProducerLayout(t *testing.T) {
	for _, basename := range []string{"data", "sessions"} {
		t.Run(basename, func(t *testing.T) {
			setupTestEnv(t)
			pathRoot := filepath.Join(canonicalTempDir(t), basename)
			t.Setenv("GOOSE_PATH_ROOT", pathRoot)

			cfg, err := Default()
			require.NoError(t, err)
			cfg.loadEnv()
			provider, ok := providers.New(parser.AgentGoose, parser.ProviderConfig{
				Roots: cfg.ResolveDirs(parser.AgentGoose),
			})
			require.True(t, ok)

			plan, err := provider.WatchPlan(t.Context())
			require.NoError(t, err)
			require.Len(t, plan.Roots, 1)
			assert.Equal(t,
				filepath.Join(pathRoot, "data", "sessions"),
				plan.Roots[0].Path,
			)
		})
	}
}

func TestLoadEnv_WhitespaceGoosePathRootKeepsConfiguredDirs(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("GOOSE_PATH_ROOT", "   ")

	cfg, err := Default()
	require.NoError(t, err)
	defaults := cfg.ResolveDirs(parser.AgentGoose)
	require.NotEmpty(t, defaults)
	cfg.loadEnv()

	assert.Equal(t, defaults, cfg.ResolveDirs(parser.AgentGoose),
		"a blank GOOSE_PATH_ROOT must not replace the default Goose directories")
}

func TestLoadEnv_OverridesDataDir(t *testing.T) {
	custom := setupTestEnv(t)

	cfg, err := Default()
	require.NoError(t, err)
	cfg.loadEnv()

	assert.Equal(t, custom, cfg.DataDir)
}

func TestLoadEnv_UsesPrefixedCursorAdminVarsWithLegacyFallback(t *testing.T) {
	setupTestEnv(t)
	t.Setenv("AGENTSVIEW_CURSOR_ADMIN_API_KEY", "prefixed-key")
	t.Setenv("CURSOR_ADMIN_API_KEY", "legacy-key")
	t.Setenv("CURSOR_ADMIN_EMAIL", "legacy@example.com")
	t.Setenv("AGENTSVIEW_CURSOR_ADMIN_USER_ID", "prefixed-user")

	cfg, err := Default()
	require.NoError(t, err)
	cfg.loadEnv()

	assert.Equal(t, "prefixed-key", cfg.CursorAdminAPIKey)
	assert.Equal(t, "legacy@example.com", cfg.CursorAdminEmail)
	assert.Equal(t, "prefixed-user", cfg.CursorAdminUserID)
}

func TestLoadMinimal_PreservesCursorAdminEnvOverFile(t *testing.T) {
	dir := setupTestEnv(t)
	writeConfig(t, dir, map[string]any{
		"cursor_admin_api_key": "file-key",
		"cursor_admin_email":   "file@example.com",
		"cursor_admin_user_id": "file-user",
	})
	t.Setenv("AGENTSVIEW_CURSOR_ADMIN_API_KEY", "env-key")
	t.Setenv("AGENTSVIEW_CURSOR_ADMIN_EMAIL", "env@example.com")
	t.Setenv("AGENTSVIEW_CURSOR_ADMIN_USER_ID", "env-user")

	cfg, err := LoadMinimal()
	require.NoError(t, err)

	assert.Equal(t, "env-key", cfg.CursorAdminAPIKey)
	assert.Equal(t, "env@example.com", cfg.CursorAdminEmail)
	assert.Equal(t, "env-user", cfg.CursorAdminUserID)
}

func TestLoadMinimal_PreservesAuthTokenEnvOverFile(t *testing.T) {
	dir := setupTestEnv(t)
	writeConfig(t, dir, map[string]any{
		"auth_token": "file-token",
	})
	t.Setenv("AGENTSVIEW_AUTH_TOKEN", "env-token")

	cfg, err := LoadMinimal()
	require.NoError(t, err)

	assert.Equal(t, "env-token", cfg.AuthToken)
}

func TestLoad_AppliesExplicitFlags(t *testing.T) {
	cfg, err := loadConfigFromFlags(t, "-host", "0.0.0.0", "-port", "9090")
	require.NoError(t, err)

	assert.Equal(t, "0.0.0.0", cfg.Host)
	assert.Equal(t, 9090, cfg.Port)
}

func TestLoad_DefaultsWithoutFlags(t *testing.T) {
	cfg, err := loadConfigFromFlags(t)
	require.NoError(t, err)

	assert.Equal(t, "127.0.0.1", cfg.Host)
	assert.Equal(t, 8080, cfg.Port)
	assert.Empty(t, cfg.PublicOrigins)
}

func TestLoadPFlags_AppliesExplicitFlags(t *testing.T) {
	cfg, err := loadConfigFromPFlags(t, "--host", "0.0.0.0", "--port", "9090")
	require.NoError(t, err)

	assert.Equal(t, "0.0.0.0", cfg.Host)
	assert.Equal(t, 9090, cfg.Port)
}

func TestPortExplicitProvenance(t *testing.T) {
	t.Run("standard flag marks explicit default", func(t *testing.T) {
		cfg, err := loadConfigFromFlags(t, "-port", "8080")
		require.NoError(t, err)
		assert.Equal(t, 8080, cfg.Port)
		assert.True(t, cfg.PortExplicit)
	})

	t.Run("pflag marks explicit default", func(t *testing.T) {
		cfg, err := loadConfigFromPFlags(t, "--port", "8080")
		require.NoError(t, err)
		assert.Equal(t, 8080, cfg.Port)
		assert.True(t, cfg.PortExplicit)
	})

	t.Run("explicit zero remains explicit", func(t *testing.T) {
		cfg, err := loadConfigFromPFlags(t, "--port", "0")
		require.NoError(t, err)
		assert.Zero(t, cfg.Port)
		assert.True(t, cfg.PortExplicit)
	})

	t.Run("omitted port stays implicit", func(t *testing.T) {
		standard, err := loadConfigFromFlags(t)
		require.NoError(t, err)
		pflagConfig, err := loadConfigFromPFlags(t)
		require.NoError(t, err)
		assert.Equal(t, 8080, standard.Port)
		assert.False(t, standard.PortExplicit)
		assert.Equal(t, 8080, pflagConfig.Port)
		assert.False(t, pflagConfig.PortExplicit)
	})

	t.Run("persisted port stays implicit", func(t *testing.T) {
		dir := setupTestEnv(t)
		writeConfig(t, dir, map[string]any{"port": 7357})
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		RegisterServePFlags(fs)
		cfg, err := LoadPFlags(fs)
		require.NoError(t, err)
		assert.Equal(t, 7357, cfg.Port)
		assert.False(t, cfg.PortExplicit)
	})

	t.Run("remote serve loader marks explicit ports", func(t *testing.T) {
		setupTestEnv(t)
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		RegisterServePFlags(fs)
		require.NoError(t, fs.Parse([]string{"--port", "8080"}))
		cfg, err := LoadRemoteServePFlags(fs)
		require.NoError(t, err)
		assert.Equal(t, 8080, cfg.Port)
		assert.True(t, cfg.PortExplicit)
	})
}

func TestLoad_NilFlagSet(t *testing.T) {
	setupTestEnv(t)
	cfg, err := Load(nil)
	require.NoError(t, err)

	assert.Equal(t, "127.0.0.1", cfg.Host)
}

func TestLoad_PublicOriginFlagOverridesConfigFile(t *testing.T) {
	tmp := setupTestEnv(t)
	writeConfig(t, tmp, map[string]any{
		"public_origins": []string{"https://old.example.test"},
	})

	cfg, err := loadConfigFromFlags(
		t,
		"-public-origin", "https://viewer.example.test/",
		"-public-origin", "http://viewer.example.test:8004",
	)
	require.NoError(t, err)

	got := strings.Join(cfg.PublicOrigins, ",")
	assert.Equal(t, "https://viewer.example.test,http://viewer.example.test:8004", got)
}

func TestLoad_HostFromConfigFile(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"host": "0.0.0.0",
	})

	assert.Equal(t, "0.0.0.0", cfg.Host)
	assert.False(t, cfg.HostExplicit,
		"config-file host must not count as an explicit flag")
}

func TestLoad_HostFlagOverridesConfigFile(t *testing.T) {
	tmp := setupTestEnv(t)
	writeConfig(t, tmp, map[string]any{
		"host": "0.0.0.0",
	})

	cfg, err := loadConfigFromFlags(t, "-host", "192.168.1.5")
	require.NoError(t, err)

	assert.Equal(t, "192.168.1.5", cfg.Host)
	assert.True(t, cfg.HostExplicit)
}

func TestLoad_PortFromConfigFile(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"port": 7357,
	})

	assert.Equal(t, 7357, cfg.Port)
}

func TestLoad_PortFlagOverridesConfigFile(t *testing.T) {
	tmp := setupTestEnv(t)
	writeConfig(t, tmp, map[string]any{
		"port": 7357,
	})

	cfg, err := loadConfigFromFlags(t, "-port", "9090")
	require.NoError(t, err)

	assert.Equal(t, 9090, cfg.Port)
}

func TestLoad_PublicOriginsFromConfigFile(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"public_origins": []string{
			"https://Viewer.Example.Test:443/",
			"http://viewer.example.test:8004",
		},
	})

	got := strings.Join(cfg.PublicOrigins, ",")
	assert.Equal(t, "https://viewer.example.test,http://viewer.example.test:8004", got)
}

func TestLoad_PublicOriginsRejectInvalid(t *testing.T) {
	err := loadMinimalErrWithConfig(t, map[string]any{
		"public_origins": []string{"ftp://viewer.example.test"},
	})

	requireErrorContains(t, err, "invalid public origins")
}

func TestLoad_PublicURLMergedIntoOrigins(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"public_url": "https://viewer.example.test/",
	})

	assert.Equal(t, "https://viewer.example.test", cfg.PublicURL)
	assert.Equal(t, "https://viewer.example.test", strings.Join(cfg.PublicOrigins, ","))
}

func TestLoad_PublicURLRejectsWildcardBindAddress(t *testing.T) {
	for _, mode := range []string{"", "caddy"} {
		for _, publicURL := range []string{
			"https://0.0.0.0:9999", "http://[::]:9999",
		} {
			t.Run(mode+"/"+publicURL, func(t *testing.T) {
				setupTestEnv(t)
				_, err := loadConfigFromPFlags(t,
					"--public-url", publicURL, "--proxy", mode,
				)
				require.ErrorContains(t, err, "bind address")
				assert.ErrorContains(t, err, "browser")
			})
		}
	}
}

func TestLoad_ProxyConfigFromFile(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"public_url": "https://viewer.example.test",
		"proxy": map[string]any{
			"mode":            "caddy",
			"bind_host":       "10.0.60.2",
			"public_port":     9443,
			"tls_cert":        "/tmp/viewer.crt",
			"tls_key":         "/tmp/viewer.key",
			"allowed_subnets": []string{"10.1.2.3/16", "192.168.1.0/24"},
		},
	})

	assert.Equal(t, "caddy", cfg.Proxy.Mode)
	assert.Equal(t, "caddy", cfg.Proxy.Bin)
	assert.Equal(t, "10.0.60.2", cfg.Proxy.BindHost)
	assert.Equal(t, 9443, cfg.Proxy.PublicPort)
	assert.Equal(t, "https://viewer.example.test:9443", cfg.PublicURL)
	assert.Equal(t, "10.1.0.0/16,192.168.1.0/24", strings.Join(cfg.Proxy.AllowedSubnets, ","))
}

func TestLoad_ProxyFlags(t *testing.T) {
	cfg, err := loadConfigFromFlags(
		t,
		"-public-url", "https://viewer.example.test",
		"-proxy", "caddy",
		"-proxy-bind-host", "0.0.0.0",
		"-public-port", "9443",
		"-tls-cert", "/tmp/viewer.crt",
		"-tls-key", "/tmp/viewer.key",
		"-allowed-subnet", "10.0/16",
		"-allowed-subnet", "192.168.0.0/24",
	)
	require.NoError(t, err)

	assert.Equal(t, "https://viewer.example.test:9443", cfg.PublicURL)
	assert.Equal(t, "caddy", cfg.Proxy.Mode)
	assert.Equal(t, "0.0.0.0", cfg.Proxy.BindHost)
	assert.Equal(t, 9443, cfg.Proxy.PublicPort)
	assert.Equal(t, "10.0.0.0/16,192.168.0.0/24", strings.Join(cfg.Proxy.AllowedSubnets, ","))
}

func TestLoad_ManagedCaddyDefaultsPublicPortAndBindHost(t *testing.T) {
	cfg, err := loadConfigFromFlags(
		t,
		"-public-url", "https://viewer.example.test",
		"-proxy", "caddy",
	)
	require.NoError(t, err)

	assert.Equal(t, "https://viewer.example.test:8443", cfg.PublicURL)
	assert.Equal(t, "127.0.0.1", cfg.Proxy.BindHost)
	assert.Equal(t, 0, cfg.Proxy.PublicPort)
}

func TestLoad_ManagedCaddyRejectsConflictingPublicPort(t *testing.T) {
	_, err := loadConfigFromFlags(
		t,
		"-public-url", "https://viewer.example.test:9443",
		"-proxy", "caddy",
		"-public-port", "8443",
	)
	requireErrorContains(t, err, "conflicts with configured public port")
}

func TestLoad_ManagedCaddyRejectsPublicURLPath(t *testing.T) {
	_, err := loadConfigFromFlags(
		t,
		"-public-url", "https://viewer.example.test/path",
		"-proxy", "caddy",
	)
	requireErrorContains(t, err, "must not include a path")
}

func TestLoad_ManagedCaddyNormalizesExplicitDefaultPorts(t *testing.T) {
	cfg, err := loadConfigFromFlags(
		t,
		"-public-url", "https://viewer.example.test:443",
		"-proxy", "caddy",
	)
	require.NoError(t, err)
	assert.Equal(t, "https://viewer.example.test", cfg.PublicURL)

	cfg, err = loadConfigFromFlags(
		t,
		"-public-url", "http://viewer.example.test:80",
		"-proxy", "caddy",
	)
	require.NoError(t, err)
	assert.Equal(t, "http://viewer.example.test", cfg.PublicURL)
}

func TestLoad_AllowedSubnetsRejectInvalid(t *testing.T) {
	err := loadMinimalErrWithConfig(t, map[string]any{
		"proxy": map[string]any{
			"mode":            "caddy",
			"allowed_subnets": []string{"10.0.0.0/not-a-mask"},
		},
	})

	requireErrorContains(t, err, "invalid allowed subnets")
}

func TestSaveGithubToken_RejectsCorruptConfig(t *testing.T) {
	tmp := setupTestEnv(t)
	cfg := Config{DataDir: tmp}

	// Write invalid TOML to config file
	path := filepath.Join(tmp, configFileName)
	require.NoError(t, os.WriteFile(path, []byte("[invalid toml = ="), 0o600))

	err := cfg.SaveGithubToken("tok")
	require.Error(t, err, "expected error for corrupt config")
}

func TestSaveGithubToken_ReturnsErrorOnReadFailure(t *testing.T) {
	skipIfNotUnix(t)

	f := newConfigFixture(t)
	cfg := Config{DataDir: f.Dir}

	// Create a config file that is not readable
	path := f.Path(configFileName)
	require.NoError(t, os.WriteFile(path, []byte("k = \"v\"\n"), 0o000))

	err := cfg.SaveGithubToken("tok")
	requireErrorContains(t, err, "reading config file")
}

func TestSaveGithubToken_PreservesExistingKeys(t *testing.T) {
	f := newConfigFixture(t)
	cfg := Config{DataDir: f.Dir}

	existing := map[string]any{"custom_key": "value"}
	f.WriteTOML(t, existing)

	require.NoError(t, cfg.SaveGithubToken("new-token"))

	result := f.ReadTOMLMap(t)
	assert.Equal(t, "value", result["custom_key"])
	assert.Equal(t, "new-token", result["github_token"])
}

func TestEnsureAuthTokenConcurrentCallersSharePersistedToken(t *testing.T) {
	f := newConfigFixture(t)
	const workers = 8
	tokens := make([]string, workers)

	runConcurrent(t, workers, func(i int) error {
		cfg := Config{DataDir: f.Dir}
		if err := cfg.EnsureAuthToken(); err != nil {
			return err
		}
		tokens[i] = cfg.AuthToken
		return nil
	})

	requireAllSameNonEmpty(t, tokens)
	result := f.ReadTOMLMap(t)
	assert.Equal(t, tokens[0], result["auth_token"])
}

func TestEnsureCursorSecretConcurrentCallersSharePersistedSecret(t *testing.T) {
	f := newConfigFixture(t)
	const workers = 8
	secrets := make([]string, workers)

	runConcurrent(t, workers, func(i int) error {
		cfg := Config{DataDir: f.Dir}
		if err := cfg.ensureCursorSecret(); err != nil {
			return err
		}
		secrets[i] = cfg.CursorSecret
		return nil
	})

	requireAllSameNonEmpty(t, secrets)
	result := f.ReadTOMLMap(t)
	assert.Equal(t, secrets[0], result["cursor_secret"])
}

func TestMigrateJSONToTOMLConcurrentCallersMigrateOnce(t *testing.T) {
	f := newConfigFixture(t)
	jsonPath := f.Path("config.json")
	f.WriteLegacyJSON(t, `{
		"github_token": "legacy-token",
		"require_auth": true
	}`)

	const workers = 4
	runConcurrent(t, workers, func(int) error {
		cfg := Config{DataDir: f.Dir}
		return cfg.migrateJSONToTOML()
	})

	assert.NoFileExists(t, jsonPath)
	assert.FileExists(t, jsonPath+".bak")
	result := f.ReadTOMLMap(t)
	assert.Equal(t, "legacy-token", result["github_token"])
	assert.Equal(t, true, result["require_auth"])
}

func TestLoadFile_ReadsDirArrays(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"claude_project_dirs": []string{absoluteTestPath(t, "/path/one"), absoluteTestPath(t, "/path/two")},
		"codex_sessions_dirs": []string{absoluteTestPath(t, "/codex/a")},
		"aider_dirs":          []string{absoluteTestPath(t, "/code")},
	})

	claudeDirs := cfg.ResolveDirs(parser.AgentClaude)
	require.Len(t, claudeDirs, 2)
	assert.Equal(t, absoluteTestPath(t, "/path/one"), claudeDirs[0])
	assert.Equal(t, absoluteTestPath(t, "/path/two"), claudeDirs[1])
	codexDirs := cfg.ResolveDirs(parser.AgentCodex)
	require.Len(t, codexDirs, 1)
	assert.Equal(t, absoluteTestPath(t, "/codex/a"), codexDirs[0])
	assert.Equal(t, []string{absoluteTestPath(t, "/code")}, cfg.ResolveDirs(parser.AgentAider))
	assert.True(t, cfg.IsUserConfigured(parser.AgentAider))
}

func TestAgentDirsExplicitEmptyArrayOverridesDefaults(t *testing.T) {
	t.Setenv("GROK_DIR", "")
	t.Setenv("GROK_HOME", "")
	t.Setenv("COPILOT_DIR", "")
	defaults, err := Default()
	require.NoError(t, err)
	require.NotEmpty(t, defaults.ResolveDirs(parser.AgentGrok))
	require.NotEmpty(t, defaults.ResolveDirs(parser.AgentCopilot))

	cfg := loadMinimalWithConfig(t, map[string]any{
		"grok_dirs":    []string{},
		"copilot_dirs": []string{},
	})

	assert.Empty(t, cfg.ResolveDirs(parser.AgentGrok))
	assert.True(t, cfg.IsUserConfigured(parser.AgentGrok))
	assert.Empty(t, cfg.ResolveDirs(parser.AgentCopilot))
	assert.True(t, cfg.IsUserConfigured(parser.AgentCopilot))
}

func TestResolveDirs_GrokDefaultsAndHomeEnvVar(t *testing.T) {
	t.Setenv("GROK_DIR", "")
	t.Setenv("GROK_HOME", "")

	defaults, err := Default()
	require.NoError(t, err)
	defaultDirs := defaults.ResolveDirs(parser.AgentGrok)
	require.Len(t, defaultDirs, 2)
	assert.True(t, strings.HasSuffix(filepath.ToSlash(defaultDirs[0]), "/.grok/agent-host/sessions"))
	assert.True(t, strings.HasSuffix(filepath.ToSlash(defaultDirs[1]), "/.grok/sessions"))

	customHome := absoluteTestPath(t, "/custom/grok-home")
	t.Setenv("GROK_HOME", customHome)
	rerooted, err := Default()
	require.NoError(t, err)
	assert.Equal(t, []string{
		filepath.Join(customHome, "agent-host", "sessions"),
		filepath.Join(customHome, "sessions"),
	}, rerooted.ResolveDirs(parser.AgentGrok))
}

func TestDefaultWatchExcludesTransientLockFiles(t *testing.T) {
	cfg, err := Default()
	require.NoError(t, err)

	assert.Contains(t, cfg.WatchExcludePatterns, "*.lock*")
}

func TestAgentDirsEnvBeatsExplicitEmptyArray(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, "grok_dirs = []\n")
	t.Setenv("GROK_DIR", absoluteTestPath(t, "/from/env/grok"))

	cfg := f.LoadMinimal(t)

	assert.Equal(t, []string{absoluteTestPath(t, "/from/env/grok")}, cfg.ResolveDirs(parser.AgentGrok))
	assert.True(t, cfg.IsUserConfigured(parser.AgentGrok))
}

func TestAgentDirsArrayPresenceTable(t *testing.T) {
	t.Setenv("GROK_DIR", "")
	tests := []struct {
		name     string
		config   string
		wantUser bool
		want     []string
		empty    bool
	}{
		{name: "omitted retains defaults"},
		{name: "non-empty replaces defaults", config: `grok_dirs = ["/from/config"]`, wantUser: true, want: []string{absoluteTestPath(t, "/from/config")}},
		{name: "empty clears defaults", config: "grok_dirs = []", wantUser: true, empty: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, tt.config)
			cfg := f.LoadMinimal(t)

			dirs := cfg.ResolveDirs(parser.AgentGrok)
			assert.Equal(t, tt.wantUser, cfg.IsUserConfigured(parser.AgentGrok))
			switch {
			case tt.empty:
				assert.Empty(t, dirs)
			case tt.want != nil:
				assert.Equal(t, tt.want, dirs)
			default:
				assert.NotEmpty(t, dirs)
			}
		})
	}
}

func TestAgentDirsMalformedValuePreservesDefaults(t *testing.T) {
	t.Setenv("GROK_DIR", "")
	tests := []struct {
		name   string
		config string
	}{
		{name: "non-array", config: `grok_dirs = "not-an-array"`},
		{name: "non-string element", config: "grok_dirs = [\"/valid\", 7]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, tt.config)
			cfg := f.LoadMinimal(t)

			assert.NotEmpty(t, cfg.ResolveDirs(parser.AgentGrok))
			assert.False(t, cfg.IsUserConfigured(parser.AgentGrok))
		})
	}
}

func TestAgentDirsNonexistentOverrideAndBlankEntry(t *testing.T) {
	t.Setenv("GROK_DIR", "")
	f := newConfigFixture(t)
	f.WriteConfigText(t, "grok_dirs = [\"  \", \"C:/path/that/does/not/exist\"]\n")

	cfg := f.LoadMinimal(t)

	assert.Equal(t, []string{absoluteTestPath(t, "C:/path/that/does/not/exist")},
		cfg.ResolveDirs(parser.AgentGrok))
	assert.True(t, cfg.IsUserConfigured(parser.AgentGrok))
}

func TestAgentDirsEmptyArrayWithSessionSource(t *testing.T) {
	t.Setenv("GROK_DIR", "")
	f := newConfigFixture(t)
	f.WriteConfigText(t, `grok_dirs = []

[[session_sources]]
agent = "grok"
dir = "/sessions/archive"
machine = "archivebox"
`)

	cfg := f.LoadMinimal(t)

	assert.Equal(t, []string{absoluteTestPath(t, "/sessions/archive")}, cfg.ResolveDirs(parser.AgentGrok))
	assert.Equal(t, "archivebox",
		cfg.SourceMachines[parser.AgentGrok][absoluteTestPath(t, "/sessions/archive")])
	assert.True(t, cfg.IsUserConfigured(parser.AgentGrok))
}

func TestLoadFileSessionSourcesAreAdditiveAndOverrideDuplicateMachine(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `
copilot_dirs = ["/sessions/local", "/sessions/duplicate/."]

[[session_sources]]
agent = "copilot"
dir = "/sessions/archive"
machine = "buildbox"

[[session_sources]]
agent = "copilot"
dir = "/sessions/duplicate"
machine = "archivebox"
`)

	cfg := f.LoadMinimal(t)

	assert.Equal(t, []string{
		absoluteTestPath(t, "/sessions/local"),
		absoluteTestPath(t, "/sessions/duplicate"),
		absoluteTestPath(t, "/sessions/archive"),
	}, cfg.ResolveDirs(parser.AgentCopilot))
	assert.Equal(t, cfg.InstallationID,
		cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/local")])
	assert.Equal(t, "archivebox",
		cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/duplicate")])
	assert.Equal(t, "buildbox",
		cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/archive")])
	assert.True(t, cfg.IsUserConfigured(parser.AgentCopilot))
}

func TestLoadFileSessionSourceNormalizesConfiguredPathSpelling(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `
[[session_sources]]
agent = "copilot"
dir = "/sessions/archive/."
machine = "archivebox"
`)

	cfg := f.LoadMinimal(t)

	require.Len(t, cfg.SessionSources, 1)
	assert.Equal(t, absoluteTestPath(t, "/sessions/archive"), cfg.SessionSources[0].Dir)
	assert.Contains(t, cfg.ResolveDirs(parser.AgentCopilot), absoluteTestPath(t, "/sessions/archive"))
	assert.Equal(t, "archivebox",
		cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/archive")])
}

func TestLoadFileSessionSourcesRemainAdditiveToEnvDirs(t *testing.T) {
	f := newConfigFixture(t)
	t.Setenv("COPILOT_DIR", absoluteTestPath(t, "/sessions/from-env"))
	f.WriteConfigText(t, `
copilot_dirs = ["/sessions/from-config"]

[[session_sources]]
agent = "copilot"
dir = "/sessions/from-archive"
machine = "archivebox"
`)

	cfg := f.LoadMinimal(t)

	assert.Equal(t, []string{
		absoluteTestPath(t, "/sessions/from-env"),
		absoluteTestPath(t, "/sessions/from-archive"),
	}, cfg.ResolveDirs(parser.AgentCopilot))
	assert.Equal(t, cfg.InstallationID,
		cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/from-env")])
	assert.Equal(t, "archivebox",
		cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/from-archive")])
}

func TestLoadFileSessionSourcesPreserveLegacyS3Roots(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"claude_project_dirs": []string{"s3://session-archive/claude"},
	})

	assert.Equal(t, []string{"s3://session-archive/claude"},
		cfg.ResolveDirs(parser.AgentClaude))
	assert.NotContains(t, cfg.SourceMachines[parser.AgentClaude],
		"s3://session-archive/claude")
}

func TestLoadFileSessionSourceDefaultsMachineToInstallationID(t *testing.T) {
	cfg := loadMinimalWithConfig(t, map[string]any{
		"session_sources": []map[string]any{{
			"agent": "copilot",
			"dir":   "/sessions/archive",
		}},
	})

	require.NotEmpty(t, cfg.LocalMachineName)
	assert.Equal(t, cfg.InstallationID,
		cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/archive")])
	require.Len(t, cfg.SessionSources, 1)
	assert.Equal(t, cfg.InstallationID, cfg.SessionSources[0].Machine)
}

// An archive restored from another computer keeps that computer's
// installation ID. With reporting_machine_id set, this host's unlabeled roots,
// whether discovered or listed, store their sessions under that machine instead.
func TestLocalRootsUseReportingMachineID(t *testing.T) {
	const host = "00112233445566778899aabbccddeeff"
	const peer = "ffeeddccbbaa99887766554433221100"
	tests := []struct {
		name      string
		reporting string
		want      func(cfg Config) string
	}{
		{name: "reporting machine set", reporting: host, want: func(Config) string { return host }},
		{name: "reporting machine unset", want: func(cfg Config) string { return cfg.InstallationID }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discovered := absoluteTestPath(t, "/env/claude")
			t.Setenv("CLAUDE_PROJECTS_DIR", discovered)
			data := map[string]any{
				"session_sources": []map[string]any{
					{"agent": "copilot", "dir": "/sessions/local"},
					{"agent": "copilot", "dir": "/sessions/peer", "machine": peer},
				},
			}
			if tt.reporting != "" {
				data["reporting_machine_id"] = tt.reporting
			}
			cfg := loadMinimalWithConfig(t, data)

			want := tt.want(cfg)
			require.NotEmpty(t, want)
			assert.Equal(t, want, cfg.LocalSessionMachine())
			assert.Equal(t, want, cfg.SourceMachines[parser.AgentClaude][discovered])
			assert.Equal(t, want,
				cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/local")])
			assert.Equal(t, peer,
				cfg.SourceMachines[parser.AgentCopilot][absoluteTestPath(t, "/sessions/peer")])
		})
	}
}

func TestLoadFileSessionSourceValidation(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name: "unknown agent",
			config: `
[[session_sources]]
agent = "not-an-agent"
dir = "/sessions/archive"
`,
			wantErr: `session_sources: entry 1: unknown agent "not-an-agent"`,
		},
		{
			name: "empty dir",
			config: `
[[session_sources]]
agent = "copilot"
dir = " "
`,
			wantErr: "entry 1 (copilot): dir is required",
		},
		{
			name: "empty explicit machine",
			config: `
[[session_sources]]
agent = "copilot"
dir = "/sessions/archive"
machine = " "
`,
			wantErr: "entry 1 (copilot): machine must not be empty when set",
		},
		{
			name: "reserved local machine",
			config: `
[[session_sources]]
agent = "copilot"
dir = "/sessions/archive"
machine = "local"
`,
			wantErr: `entry 1 (copilot): machine "local" is reserved`,
		},
		{
			name: "chatgpt import-only provider",
			config: `
[[session_sources]]
agent = "chatgpt"
dir = "/sessions/archive"
`,
			wantErr: "entry 1 (chatgpt): session_sources requires a discoverable filesystem provider; chatgpt is import-only",
		},
		{
			name: "claude-ai import-only provider",
			config: `
[[session_sources]]
agent = "claude-ai"
dir = "/sessions/archive"
`,
			wantErr: "entry 1 (claude-ai): session_sources requires a discoverable filesystem provider; claude-ai is import-only",
		},
		{
			name: "s3 root",
			config: `
[[session_sources]]
agent = "copilot"
dir = "s3://session-archive/copilot"
machine = "buildbox"
`,
			wantErr: "session_sources supports filesystem roots only",
		},
		{
			name: "identities without machine",
			config: `
[[session_sources]]
agent = "claude"
dir = "/sessions/archive"
identities = "~/sessions/identities.json"
`,
			wantErr: "entry 1 (claude): identities requires machine",
		},
		{
			name: "relative identities",
			config: `
[[session_sources]]
agent = "claude"
dir = "/sessions/archive"
machine = "buildbox"
identities = "identities.json"
`,
			wantErr: `entry 1 (claude): identities "identities.json" must be an absolute path`,
		},
		{
			name: "two identities files for one machine",
			config: `
[[session_sources]]
agent = "claude"
dir = "/sessions/claude"
machine = "buildbox"
identities = "~/sessions/one.json"

[[session_sources]]
agent = "codex"
dir = "/sessions/codex"
machine = "buildbox"
identities = "~/sessions/two.json"
`,
			wantErr: `machine "buildbox" names two identities files`,
		},
		{
			name: "one identities file for two machines",
			config: `
[[session_sources]]
agent = "claude"
dir = "/sessions/build"
machine = "buildbox"
identities = "~/sessions/identities.json"

[[session_sources]]
agent = "claude"
dir = "/sessions/laptop"
machine = "laptop"
identities = "~/sessions/identities.json"
`,
			wantErr: "a file describes one machine",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, tt.config)

			err := f.LoadMinimalErr(t)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestResolveDirs(t *testing.T) {
	tests := []struct {
		name           string
		config         map[string]any
		envValue       string
		expectDefault  bool
		wantDirs       []string
		wantUserConfig bool
	}{
		{
			"DefaultOnly",
			map[string]any{},
			"",
			true,
			nil,
			false,
		},
		{
			"ConfigOverrides",
			map[string]any{
				"claude_project_dirs": []string{absoluteTestPath(t, "/a"), absoluteTestPath(t, "/b")},
			},
			"",
			false,
			[]string{absoluteTestPath(t, "/a"), absoluteTestPath(t, "/b")},
			true,
		},
		{
			"EnvOverrides",
			map[string]any{
				"claude_project_dirs": []string{absoluteTestPath(t, "/a")},
			},
			absoluteTestPath(t, "/env/override"),
			false,
			[]string{absoluteTestPath(t, "/env/override")},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			writeConfig(t, dir, tt.config)
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			if tt.envValue != "" {
				t.Setenv("CLAUDE_PROJECTS_DIR", tt.envValue)
			}

			cfg, err := LoadMinimal()
			require.NoError(t, err)

			dirs := cfg.ResolveDirs(parser.AgentClaude)

			want := tt.wantDirs
			if tt.expectDefault {
				// Default is the home-dir based path
				want = cfg.AgentDirs[parser.AgentClaude]
			}

			assert.Equal(t, want, dirs)
			assert.Equal(t, tt.wantUserConfig, cfg.IsUserConfigured(parser.AgentClaude))
		})
	}
}

func TestResolveDirs_ClaudeConfigDirRootEnvVar(t *testing.T) {
	t.Run("root env re-roots implicit default", func(t *testing.T) {
		dir := setupTestEnv(t)
		root := canonicalTempDir(t)
		t.Setenv("CLAUDE_CONFIG_DIR", root)
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{filepath.Join(root, "projects")},
			cfg.ResolveDirs(parser.AgentClaude))
		assert.False(t, cfg.IsUserConfigured(parser.AgentClaude))
	})

	t.Run("projects env beats root env", func(t *testing.T) {
		dir := setupTestEnv(t)
		root := canonicalTempDir(t)
		t.Setenv("CLAUDE_CONFIG_DIR", root)
		t.Setenv("CLAUDE_PROJECTS_DIR", absoluteTestPath(t, "/env/override"))
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{absoluteTestPath(t, "/env/override")},
			cfg.ResolveDirs(parser.AgentClaude))
		assert.True(t, cfg.IsUserConfigured(parser.AgentClaude))
	})

	t.Run("config file beats root env", func(t *testing.T) {
		dir := setupTestEnv(t)
		root := canonicalTempDir(t)
		t.Setenv("CLAUDE_CONFIG_DIR", root)
		writeConfig(t, dir, map[string]any{
			"claude_project_dirs": []string{absoluteTestPath(t, "/from/config")},
		})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{absoluteTestPath(t, "/from/config")},
			cfg.ResolveDirs(parser.AgentClaude))
		assert.True(t, cfg.IsUserConfigured(parser.AgentClaude))
	})
}

func TestResolveDirs_DeepSeekHarnessPrecedence(t *testing.T) {
	t.Run("config array overrides default", func(t *testing.T) {
		dir := setupTestEnv(t)
		writeConfig(t, dir, map[string]any{
			"deepseek_harness_sessions_dirs": []string{absoluteTestPath(t, "/one"), absoluteTestPath(t, "/two")},
		})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{absoluteTestPath(t, "/one"), absoluteTestPath(t, "/two")},
			cfg.ResolveDirs(parser.AgentDeepSeekHarness))
		assert.True(t, cfg.IsUserConfigured(parser.AgentDeepSeekHarness))
	})

	t.Run("DSH_HOME re-roots implicit default", func(t *testing.T) {
		dir := setupTestEnv(t)
		root := canonicalTempDir(t)
		t.Setenv("DSH_HOME", root)
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{filepath.Join(root, "sessions")},
			cfg.ResolveDirs(parser.AgentDeepSeekHarness))
		assert.False(t, cfg.IsUserConfigured(parser.AgentDeepSeekHarness))
	})

	t.Run("sessions env beats DSH_HOME", func(t *testing.T) {
		dir := setupTestEnv(t)
		t.Setenv("DSH_HOME", canonicalTempDir(t))
		t.Setenv("DEEPSEEK_HARNESS_SESSIONS_DIR", absoluteTestPath(t, "/from/env"))
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{absoluteTestPath(t, "/from/env")},
			cfg.ResolveDirs(parser.AgentDeepSeekHarness))
		assert.True(t, cfg.IsUserConfigured(parser.AgentDeepSeekHarness))
	})

	t.Run("environment beats config array", func(t *testing.T) {
		dir := setupTestEnv(t)
		t.Setenv("DEEPSEEK_HARNESS_SESSIONS_DIR", absoluteTestPath(t, "/from/env"))
		writeConfig(t, dir, map[string]any{
			"deepseek_harness_sessions_dirs": []string{absoluteTestPath(t, "/one"), absoluteTestPath(t, "/two")},
		})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{absoluteTestPath(t, "/from/env")},
			cfg.ResolveDirs(parser.AgentDeepSeekHarness))
		assert.True(t, cfg.IsUserConfigured(parser.AgentDeepSeekHarness))
	})
}

func TestResolveDirs_JunieHomeAndExplicitOverride(t *testing.T) {
	t.Run("JUNIE_HOME re-roots implicit sessions directory", func(t *testing.T) {
		dir := setupTestEnv(t)
		root := canonicalTempDir(t)
		t.Setenv("JUNIE_HOME", root)
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(root, "sessions")}, cfg.ResolveDirs(parser.AgentJunie))
		assert.False(t, cfg.IsUserConfigured(parser.AgentJunie))
	})

	t.Run("JUNIE_DIR beats JUNIE_HOME", func(t *testing.T) {
		dir := setupTestEnv(t)
		t.Setenv("JUNIE_HOME", canonicalTempDir(t))
		explicit := absoluteTestPath(t, "/from/env/junie-sessions")
		t.Setenv("JUNIE_DIR", explicit)
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)
		assert.Equal(t, []string{explicit}, cfg.ResolveDirs(parser.AgentJunie))
		assert.True(t, cfg.IsUserConfigured(parser.AgentJunie))
	})
}

func TestResolveDirs_DevinPrecedenceAndMergeRules(t *testing.T) {
	t.Run("config overrides defaults", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"devin_dirs": []string{absoluteTestPath(t, "/from/config/devin")},
		})

		assert.Equal(t, []string{absoluteTestPath(t, "/from/config/devin")},
			cfg.ResolveDirs(parser.AgentDevin))
		assert.True(t, cfg.IsUserConfigured(parser.AgentDevin))
	})

	t.Run("env overrides config", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteTOML(t, map[string]any{
			"devin_dirs": []string{absoluteTestPath(t, "/from/config/devin")},
		})
		t.Setenv("DEVIN_DIR", absoluteTestPath(t, "/from/env/devin"))

		cfg := f.LoadMinimal(t)

		assert.Equal(t, []string{absoluteTestPath(t, "/from/env/devin")},
			cfg.ResolveDirs(parser.AgentDevin))
		assert.True(t, cfg.IsUserConfigured(parser.AgentDevin))
	})

	t.Run("config file still applies when env unset", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteTOML(t, map[string]any{
			"devin_dirs": []string{absoluteTestPath(t, "/from/config/devin"), absoluteTestPath(t, "/second/config/devin")},
		})
		t.Setenv("DEVIN_DIR", "")

		cfg := f.LoadMinimal(t)

		assert.Equal(t, []string{absoluteTestPath(t, "/from/config/devin"), absoluteTestPath(t, "/second/config/devin")},
			cfg.ResolveDirs(parser.AgentDevin))
		assert.True(t, cfg.IsUserConfigured(parser.AgentDevin))
	})
}

func TestResolveDataDir_DefaultAndEnvOverride(t *testing.T) {
	// Without env override, should return default
	dir, err := ResolveDataDir()
	require.NoError(t, err)
	assert.NotEmpty(t, dir, "ResolveDataDir returned empty string")

	// With env override, should return the override
	custom := canonicalTempDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", custom)
	dir, err = ResolveDataDir()
	require.NoError(t, err)
	assert.Equal(t, custom, dir)
}

func TestArchiveContentDefaultsAndLoads(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want ArchiveContent
	}{
		{name: "omitted", want: ArchiveContentFull},
		{name: "full", toml: `archive_content = "full"`, want: ArchiveContentFull},
		{
			name: "transcripts",
			toml: `archive_content = "transcripts"`,
			want: ArchiveContentTranscripts,
		},
		{name: "usage", toml: `archive_content = "usage"`, want: ArchiveContentUsage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Default()
			require.NoError(t, err)
			require.NoError(t, cfg.applyConfigTOML(tt.toml))
			assert.Equal(t, tt.want, cfg.ArchiveContent)
		})
	}
}

func TestArchiveContentRejectsInvalidValue(t *testing.T) {
	cfg, err := Default()
	require.NoError(t, err)
	err = cfg.applyConfigTOML(`archive_content = "metadata"`)
	require.EqualError(t, err,
		`archive_content must be "full", "transcripts", or "usage" (got "metadata")`)
}

func TestArchiveContentFromEnvironment(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want ArchiveContent
	}{
		{name: "valid", env: "transcripts", want: ArchiveContentTranscripts},
		{name: "invalid keeps default", env: "everything", want: ArchiveContentFull},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", tt.env)

			cfg := f.LoadMinimal(t)

			assert.Equal(t, tt.want, cfg.ArchiveContent)
		})
	}
}

func TestArchiveContentFileWinsOverEnvironment(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `archive_content = "usage"`+"\n")
	t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", "transcripts")

	cfg := f.LoadMinimal(t)

	assert.Equal(t, ArchiveContentUsage, cfg.ArchiveContent)
}

func TestResolveDataDir_ExpandsHome(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	t.Setenv("AGENTSVIEW_DATA_DIR", "~/agentsview-data")

	dir, err := ResolveDataDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "agentsview-data"), dir)
}

// TestDataDir_LegacyEnvFallback verifies that the legacy AGENT_VIEWER_DATA_DIR
// env var still takes effect when the canonical AGENTSVIEW_DATA_DIR is unset,
// and that the canonical name wins when both are set.
func TestDataDir_LegacyEnvFallback(t *testing.T) {
	t.Run("legacy used when canonical unset", func(t *testing.T) {
		legacy := canonicalTempDir(t)
		t.Setenv("AGENT_VIEWER_DATA_DIR", legacy)
		dir, err := ResolveDataDir()
		require.NoError(t, err)
		assert.Equal(t, legacy, dir)
	})

	t.Run("canonical wins over legacy", func(t *testing.T) {
		legacy := canonicalTempDir(t)
		canonical := canonicalTempDir(t)
		t.Setenv("AGENT_VIEWER_DATA_DIR", legacy)
		t.Setenv("AGENTSVIEW_DATA_DIR", canonical)
		dir, err := ResolveDataDir()
		require.NoError(t, err)
		assert.Equal(t, canonical, dir, "canonical should win")
	})
}

func TestEnvOverridesConfigFile(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteTOML(t, map[string]any{
		"codex_sessions_dirs": []string{absoluteTestPath(t, "/from/config")},
	})
	t.Setenv("CODEX_SESSIONS_DIR", absoluteTestPath(t, "/from/env"))

	cfg := f.LoadMinimal(t)

	dirs := cfg.ResolveDirs(parser.AgentCodex)
	assert.Equal(t, []string{absoluteTestPath(t, "/from/env")}, dirs)
}

func TestLoadFile_MalformedDirValueLogsWarning(t *testing.T) {
	f := newConfigFixture(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	// Write a config where claude_project_dirs is a string
	// instead of a string array.
	f.WriteTOML(t, map[string]any{
		"claude_project_dirs": absoluteTestPath(t, "/not/an/array"),
	})

	// Capture log output during Load.
	buf := captureLog(t)

	cfg := f.LoadMinimal(t)

	// The malformed key should trigger a warning.
	assertLogContains(t, buf, "agents.claude.dirs", "expected string array")

	// ResolveDirs should return the default (malformed value
	// was not applied).
	dirs := cfg.ResolveDirs(parser.AgentClaude)
	home, _ := os.UserHomeDir()
	defaultDir := filepath.Join(home, ".claude", "projects")
	assert.Equal(t, []string{defaultDir}, dirs)
}

func TestLoadFile_ResultContentBlockedCategories(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]any
		want   []string
	}{
		{
			"NoConfigFileUsesDefault",
			map[string]any{},
			[]string{"Read", "Glob"},
		},
		{
			"ConfigFileOverridesWithCustomArray",
			map[string]any{
				"result_content_blocked_categories": []string{"Bash"},
			},
			[]string{"Bash"},
		},
		{
			"ConfigFileWithMultipleCategories",
			map[string]any{
				"result_content_blocked_categories": []string{"Bash", "Write", "Edit"},
			},
			[]string{"Bash", "Write", "Edit"},
		},
		{
			"ConfigFileWithEmptyArrayClearsBlocklist",
			map[string]any{
				"result_content_blocked_categories": []string{},
			},
			[]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadMinimalWithConfig(t, tt.config)

			assert.Equal(t, tt.want, cfg.ResultContentBlockedCategories)
		})
	}
}

func TestLoadFile_EventsCoalesceInterval(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]any
		want   time.Duration
	}{
		{
			"NoConfigFileUsesDefault",
			map[string]any{},
			10 * time.Second,
		},
		{
			"ConfigFileOverrides",
			map[string]any{
				"events_coalesce_interval": "5s",
			},
			5 * time.Second,
		},
		{
			"ConfigFileExplicitZeroDisables",
			map[string]any{
				"events_coalesce_interval": "0s",
			},
			0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadMinimalWithConfig(t, tt.config)
			assert.Equal(t, tt.want, cfg.EventsCoalesceInterval)
		})
	}
}

func TestLoadFile_SyncIdleAfter(t *testing.T) {
	for _, tt := range []struct {
		name string
		data map[string]any
		want time.Duration
	}{
		{"default", map[string]any{}, 10 * time.Minute},
		{"configured", map[string]any{"sync_idle_after": "4m"}, 4 * time.Minute},
		{"disabled", map[string]any{"sync_idle_after": "0"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadMinimalWithConfig(t, tt.data)
			assert.Equal(t, tt.want, cfg.SyncIdleAfter)
		})
	}
}

func TestLoadFile_DaemonIdleTimeout(t *testing.T) {
	tests := []struct {
		name string
		data map[string]any
		want time.Duration
	}{
		{name: "absent uses default", data: map[string]any{}, want: 20 * time.Minute},
		{name: "configured", data: map[string]any{"daemon_idle_timeout": "6h"}, want: 6 * time.Hour},
		{name: "explicit zero disables", data: map[string]any{"daemon_idle_timeout": "0s"}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadMinimalWithConfig(t, tt.data)
			assert.Equal(t, tt.want, cfg.DaemonIdleTimeout)
		})
	}
}

func TestLoadFile_SyncInterval(t *testing.T) {
	for _, tt := range []struct {
		name string
		data map[string]any
		want time.Duration
	}{
		{name: "absent uses default", data: map[string]any{}, want: 5 * time.Second},
		{name: "configured", data: map[string]any{"sync_interval": "60s"}, want: time.Minute},
		{name: "explicit zero is kept", data: map[string]any{"sync_interval": "0s"}, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadMinimalWithConfig(t, tt.data)
			assert.Equal(t, tt.want, cfg.SyncInterval)
		})
	}
}

func TestLoadFile_BackgroundSyncInterval(t *testing.T) {
	for _, tt := range []struct {
		name      string
		data      map[string]any
		want      time.Duration
		wantFloor time.Duration
	}{
		{
			name: "absent uses default", data: map[string]any{},
			want: 10 * time.Minute, wantFloor: 10 * time.Minute,
		},
		{
			name: "configured", data: map[string]any{"background_sync_interval": "30m"},
			want: 30 * time.Minute, wantFloor: 30 * time.Minute,
		},
		{
			name: "zero syncs at the live interval",
			data: map[string]any{"background_sync_interval": "0s"},
			want: 0, wantFloor: 5 * time.Second,
		},
		{
			name: "a longer live interval is never shortened in the background",
			data: map[string]any{"background_sync_interval": "1m", "sync_interval": "20m"},
			want: time.Minute, wantFloor: 20 * time.Minute,
		},
		{
			name: "no live minimum keeps the background interval",
			data: map[string]any{"sync_interval": "0s"},
			want: 10 * time.Minute, wantFloor: 10 * time.Minute,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadMinimalWithConfig(t, tt.data)
			assert.Equal(t, tt.want, cfg.BackgroundSyncInterval)
			assert.Equal(t, tt.wantFloor, cfg.BackgroundSyncFloor())
		})
	}
}

func TestLoadFile_PGConfig(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]any
		envURL string
		want   PGConfig
	}{
		{
			"NoConfig",
			map[string]any{},
			"",
			PGConfig{},
		},
		{
			"FromConfigFile",
			map[string]any{
				"pg": map[string]any{
					"url":          "postgres://localhost/test",
					"machine_name": "laptop",
				},
			},
			"",
			PGConfig{
				URL:         "postgres://localhost/test",
				MachineName: "laptop",
			},
		},
		{
			"EnvOverridesConfig",
			map[string]any{
				"pg": map[string]any{
					"url": "postgres://from-config",
				},
			},
			"postgres://from-env",
			PGConfig{
				URL: "postgres://from-env",
			},
		},
		{
			"EnvURLMergesFileFields",
			map[string]any{
				"pg": map[string]any{
					"url":          "postgres://from-config",
					"machine_name": "laptop",
				},
			},
			"postgres://from-env",
			PGConfig{
				URL:         "postgres://from-env",
				MachineName: "laptop",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteTOML(t, tt.config)
			if tt.envURL != "" {
				t.Setenv("AGENTSVIEW_PG_URL", tt.envURL)
			}

			cfg := f.LoadMinimal(t)

			resolved, err := cfg.ResolvePG()
			require.NoError(t, err)

			assert.Equal(t, tt.want.URL, resolved.URL)
			if tt.want.MachineName == "" {
				assert.NotEmpty(t, resolved.MachineName)
			} else {
				assert.Equal(t, tt.want.MachineName, resolved.MachineName)
			}
		})
	}
}

func TestResolvePGTarget_NamedTargets(t *testing.T) {
	cfg := Config{
		DefaultPG: "work",
		PGTargets: map[string]PGConfig{
			"work": {
				URL:         "postgres://work",
				MachineName: "workbox",
			},
			"archive": {
				URL:         "postgres://archive",
				MachineName: "archivebox",
			},
		},
		pgEnvOverrides: pgEnvOverrides{
			URL:         "postgres://env-default",
			MachineName: "envbox",
		},
	}

	defaultTarget, err := cfg.ResolvePG()
	require.NoError(t, err)
	assert.Equal(t, "postgres://env-default", defaultTarget.URL)
	assert.Equal(t, "envbox", defaultTarget.MachineName)

	archiveTarget, err := cfg.ResolvePGTarget("archive")
	require.NoError(t, err)
	assert.Equal(t, "postgres://archive", archiveTarget.URL)
	assert.Equal(t, "archivebox", archiveTarget.MachineName)
}

func TestResolvePGTargets_DefaultFirst(t *testing.T) {
	cfg := Config{
		DefaultPG: "work",
		PGTargets: map[string]PGConfig{
			"archive": {URL: "postgres://archive"},
			"work":    {URL: "postgres://work"},
		},
	}

	targets, err := cfg.ResolvePGTargets()
	require.NoError(t, err)
	require.Len(t, targets, 2)
	assert.Equal(t, "work", targets[0].Name)
	assert.True(t, targets[0].IsDefault)
	assert.Equal(t, "archive", targets[1].Name)
	assert.False(t, targets[1].IsDefault)
}

func TestResolvePGTargets_OneNamedTargetWithoutDefault(t *testing.T) {
	cfg := Config{
		PGTargets: map[string]PGConfig{
			"work": {URL: "postgres://work"},
		},
	}

	targets, err := cfg.ResolvePGTargets()
	require.NoError(t, err)
	require.Len(t, targets, 1)
	assert.Equal(t, "work", targets[0].Name)
	assert.True(t, targets[0].IsDefault)
}

func TestResolvePGTargets_MultipleNamedTargetsRequireDefault(t *testing.T) {
	cfg := Config{
		PGTargets: map[string]PGConfig{
			"work":    {URL: "postgres://work"},
			"archive": {URL: "postgres://archive"},
		},
	}

	_, err := cfg.ResolvePGTargets()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default_pg is required")
}

func TestLoadMinimal_DefersNamedPGValidationForNonPGCommands(t *testing.T) {
	dir := setupTestEnv(t)
	path := filepath.Join(dir, configFileName)
	data := []byte(`
default_pg = "missing"

[pg.work]
url = "postgres://work"
`)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	cfg, err := LoadMinimal()
	require.NoError(t, err)

	_, err = cfg.ResolvePG()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `default_pg "missing" does not match any named [pg.NAME] target`)
}

func TestLoadFile_PGMixedLegacyAndNamedTargetsFails(t *testing.T) {
	dir := setupTestEnv(t)
	path := filepath.Join(dir, configFileName)
	data := []byte(`
[pg]
url = "postgres://legacy"

[pg.archive]
url = "postgres://archive"
`)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	_, err := LoadMinimal()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot mix legacy [pg] fields with named [pg.NAME] targets")
}

func TestLoadFile_PGNamedTargetValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name: "reserved all target",
			toml: `
[pg.all]
url = "postgres://all"
`,
			wantErr: `named PG target "all" is reserved`,
		},
		{
			name: "reserved local target",
			toml: `
[pg.local]
url = "postgres://local"
`,
			wantErr: `named PG target "local" is reserved`,
		},
		{
			name: "duplicate normalized target names",
			toml: `
[pg.Work]
url = "postgres://work"

[pg.work]
url = "postgres://work2"
`,
			wantErr: `normalize to the same name "work"`,
		},
		{
			name: "named target must be table",
			toml: `
[pg]
archive = "postgres://archive"
`,
			wantErr: `[pg].archive must be a named target table`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			path := filepath.Join(dir, configFileName)
			require.NoError(t, os.WriteFile(path, []byte(tt.toml), 0o600))

			_, err := LoadMinimal()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestPGConfig_ProjectFilter(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `
[pg]
url = "postgres://localhost/test"
projects = ["alpha", "beta"]
`)

	cfg := f.LoadFile(t)

	require.Len(t, cfg.PG.Projects, 2)
	assert.Equal(t, "alpha", cfg.PG.Projects[0])
	assert.Equal(t, "beta", cfg.PG.Projects[1])
}

func TestPGConfig_ExcludeProjectFilter(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `
[pg]
url = "postgres://localhost/test"
exclude_projects = ["gamma"]
`)

	cfg := f.LoadFile(t)

	require.Len(t, cfg.PG.ExcludeProjects, 1)
	assert.Equal(t, "gamma", cfg.PG.ExcludeProjects[0])
}

func TestEnsureAuthTokenAdoptsPersistedToken(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `
auth_token = "persisted-token"
require_auth = true
`)

	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = f.Dir
	cfg.RequireAuth = true

	require.NoError(t, cfg.EnsureAuthToken())
	assert.Equal(t, "persisted-token", cfg.AuthToken)

	data, err := os.ReadFile(f.Path(configFileName))
	require.NoError(t, err)
	assert.Contains(t, string(data), `auth_token = "persisted-token"`)
}

func TestResolvePG_Defaults(t *testing.T) {
	cfg := Config{
		InstallationID: "installation-a",
		PG: PGConfig{
			URL: "postgres://localhost/test",
		},
	}
	resolved, err := cfg.ResolvePG()
	require.NoError(t, err, "ResolvePG")

	assert.Equal(t, "agentsview", resolved.Schema)
	assert.Equal(t, "installation-a", resolved.MachineName)
}

func TestLoadResolvesLocalMachineNameFromHostname(t *testing.T) {
	setupTestEnv(t)
	cfg, err := loadConfigFromPFlags(t)
	require.NoError(t, err)
	hostname, err := os.Hostname()
	require.NoError(t, err)

	assert.Equal(t, hostname, cfg.LocalMachineName)
}

func TestInstallationIDSurvivesHostnameChanges(t *testing.T) {
	dir := setupTestEnv(t)
	const id = "0123456789abcdef0123456789abcdef"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "telemetry-install-id"), []byte(id), 0o600))
	for _, hostname := range []string{"local", "host-a.local", "host-a.example", "host-b.example"} {
		cfg, err := Default()
		require.NoError(t, err)
		cfg.DataDir = dir
		cfg.LocalMachineName = hostname
		localDir := filepath.Join(dir, "claude")
		cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentClaude: {localDir}}
		cfg.sessionSourceConfigs = []sessionSourceConfig{
			{Agent: "copilot", Dir: filepath.Join(dir, "copilot")},
			{Agent: "codex", Dir: filepath.Join(dir, "codex"), Machine: new("host-c.example")},
		}
		// Each fresh config represents a process starting on a different network.
		require.NoError(t, finishLoadedConfig(&cfg))
		assert.Equal(t, hostname, cfg.LocalMachineName)
		assert.Equal(t, id, cfg.SourceMachines[parser.AgentClaude][localDir])
		require.Len(t, cfg.SessionSources, 2)
		assert.Equal(t, id, cfg.SessionSources[0].Machine)
		assert.Equal(t, "host-c.example", cfg.SessionSources[1].Machine)
		cfg.PG.URL = "postgres://localhost/test"
		pg, err := cfg.ResolvePG()
		require.NoError(t, err)
		assert.Equal(t, id, pg.MachineName)
	}
	before, err := os.ReadFile(filepath.Join(dir, configFileName))
	require.NoError(t, err)
	cfg, err := LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, id, cfg.InstallationID)
	after, err := os.ReadFile(filepath.Join(dir, configFileName))
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestLoadConfiguredLocalMachineName(t *testing.T) {
	dir := setupTestEnv(t)
	writeConfig(t, dir, map[string]any{
		"local_machine_name": "host-a.example",
		"cursor_secret":      "existing-secret",
	})
	cfg, err := LoadMinimal()
	require.NoError(t, err)
	assert.Equal(t, "host-a.example", cfg.LocalMachineName)
	assert.Equal(t, "existing-secret", cfg.CursorSecret)
}

func TestLoadRejectsInvalidLocalMachineName(t *testing.T) {
	for _, name := range []string{"", "  "} {
		t.Run(name, func(t *testing.T) {
			dir := setupTestEnv(t)
			writeConfig(t, dir, map[string]any{"local_machine_name": name})
			_, err := LoadMinimal()
			require.ErrorContains(t, err, "local_machine_name")
		})
	}
}

func TestLoadReportingMachineID(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    string
		wantErr bool
	}{
		{name: "installation identity", value: "00112233445566778899aabbccddeeff", want: "00112233445566778899aabbccddeeff"},
		{name: "host name", value: "host-a.example", wantErr: true},
		{name: "short identity", value: "00112233", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			writeConfig(t, dir, map[string]any{"reporting_machine_id": tt.value})
			cfg, err := LoadMinimal()
			if tt.wantErr {
				require.ErrorContains(t, err, "reporting_machine_id")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.ReportingMachineID)
		})
	}
}

func TestSavedMachineNamePreservesSymlinkedCodexMetadata(t *testing.T) {
	skipIfNotUnix(t)
	dir := setupTestEnv(t)
	writeConfig(t, dir, map[string]any{"local_machine_name": "host-a.example"})
	root := filepath.Join(dir, "archive", "sessions")
	home := filepath.Join(dir, "profile")
	require.NoError(t, os.MkdirAll(root, 0o700))
	require.NoError(t, os.MkdirAll(home, 0o700))
	alias := filepath.Join(home, "sessions")
	require.NoError(t, os.Symlink(root, alias))
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir
	cfg.LocalMachineName = "host-b.example"
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentCodex: {alias}}
	require.NoError(t, finishLoadedConfig(&cfg))
	assert.Equal(t, cfg.InstallationID, cfg.SourceMachines[parser.AgentCodex][root])
	assert.Contains(t, cfg.ProviderMetadata[parser.AgentCodex][root], home)
}

func TestResolvePG_ExpandsEnvVars(t *testing.T) {
	t.Setenv("PGPASS", "env-secret")
	t.Setenv("PGURL", "postgres://localhost/test")

	cfg := Config{
		PG: PGConfig{
			URL: "${PGURL}?password=${PGPASS}",
		},
	}

	resolved, err := cfg.ResolvePG()
	require.NoError(t, err, "ResolvePG")

	assert.Equal(t, "postgres://localhost/test?password=env-secret", resolved.URL)
}

func TestResolvePG_ExpandsBareEnvOnlyForWholeValue(t *testing.T) {
	t.Setenv("PGURL", "postgres://localhost/test")

	cfg := Config{
		PG: PGConfig{
			URL: "$PGURL",
		},
	}

	resolved, err := cfg.ResolvePG()
	require.NoError(t, err, "ResolvePG")

	assert.Equal(t, "postgres://localhost/test", resolved.URL)
}

func TestResolvePG_PreservesLiteralDollarSequencesInURL(t *testing.T) {
	t.Setenv("PGPASS", "env-secret")

	cfg := Config{
		PG: PGConfig{
			URL: "postgres://user:pa$word@localhost/db?application_name=$client&password=${PGPASS}",
		},
	}

	resolved, err := cfg.ResolvePG()
	require.NoError(t, err, "ResolvePG")

	assert.Equal(t, "postgres://user:pa$word@localhost/db?application_name=$client&password=env-secret", resolved.URL)
}

func TestResolvePG_ErrorsOnMissingEnvVar(t *testing.T) {
	cfg := Config{
		PG: PGConfig{
			URL: "${NONEXISTENT_PG_VAR}",
		},
	}

	_, err := cfg.ResolvePG()
	requireErrorContains(t, err, "NONEXISTENT_PG_VAR")
}

func TestResolvePG_ErrorsOnMissingBareEnvVar(t *testing.T) {
	cfg := Config{
		PG: PGConfig{
			URL: "$NONEXISTENT_PG_BARE_VAR",
		},
	}

	_, err := cfg.ResolvePG()
	requireErrorContains(t, err, "NONEXISTENT_PG_BARE_VAR")
}

// TestIsEnvDependentURL locks the helper to the same expansion semantics
// as expandBracedEnv: any ${VAR}, or a whole-string bare $VAR, is
// env-dependent; an embedded bare $VAR or literal dollar sequence is not.
func TestIsEnvDependentURL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"braced var", "${PGURL}", true},
		{"braced var embedded", "postgres://h/db?password=${PGPASS}", true},
		{"whole-string bare var", "$PGURL", true},
		{"whole-string bare var with surrounding space", "  $PGURL  ", true},
		{"embedded bare var not expanded", "postgres://$USER@host/db", false},
		{"literal dollar sequence", "postgres://user:pa$word@host/db", false},
		{"plain literal", "postgres://user:pass@localhost/db?sslmode=disable", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, IsEnvDependentURL(c.in))
		})
	}
}

// ResolvePG must not reject configs with both filter lists —
// that's a push-specific concern validated in runPGPush after
// CLI flags are merged. status and serve use ResolvePG too and
// shouldn't fail on push-only filter conflicts.
func TestResolvePG_AllowsBothFilterLists(t *testing.T) {
	cfg := Config{
		PG: PGConfig{
			URL:             "postgres://localhost/test",
			Projects:        []string{"alpha"},
			ExcludeProjects: []string{"beta"},
		},
	}
	_, err := cfg.ResolvePG()
	require.NoError(t, err, "ResolvePG should not reject filter conflicts")
}

func TestAutomatedConfigRoundTrip(t *testing.T) {
	cfg := loadPFlagsWithConfig(t, map[string]any{
		"automated": map[string]any{
			"prefixes": []string{
				"You are analyzing an essay",
				"You are grading quotes",
				"  ",                         // whitespace preserved here; normalization is db-side
				"You are analyzing an essay", // duplicate preserved here too
			},
			"substrings": []string{
				"invoked by roborev to perform this review",
				"  embedded marker  ",
				"invoked by roborev to perform this review",
			},
			"exact_matches": []string{
				"Warmup",
				"  Reply with exactly OK.  ",
				"Warmup",
			},
		},
	})
	wantPrefixes := []string{
		"You are analyzing an essay",
		"You are grading quotes",
		"  ",
		"You are analyzing an essay",
	}
	wantSubstrings := []string{
		"invoked by roborev to perform this review",
		"  embedded marker  ",
		"invoked by roborev to perform this review",
	}
	wantExactMatches := []string{
		"Warmup",
		"  Reply with exactly OK.  ",
		"Warmup",
	}
	assert.Equal(t, wantPrefixes, cfg.Automated.Prefixes)
	assert.Equal(t, wantSubstrings, cfg.Automated.Substrings)
	assert.Equal(t, wantExactMatches, cfg.Automated.ExactMatches)
}

func TestLoadFile_CustomModelPricing(t *testing.T) {
	tests := []struct {
		name string
		data map[string]any
		want map[string]CustomModelRate
	}{
		{
			name: "basic rates",
			data: map[string]any{
				"custom_model_pricing": map[string]CustomModelRate{
					"acme-ultra-2.1": {InputMicrodollarsPerMTok: money.MustParseDollars("2.0").Microdollars, OutputMicrodollarsPerMTok: money.MustParseDollars("8.0").Microdollars},
				},
			},
			want: map[string]CustomModelRate{
				"acme-ultra-2.1": {InputMicrodollarsPerMTok: money.MustParseDollars("2.0").Microdollars, OutputMicrodollarsPerMTok: money.MustParseDollars("8.0").Microdollars},
			},
		},
		{
			name: "multiple models with cache rates",
			data: map[string]any{
				"custom_model_pricing": map[string]CustomModelRate{
					"acme-ultra-2.1": {InputMicrodollarsPerMTok: money.MustParseDollars("2.0").Microdollars, OutputMicrodollarsPerMTok: money.MustParseDollars("8.0").Microdollars, CacheCreationMicrodollarsPerMTok: money.MustParseDollars("2.5").Microdollars, CacheReadMicrodollarsPerMTok: money.MustParseDollars("0.2").Microdollars},
					"acme-fast-2.1":  {InputMicrodollarsPerMTok: money.MustParseDollars("0.8").Microdollars, OutputMicrodollarsPerMTok: money.MustParseDollars("4.0").Microdollars},
				},
			},
			want: map[string]CustomModelRate{
				"acme-ultra-2.1": {InputMicrodollarsPerMTok: money.MustParseDollars("2.0").Microdollars, OutputMicrodollarsPerMTok: money.MustParseDollars("8.0").Microdollars, CacheCreationMicrodollarsPerMTok: money.MustParseDollars("2.5").Microdollars, CacheReadMicrodollarsPerMTok: money.MustParseDollars("0.2").Microdollars},
				"acme-fast-2.1":  {InputMicrodollarsPerMTok: money.MustParseDollars("0.8").Microdollars, OutputMicrodollarsPerMTok: money.MustParseDollars("4.0").Microdollars},
			},
		},
		{
			name: "empty map omitted",
			data: map[string]any{},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadMinimalWithConfig(t, tt.data)

			if len(tt.want) == 0 {
				assert.Empty(t, cfg.CustomModelPricing)
				return
			}

			require.Len(t, cfg.CustomModelPricing, len(tt.want))
			for model, wantRate := range tt.want {
				got, ok := cfg.CustomModelPricing[model]
				if !ok {
					assert.Failf(t, "test failed", "missing model %q", model)
					continue
				}
				assert.Equal(t, wantRate, got, "model %q", model)
			}
		})
	}
}

func TestLoadFileRejectsNegativeCustomModelPricing(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[custom_model_pricing.model]
input_microdollars_per_mtok = -1
output_microdollars_per_mtok = 1
`)

	err := f.LoadMinimalErr(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rates must not be negative")
}

func TestLoadFile_CustomModelPricing1hCacheCreation(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[custom_model_pricing.model]
input_microdollars_per_mtok = 10000000
output_microdollars_per_mtok = 50000000
cache_creation_microdollars_per_mtok = 12500000
cache_creation_1h_microdollars_per_mtok = 20000000
cache_read_microdollars_per_mtok = 1000000
`)

	cfg := f.LoadMinimal(t)
	require.Contains(t, cfg.CustomModelPricing, "model")
	assert.Equal(t, int64(20_000_000),
		cfg.CustomModelPricing["model"].CacheCreation1hMicrodollarsPerMTok)
}

func TestLoadFileRejectsNegative1hCustomModelPricing(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[custom_model_pricing.model]
input_microdollars_per_mtok = 1
cache_creation_1h_microdollars_per_mtok = -1
`)

	err := f.LoadMinimalErr(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rates must not be negative")
}

func TestLoadFileRejectsLegacyCustomModelPricingFields(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[custom_model_pricing.model]
input = 3.0
output = 15.0
`)

	err := f.LoadMinimalErr(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "custom_model_pricing.model.input")
	assert.Contains(t, err.Error(), "input_microdollars_per_mtok")
}

func TestLoadFile_CustomModelPricingPriceAs(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[custom_model_pricing.empty]

[custom_model_pricing.fetched-alias]
price_as = "new-catalog-model"

[custom_model_pricing.qualified-deployment]
price_as = "provider/gpt-6-sol"
[custom_model_pricing."gpt-6-sol"]
price_as = "gpt-5.6-luna"

[custom_model_pricing.self]
price_as = "self"
`)

	cfg := f.LoadMinimal(t)
	assert.Equal(t, map[string]string{
		"fetched-alias":        "new-catalog-model",
		"qualified-deployment": "provider/gpt-6-sol",
		"gpt-6-sol":            "gpt-5.6-luna",
		"self":                 "self",
	}, PricingAliases(cfg.CustomModelPricing))
}

func TestLoadFileRejectsInvalidCustomModelPricingPriceAs(t *testing.T) {
	tests := []struct {
		name, config, want string
	}{
		{"both", `[custom_model_pricing.alias]
price_as = "gpt-6-sol"
input_microdollars_per_mtok = 0
`, `custom_model_pricing."alias": price_as cannot be combined with rate fields`},
		{"empty target", `[custom_model_pricing.alias]
price_as = ""
`, `price_as must not be empty`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, tt.config)
			err := f.LoadMinimalErr(t)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestLoadFile_RemoteHosts(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[[remote_hosts]]
host = "devbox1"
url = "https://devbox1.example.test"
token = "remote-token"
interval = "5m"

[[remote_hosts]]
host = "  laptop2  "
url = " https://laptop2.example.test "
token = " remote-token "
`)

	cfg := f.LoadMinimal(t)

	require.Len(t, cfg.RemoteHosts, 2)
	assert.Equal(t, RemoteHost{Host: "devbox1", URL: "https://devbox1.example.test", Token: "remote-token", Interval: 5 * time.Minute}, cfg.RemoteHosts[0])
	assert.Equal(t, 5*time.Minute, cfg.RemoteHosts[0].Interval)
	assert.Equal(t, time.Duration(0), cfg.RemoteHosts[1].Interval)
	// Remote values are trimmed before validation and sync.
	assert.Equal(t, RemoteHost{Host: "laptop2", URL: "https://laptop2.example.test", Token: "remote-token"}, cfg.RemoteHosts[1])
	require.NoError(t, cfg.ValidateRemoteHosts())
}

func TestLoadFile_RemoteHostsHTTP(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[[remote_hosts]]
host = "devbox1"
transport = "http"
url = "http://devbox1.tailnet.ts.net:8080"
token = "remote-token"
interval = "5m"
`)

	cfg := f.LoadMinimal(t)

	require.Len(t, cfg.RemoteHosts, 1)
	assert.Equal(t, RemoteHost{
		Host:      "devbox1",
		Transport: RemoteTransportHTTP,
		URL:       "http://devbox1.tailnet.ts.net:8080",
		Token:     "remote-token",
		Interval:  5 * time.Minute,
	}, cfg.RemoteHosts[0])
}

func TestLoadFile_RemoteHostsSSH(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[[remote_hosts]]
host = "devbox1"
transport = " ssh "
destination = "  user@a.example.test  "
interval = "5m"

[[remote_hosts]]
host = "laptop2"
transport = "ssh"
`)

	cfg := f.LoadMinimal(t)

	require.Len(t, cfg.RemoteHosts, 2)
	assert.Equal(t, RemoteHost{
		Host:        "devbox1",
		Transport:   RemoteTransportSSH,
		Destination: "user@a.example.test",
		Interval:    5 * time.Minute,
	}, cfg.RemoteHosts[0])
	assert.Equal(t, "user@a.example.test", cfg.RemoteHosts[0].SSHDestination())
	assert.Equal(t, "laptop2", cfg.RemoteHosts[1].SSHDestination())
	require.NoError(t, cfg.ValidateRemoteHosts())
}

func TestLoadFile_InvalidRemoteHostsDoNotBlockConfigLoad(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `[[remote_hosts]]
host = "devbox1"
transport = "http"
`)

	cfg := f.LoadMinimal(t)

	require.Len(t, cfg.RemoteHosts, 1)
	assert.Equal(t, RemoteTransportHTTP, cfg.RemoteHosts[0].Transport)
	assert.Equal(t, "devbox1", cfg.RemoteHosts[0].Host)
}

func TestValidateRemoteHosts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		hosts   []RemoteHost
		wantErr []string // substrings expected in error; empty => no error
	}{
		{"omitted transport uses http", []RemoteHost{{Host: "a", URL: "https://a.example.test", Token: "token"}}, nil},
		{"omitted transport requires credentials", []RemoteHost{{Host: "a"}}, []string{"url is required", "token is required"}},
		{"empty host", []RemoteHost{{Host: ""}}, []string{"host is required"}},
		{"aggregates entries", []RemoteHost{{Host: ""}, {Host: "b", Interval: -1}}, []string{"entry 1: host is required", "entry 2 (\"b\"): invalid interval"}},
		{"duplicate host", []RemoteHost{{Host: "a"}, {Host: "a"}}, []string{"duplicate host"}},
		{"none configured", nil, nil},
		{"negative interval", []RemoteHost{{Host: "a", Interval: -1}}, []string{"invalid interval"}},
		{"zero interval ok", []RemoteHost{{Host: "a", URL: "https://a.example.test", Token: "token", Interval: 0}}, nil},
		{"http valid", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://a.example.test", Token: "token"}}, nil},
		{"http requires url", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP}}, []string{"url is required"}},
		{"http requires token", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://a.example.test"}}, []string{"token is required"}},
		{"http rejects bad scheme", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "ftp://a.example.test"}}, []string{"url must use http or https"}},
		{"http rejects empty hostname with port", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "http://:8080"}}, []string{"url must include a host"}},
		{"http rejects query", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://a.example.test?token=x"}}, []string{"url must not include query"}},
		{"http rejects empty query delimiter", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://a.example.test?", Token: "token"}}, []string{"url must not include query"}},
		{"http rejects fragment", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://a.example.test/#remote"}}, []string{"url must not include fragment"}},
		{"http rejects empty fragment delimiter", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://a.example.test#", Token: "token"}}, []string{"url must not include fragment"}},
		{"http rejects userinfo", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://alice@a.example.test"}}, []string{"url must not include userinfo"}},
		{"ssh valid", []RemoteHost{{Host: "a", Transport: RemoteTransportSSH}}, nil},
		{"ssh with destination", []RemoteHost{{Host: "a", Transport: RemoteTransportSSH, Destination: "user@a.example.test"}}, nil},
		{"ssh rejects url", []RemoteHost{{Host: "a", Transport: RemoteTransportSSH, URL: "https://a.example.test"}}, []string{"url is only valid for http"}},
		{"ssh rejects token", []RemoteHost{{Host: "a", Transport: RemoteTransportSSH, Token: "token"}}, []string{"token is only valid for http"}},
		{"ssh rejects option-shaped destination", []RemoteHost{{Host: "a", Transport: RemoteTransportSSH, Destination: "-oProxyCommand=x"}}, []string{"destination must not start with -"}},
		{"ssh rejects option-shaped host without destination", []RemoteHost{{Host: "-a", Transport: RemoteTransportSSH}}, []string{"destination must not start with -"}},
		{"http rejects destination", []RemoteHost{{Host: "a", Transport: RemoteTransportHTTP, URL: "https://a.example.test", Token: "token", Destination: "a"}}, []string{"destination is only valid for ssh"}},
		{"omitted transport rejects destination", []RemoteHost{{Host: "a", URL: "https://a.example.test", Token: "token", Destination: "a"}}, []string{"destination is only valid for ssh"}},
		{"duplicate host across transports", []RemoteHost{{Host: "a", URL: "https://a.example.test", Token: "token"}, {Host: "a", Transport: RemoteTransportSSH}}, []string{"duplicate host"}},
		{"unknown transport", []RemoteHost{{Host: "a", Transport: RemoteTransport("sftp")}}, []string{"invalid transport \"sftp\"", "use http or ssh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := Config{RemoteHosts: tt.hosts}.ValidateRemoteHosts()
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			requireErrorContains(t, err, tt.wantErr...)
		})
	}
}

func TestValidateAutomaticRemoteHosts(t *testing.T) {
	t.Parallel()
	require.NoError(t, Config{RemoteHosts: []RemoteHost{
		{Host: "manual"},
		{Host: "a", Transport: RemoteTransportSSH, Interval: time.Minute},
	}}.ValidateAutomaticRemoteHosts())
	err := Config{RemoteHosts: []RemoteHost{
		{Host: "a"},
		{Host: "a", Transport: RemoteTransportSSH, Interval: time.Minute},
	}}.ValidateAutomaticRemoteHosts()
	requireErrorContains(t, err, "duplicate host")
}

func TestLoadFile_SyncIncludeCwdPrefixes(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `sync_include_cwd_prefixes = ["/home/me/work", "/home/me/oss"]
`)

	cfg := f.LoadMinimal(t)

	assert.Equal(t,
		[]string{"/home/me/work", "/home/me/oss"},
		cfg.SyncIncludeCwdPrefixes,
	)
}

func TestLoadMinimal_ExpandsUserSuppliedLocalPaths(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	f := newConfigFixture(t)
	f.WriteConfigText(t, `sync_include_cwd_prefixes = ["~/work"]
codex_sessions_dirs = ["~/codex-sessions"]

[vector]
db_path = "~/vectors.db"

[recall.extract.prompts]
dir = "~/recall-prompts"

[terminal]
mode = "custom"
custom_bin = "~/bin/terminal"

[agent.codex]
binary = "~/bin/codex"
sandbox = "~/bin/sandbox"
`)

	cfg := f.LoadMinimal(t)

	assert.Equal(t, []string{filepath.Join(home, "work")},
		cfg.SyncIncludeCwdPrefixes)
	assert.Equal(t, []string{filepath.Join(home, "codex-sessions")},
		cfg.ResolveDirs(parser.AgentCodex))
	assert.Equal(t, filepath.Join(home, "vectors.db"), cfg.Vector.DBPath)
	assert.Equal(t, filepath.Join(home, "recall-prompts"),
		cfg.Recall.Extract.Prompts.Dir)
	assert.Equal(t, filepath.Join(home, "bin", "terminal"),
		cfg.Terminal.CustomBin)
	assert.Equal(t, filepath.Join(home, "bin", "codex"),
		cfg.Agent["codex"].Binary)
	assert.Equal(t, filepath.Join(home, "bin", "sandbox"),
		cfg.Agent["codex"].Sandbox)
}

func TestIsDefaultAgentsviewDBPath(t *testing.T) {
	t.Parallel()

	// A plain file inside a real ~/.agentsview directory.
	defaultDir := filepath.Join(canonicalTempDir(t), ".agentsview")
	require.NoError(t, os.MkdirAll(defaultDir, 0o700))
	defaultDB := filepath.Join(defaultDir, "sessions.db")
	require.NoError(t, os.WriteFile(defaultDB, []byte("db"), 0o600))

	// A plain file outside ~/.agentsview.
	labDir := filepath.Join(canonicalTempDir(t), "recall-lab-data")
	require.NoError(t, os.MkdirAll(labDir, 0o700))
	labDB := filepath.Join(labDir, "sessions.db")
	require.NoError(t, os.WriteFile(labDB, []byte("db"), 0o600))

	// A symlink whose target already exists inside ~/.agentsview.
	liveLink := filepath.Join(labDir, "live-link.db")
	require.NoError(t, os.Symlink(defaultDB, liveLink))

	// An absolute symlink whose target does not exist yet. Opening SQLite
	// through it would create the production archive, so it must be guarded
	// even though EvalSymlinks cannot resolve the dangling target.
	danglingLink := filepath.Join(labDir, "dangling.db")
	require.NoError(t, os.Symlink(
		filepath.Join(defaultDir, "not-created-yet.db"), danglingLink,
	))

	// A relative dangling symlink resolves against the link's own directory.
	siblingRoot := canonicalTempDir(t)
	require.NoError(t, os.MkdirAll(
		filepath.Join(siblingRoot, ".agentsview"), 0o700,
	))
	relLinkDir := filepath.Join(siblingRoot, "lab")
	require.NoError(t, os.MkdirAll(relLinkDir, 0o700))
	relLink := filepath.Join(relLinkDir, "sessions.db")
	require.NoError(t, os.Symlink(
		filepath.Join("..", ".agentsview", "missing.db"), relLink,
	))

	// A symlink pointing at a harmless location is not the default archive.
	safeLink := filepath.Join(labDir, "safe-link.db")
	require.NoError(t, os.Symlink(labDB, safeLink))

	tests := []struct {
		name   string
		dbPath string
		want   bool
	}{
		{"empty", "", false},
		{"whitespace", "   ", false},
		{"plain file in default dir", defaultDB, true},
		{"plain file outside default dir", labDB, false},
		{"symlink to existing default db", liveLink, true},
		{"absolute dangling symlink into default dir", danglingLink, true},
		{"relative dangling symlink into default dir", relLink, true},
		{"symlink to non-default db", safeLink, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, IsDefaultAgentsviewDBPath(tc.dbPath))
		})
	}
}

func TestPGConfigPushVectorsEnabled(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	tests := []struct {
		name string
		cfg  PGConfig
		want bool
	}{
		{"unset defaults to true", PGConfig{}, true},
		{"explicit false", PGConfig{PushVectors: boolPtr(false)}, false},
		{"explicit true", PGConfig{PushVectors: boolPtr(true)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cfg.PushVectorsEnabled())
		})
	}
}

func TestPGConfig_LoadsFromTOML(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteTOML(t, map[string]any{
		"pg": map[string]any{
			"url":          "postgres://localhost/test",
			"push_vectors": false,
		},
	})

	cfg := f.LoadMinimal(t)

	assert.False(t, cfg.PG.PushVectorsEnabled())
}

func TestValidateArtifactOriginID(t *testing.T) {
	cases := []struct {
		name    string
		origin  string
		wantErr bool
	}{
		{"valid", "host-a", false},
		{"valid single word", "origin1", false},
		{"empty", "", true},
		{"reserved local", "local", true},
		{"leading whitespace", " origin", true},
		{"trailing whitespace", "origin ", true},
		{"contains slash", "a/b", true},
		{"contains backslash", `a\b`, true},
		{"leading dash", "-origin", true},
		{"trailing dash", "origin-", true},
		{"uppercase letter", "Origin", true},
		{"underscore", "origin_1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateArtifactOriginID(tc.origin)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLoadFileSessionSourceExpandsHomeRelativeDir(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `
[[session_sources]]
agent = "copilot"
dir = "~/sessions/archive"
machine = "archivebox"
`)

	cfg := f.LoadMinimal(t)

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	want := filepath.Join(home, "sessions", "archive")

	require.Len(t, cfg.SessionSources, 1)
	assert.Equal(t, want, cfg.SessionSources[0].Dir,
		"a structured root must be expanded or it is never scanned")
	assert.Contains(t, cfg.ResolveDirs(parser.AgentCopilot), want)
	assert.Equal(t, "archivebox", cfg.SourceMachines[parser.AgentCopilot][want])
	assert.NotContains(t, cfg.ResolveDirs(parser.AgentCopilot), "~/sessions/archive")
}

func TestLoadFileSessionSourceIdentitiesMapMachineToFile(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, `
[[session_sources]]
agent = "claude"
dir = "/sessions/laptop/claude"
machine = "laptop"
identities = "~/sessions/laptop/identities.json"

[[session_sources]]
agent = "codex"
dir = "/sessions/laptop/codex"
machine = "laptop"
identities = "~/sessions/laptop/identities.json"

[[session_sources]]
agent = "codex"
dir = "/sessions/buildbox/codex"
machine = "buildbox"
`)

	cfg := f.LoadMinimal(t)

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"laptop": filepath.Join(home, "sessions", "laptop", "identities.json"),
	}, cfg.SourceIdentities)
}

func TestLoadFileSessionSourceHomeRelativeDirDeduplicatesExpandedLegacyRoot(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	want := filepath.Join(home, "sessions", "archive")

	f := newConfigFixture(t)
	f.WriteConfigText(t, `
copilot_dirs = ["~/sessions/archive"]

[[session_sources]]
agent = "copilot"
dir = "~/sessions/archive"
machine = "archivebox"
`)

	cfg := f.LoadMinimal(t)

	dirs := cfg.ResolveDirs(parser.AgentCopilot)
	assert.Equal(t, []string{want}, dirs,
		"the structured root must collapse onto the equivalent legacy root")
	assert.Equal(t, "archivebox", cfg.SourceMachines[parser.AgentCopilot][want],
		"the structured entry must relabel the root it deduplicates onto")
}

func TestLoadFileSessionSourceAbsoluteDirDeduplicatesRelativeLegacyRoot(t *testing.T) {
	cwd, err := os.Getwd()
	require.NoError(t, err)
	relative := filepath.Join("testdata", "session-source-alias")
	absolute := filepath.Join(cwd, relative)

	cfg := loadMinimalWithConfig(t, map[string]any{
		"copilot_dirs": []string{relative},
		"session_sources": []map[string]any{{
			"agent":   "copilot",
			"dir":     absolute,
			"machine": "archivebox",
		}},
	})

	assert.Equal(t, []string{absolute}, cfg.ResolveDirs(parser.AgentCopilot),
		"equivalent roots must retain one scan path")
	assert.Equal(t, map[string]string{absolute: "archivebox"},
		cfg.SourceMachines[parser.AgentCopilot],
		"the structured entry must relabel the equivalent legacy root")
}

func TestDisabledAgentsNormalizeWithoutHidingConfiguredDirs(t *testing.T) {
	cfg, err := Default()
	require.NoError(t, err)
	geminiDirs := append([]string(nil), cfg.AgentDirs[parser.AgentGemini]...)

	require.NoError(t, cfg.applyConfigTOML(`
disabled_agents = [" gemini ", "claude", "gemini"]
`))

	assert.Equal(t, []parser.AgentType{parser.AgentClaude, parser.AgentGemini},
		cfg.DisabledAgents,
	)
	assert.Equal(t, geminiDirs, cfg.ResolveDirs(parser.AgentGemini))
}

func TestDisabledAgentsRejectInvalidSessionProviders(t *testing.T) {
	tests := []struct {
		name    string
		agent   string
		wantErr string
	}{
		{
			name:    "unknown",
			agent:   "not-an-agent",
			wantErr: `disabled_agents: unknown session provider "not-an-agent"`,
		},
		{
			name:    "import only",
			agent:   "chatgpt",
			wantErr: `disabled_agents: "chatgpt" is not a configurable session provider`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Default()
			require.NoError(t, err)

			err = cfg.applyConfigTOML(
				`disabled_agents = ["` + tt.agent + `"]`,
			)

			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestDisabledAgentsExplicitEmptyArrayEnablesDefaults(t *testing.T) {
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DisabledAgents = []parser.AgentType{parser.AgentGemini}

	require.NoError(t, cfg.applyConfigTOML(`disabled_agents = []`))

	assert.Empty(t, cfg.DisabledAgents)
	assert.NotEmpty(t, cfg.ResolveDirs(parser.AgentGemini))
}

func TestResolveDirs_EvenerPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, state, override string
		configured            bool
	}{
		{name: "home default"},
		{name: "XDG state default", state: "state"},
		{name: "explicit root", state: "state", override: "override", configured: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			// Windows temporary paths may use a short-name alias. Resolve the
			// existing root before appending the not-yet-created session paths.
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			t.Setenv("XDG_STATE_HOME", "")
			t.Setenv("EVENER_DIR", "")
			home, err := os.UserHomeDir()
			require.NoError(t, err)
			want := filepath.Join(home, ".local", "state", "evener")
			if tc.state != "" {
				state := filepath.Join(root, tc.state)
				t.Setenv("XDG_STATE_HOME", state)
				want = filepath.Join(state, "evener")
			}
			if tc.override != "" {
				want = filepath.Join(root, tc.override)
				t.Setenv("EVENER_DIR", want)
			}
			writeConfig(t, dir, map[string]any{})
			cfg, err := LoadMinimal()
			require.NoError(t, err)
			assert.Equal(t, []string{want}, cfg.ResolveDirs(parser.AgentType("evener")))
			assert.Equal(t, tc.configured, cfg.IsUserConfigured(parser.AgentType("evener")))
		})
	}
	t.Run("config root", func(t *testing.T) {
		dir := setupTestEnv(t)
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		t.Setenv("EVENER_DIR", "")
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		want := filepath.Join(root, "sessions")
		writeConfig(t, dir, map[string]any{"evener_dirs": []string{want}})
		cfg, err := LoadMinimal()
		require.NoError(t, err)
		assert.Equal(t, []string{want}, cfg.ResolveDirs(parser.AgentType("evener")))
		assert.True(t, cfg.IsUserConfigured(parser.AgentType("evener")))
	})
}

func TestResolveDirs_CodebuffRootEnvVar(t *testing.T) {
	t.Run("FREEBUFF_CONFIG_DIR re-roots the projects default", func(t *testing.T) {
		dir := setupTestEnv(t)
		setTestHome(t, canonicalTempDir(t))
		root := filepath.Join(dir, "freebuff-root")
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		t.Setenv("CODEX_HOME", "")
		t.Setenv("CODEBUFF_DIR", "")
		t.Setenv("FREEBUFF_CONFIG_DIR", root)
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{filepath.Join(root, "projects")},
			cfg.ResolveDirs(parser.AgentCodebuff))
	})

	t.Run("CODEBUFF_DIR wins over FREEBUFF_CONFIG_DIR", func(t *testing.T) {
		dir := setupTestEnv(t)
		setTestHome(t, canonicalTempDir(t))
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		t.Setenv("CODEX_HOME", "")
		t.Setenv("CODEBUFF_DIR", filepath.Join(dir, "override"))
		t.Setenv("FREEBUFF_CONFIG_DIR", filepath.Join(dir, "freebuff-root"))
		writeConfig(t, dir, map[string]any{})

		cfg, err := LoadMinimal()
		require.NoError(t, err)

		assert.Equal(t, []string{filepath.Join(dir, "override")},
			cfg.ResolveDirs(parser.AgentCodebuff))
	})
}

func TestLoadFile_ModelAliases(t *testing.T) {
	for _, tt := range []struct {
		name, data, badKey string
		want               map[string]string
	}{
		{name: "quoted names", data: "[model_aliases]\n\"qwen/qwen3.6\" = \"qwen3.6\"\n\"qwen3.6-mlx\" = \"qwen3.6\"", want: map[string]string{"qwen/qwen3.6": "qwen3.6", "qwen3.6-mlx": "qwen3.6"}},
		{name: "absent"},
		{name: "self alias", data: "[model_aliases]\n\"a\" = \"a\"", want: map[string]string{"a": "a"}},
		{name: "reserved all key", data: "[model_aliases]\n__all__ = \"group\"", badKey: `"__all__"`},
		{name: "reserved all name", data: "[model_aliases]\na = \"__all__\"", badKey: `"a"`},
		{name: "reserved other key", data: "[model_aliases]\n__other__ = \"group\"", badKey: `"__other__"`},
		{name: "reserved other name", data: "[model_aliases]\na = \"__other__\"", badKey: `"a"`},
		{name: "empty key", data: "[model_aliases]\n\"\" = \"group\"", badKey: `""`},
		{name: "empty name", data: "[model_aliases]\na = \"\"", badKey: `"a"`},
		{name: "comma key", data: "[model_aliases]\n\"a,b\" = \"group\"", badKey: `"a,b"`},
		{name: "comma name", data: "[model_aliases]\na = \"b,c\"", badKey: `"a"`},
		{name: "padded key", data: "[model_aliases]\n\" a \" = \"group\"", badKey: `" a "`},
		{name: "padded name", data: "[model_aliases]\na = \" group \"", badKey: `"a"`},
		{name: "chain", data: "[model_aliases]\na = \"b\"\nb = \"c\"", badKey: "alias chains are unsupported"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, tt.data)
			if tt.badKey != "" {
				require.ErrorContains(t, f.LoadMinimalErr(t), tt.badKey)
				return
			}
			cfg := f.LoadMinimal(t)
			assert.Equal(t, tt.want, cfg.ModelAliases)
		})
	}
}

func TestSaveVectorSetupPreservesSettings(t *testing.T) {
	for _, raw := range []string{
		"port = 12345\n[vector]\nenabled = false\ninclude_automated = true\n",
		"[vector]\nenabled = false\n[vector.embeddings]\nmodel = 'test-model'\ndimension = 3\nmodel_context_tokens = 0\nquery_prefix = ''\ndocument_prefix = ''\ninput_suffix = '!'\nrequest_dimensions = false\n[vector.embeddings.servers.local]\nendpoint = 'https://example.com/v1'\nmax_retries = 0\n",
	} {
		t.Run(raw, func(t *testing.T) {
			dir := setupTestEnv(t)
			path := filepath.Join(dir, configFileName)
			cfg, err := LoadReadOnly()
			require.NoError(t, err)
			// Setup reads edits made after the daemon loaded its config.
			require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
			var expected map[string]any
			_, err = toml.Decode(raw, &expected)
			require.NoError(t, err)
			expected["vector"].(map[string]any)["enabled"] = true
			require.NoError(t, cfg.SaveVectorSetup())
			var saved map[string]any
			_, err = toml.DecodeFile(path, &saved)
			require.NoError(t, err)
			assert.Equal(t, expected, saved)
			for _, disabled := range []bool{true, false} {
				require.NoError(t, cfg.SetVectorDisabled(disabled))
				section := expected["vector"].(map[string]any)
				if disabled {
					section["enabled"] = false
				} else {
					delete(section, "enabled")
				}
				saved = nil
				_, err = toml.DecodeFile(path, &saved)
				require.NoError(t, err)
				assert.Equal(t, expected, saved)
			}
		})
	}
}

func TestSaveVectorSetupRejectsInvalidCurrentSettings(t *testing.T) {
	for _, tc := range []struct{ name, raw, wantError string }{
		{name: "invalid token budget", raw: "[vector]\nenabled = false\n[vector.embeddings]\nmodel = 'test-model'\ndimension = 3\nmodel_context_tokens = 512\n[vector.embeddings.servers.local]\nendpoint = 'https://example.com/v1'\nmax_batch_tokens = 256\n"},
		{name: "array of vector tables", raw: "[[vector]]\nenabled = false\n[vector.embeddings]\nmodel = 'test-model'\ndimension = 3\n[vector.embeddings.servers.local]\nendpoint = 'https://example.com/v1'\n", wantError: "vector must be a table"},
		{name: "scalar vector", raw: "vector = 'preserve this value'\n", wantError: "vector must be a table"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			cfg, err := LoadReadOnly()
			require.NoError(t, err)
			path := filepath.Join(dir, configFileName)
			require.NoError(t, os.WriteFile(path, []byte(tc.raw), 0o600))
			_, setupErr := cfg.VectorSetupEmbeddings()
			saveErr := cfg.SaveVectorSetup()
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.raw, string(data))
			require.ErrorIs(t, setupErr, ErrInvalidVectorSetup)
			require.ErrorIs(t, saveErr, ErrInvalidVectorSetup)
			if tc.wantError != "" {
				require.ErrorContains(t, setupErr, tc.wantError)
			}
		})
	}
}

func TestAuthFlagRetiredOnlyBySuccessfulAuthSave(t *testing.T) {
	cfg, err := loadConfigFromPFlags(t, "--require-auth=false")
	require.NoError(t, err)
	require.False(t, cfg.AuthSettingsSaved)
	require.NoError(t, cfg.SaveSettings(map[string]any{"tool_result_images": ToolResultImages("drop")}))
	assert.False(t, cfg.AuthSettingsSaved)
	configPath := cfg.configPath()
	saved, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, []byte("[invalid"), 0o600))
	require.Error(t, cfg.SaveSettings(map[string]any{"require_auth": false}))
	assert.False(t, cfg.AuthSettingsSaved)
	require.NoError(t, os.WriteFile(configPath, saved, 0o600))
	require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": false}))
	assert.True(t, cfg.AuthSettingsSaved)
}

func TestAlmaRootResolution(t *testing.T) {
	// The variable that moves the current system's config folder, and the
	// position of that folder among the defaults.
	configVar, moved := "XDG_CONFIG_HOME", 1
	switch runtime.GOOS {
	case "windows":
		configVar, moved = "APPDATA", 2
	case "darwin":
		configVar, moved = "", -1
	}
	configHome := canonicalTempDir(t)
	resolve := func(t *testing.T, configDir, dataDir string) (defaults, dirs []string) {
		t.Helper()
		writeConfig(t, setupTestEnv(t), map[string]any{})
		home := canonicalTempDir(t)
		setTestHome(t, home)
		t.Setenv("ALMA_DATA_DIR", dataDir)
		if configVar != "" {
			t.Setenv(configVar, configDir)
		}
		cfg, err := LoadMinimal()
		require.NoError(t, err)
		return []string{
			filepath.Join(home, "Library", "Application Support", "alma"),
			filepath.Join(home, ".config", "alma"),
			filepath.Join(home, "AppData", "Roaming", "alma"),
		}, cfg.ResolveDirs(parser.AgentAlma)
	}

	t.Run("default", func(t *testing.T) {
		defaults, dirs := resolve(t, "", "")
		assert.Equal(t, defaults, dirs)
	})
	t.Run("moved config folder", func(t *testing.T) {
		if moved < 0 {
			t.Skip("macOS has no variable for this folder")
		}
		defaults, dirs := resolve(t, configHome, "")
		defaults[moved] = filepath.Join(configHome, "alma")
		assert.Equal(t, defaults, dirs)
	})
	t.Run("ALMA_DATA_DIR replaces every default", func(t *testing.T) {
		_, dirs := resolve(t, "", configHome)
		assert.Equal(t, []string{configHome}, dirs)
	})
}

func TestMusePersonalRootResolution(t *testing.T) {
	for _, mode := range []string{"default", "env", "config"} {
		t.Run(mode, func(t *testing.T) {
			dir := setupTestEnv(t)
			home := canonicalTempDir(t)
			setTestHome(t, home)
			t.Setenv("MUSE_PERSONAL_AGENTS_DIR", "")
			t.Setenv("CODEX_HOME", "")
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv("PI_CODING_AGENT_DIR", "")
			writeConfig(t, dir, map[string]any{})
			want := filepath.Join(home, "agents")
			if mode == "env" {
				want = filepath.Join(home, "explicit-root")
				t.Setenv("MUSE_PERSONAL_AGENTS_DIR", want)
			}
			cfg, err := LoadMinimal()
			require.NoError(t, err)
			if mode == "config" {
				want = filepath.Join(home, "configured-root")
				require.NoError(t, cfg.applyConfigTOML(
					"[agents.muse-personal]\ndirs = ["+strconv.Quote(want)+"]\n"))
			}
			assert.Equal(t, []string{want}, cfg.ResolveDirs(parser.AgentMusePersonal))
			assert.Equal(t, mode != "default", cfg.IsUserConfigured(parser.AgentMusePersonal))
		})
	}
}

func TestResolvePushLinksConfig(t *testing.T) {
	var cfg Config
	require.NoError(t, cfg.applyConfigTOML("resolve_push_links = true"))
	assert.True(t, cfg.ResolvePushLinks)
}

func TestCursorMaxTranscriptMBSetsParserCap(t *testing.T) {
	t.Cleanup(func() { parser.SetCursorMaxTranscriptMB(0) })
	tests := []struct {
		name    string
		value   any
		want    int64
		wantErr string
	}{
		{name: "omitted keeps default", want: parser.DefaultCursorMaxTranscriptMB << 20},
		{name: "raised", value: 64, want: 64 << 20},
		{name: "upper bound", value: 4096, want: 4096 << 20},
		{name: "negative", value: -1, wantErr: "cursor_max_transcript_mb must be between 1 and 4096, got -1"},
		{name: "too large", value: 4097, wantErr: "cursor_max_transcript_mb must be between 1 and 4096, got 4097"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser.SetCursorMaxTranscriptMB(1)
			dir := setupTestEnv(t)
			data := map[string]any{}
			if tt.value != nil {
				data["cursor_max_transcript_mb"] = tt.value
			}
			writeConfig(t, dir, data)
			_, err := loadConfigFromFlags(t)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cursor.CursorMaxTranscriptBytes())
		})
	}
}

func TestAssetsMaxMB(t *testing.T) {
	for _, tt := range []struct {
		name    string
		value   any
		want    int
		invalid bool
	}{
		{name: "default"}, {name: "configured", value: 2048, want: 2048}, {name: "negative", value: -1, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			data := map[string]any{}
			if tt.value != nil {
				data["assets_max_mb"] = tt.value
			}
			writeConfig(t, dir, data)
			cfg, err := loadConfigFromFlags(t)
			if tt.invalid {
				require.ErrorContains(t, err, "assets_max_mb")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.AssetsMaxMB)
		})
	}
}

func TestResolveDirs_QwenPawDefaults(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	t.Setenv("QWENPAW_DIR", "")
	def, ok := parser.AgentByType(parser.AgentQwenPaw)
	require.True(t, ok)
	for _, folder := range []string{".qwenpaw", ".copaw"} {
		require.NoError(t, os.Mkdir(filepath.Join(home, folder), 0o755))
		cfg, err := Default()
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(home, folder, "workspaces")}, cfg.ResolveDirs(def.Type))
	}
}

package config

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/environ"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testutil"
)

// injectedHome writes a config file and a private secret into a new home
// directory and returns that home and an environment that uses it.
func injectedHome(t *testing.T, name string, extra map[string]string) (string, environ.Env) {
	t.Helper()
	home, err := filepath.EvalSymlinks(testutil.PrivateTempDir(t))
	require.NoError(t, err)
	data := filepath.Join(home, ".agentsview")
	require.NoError(t, os.Mkdir(data, 0o700))
	testutil.WritePrivateFile(t, filepath.Join(home, "key"), name+"-file-key\n")
	require.NoError(t, os.WriteFile(filepath.Join(data, "config.toml"), []byte(`
host = "127.0.0.2"
cursor_admin_api_key_file = "~/key"
claude_project_dirs = ["~/claude"]

[insights]
endpoint = "https://models.example.com/v1"
model = "example-model"
api_key_env = "LOADER_INSIGHTS_KEY"

[raw_sync]
server = "https://sync.example.com"
`), 0o600))
	vars := map[string]string{
		"HOME": home, "USERPROFILE": home,
		"LOADER_INSIGHTS_KEY":            name + "-insights",
		"AGENTSVIEW_RAW_SYNC_CREDENTIAL": name + "-credential",
	}
	maps.Copy(vars, extra)
	return home, environ.Of(vars)
}

func TestLoaderReadsOnlyItsEnvironment(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, env := injectedHome(t, name, nil)
			cfg, err := From(env).LoadMinimal()
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(home, ".agentsview"), cfg.DataDir)
			assert.Equal(t, filepath.Join(home, ".agentsview", "sessions.db"), cfg.DBPath)
			assert.Equal(t, []string{filepath.Join(home, "claude")}, cfg.AgentDirs[parser.AgentClaude])
			assert.Equal(t, "127.0.0.2", cfg.Host)
			assert.Equal(t, env, cfg.Env())

			// Sections resolve secrets after the config has been copied.
			section := cfg
			assert.Equal(t, name+"-insights", section.Insights.APIKey())
			credential, err := section.RawSync.ResolveCredential()
			require.NoError(t, err)
			assert.Equal(t, name+"-credential", credential)
			key, err := section.ResolveCursorAdminAPIKey()
			require.NoError(t, err)
			assert.Equal(t, name+"-file-key", key)
		})
	}
}

func TestLoaderLayersFileEnvironmentAndFlags(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	_, env := injectedHome(t, "layers", map[string]string{
		"AGENTSVIEW_DATA_DIR": data, "AGENTSVIEW_MODE": "serve", "AGENTSVIEW_HOST": "127.0.0.3",
	})
	cfg, err := From(env).LoadMinimal()
	require.NoError(t, err)
	assert.Equal(t, data, cfg.DataDir)
	assert.Equal(t, "127.0.0.3", cfg.Host)

	flags := pflag.NewFlagSet("serve", pflag.ContinueOnError)
	RegisterServePFlags(flags)
	require.NoError(t, flags.Parse([]string{"--host", "127.0.0.4"}))
	cfg, err = From(env).LoadPFlags(flags)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.4", cfg.Host)
}

func TestLoaderDefaultSharesItsEnvironment(t *testing.T) {
	t.Parallel()
	_, env := injectedHome(t, "default", nil)
	cfg, err := From(env).Default()
	require.NoError(t, err)
	credential, err := cfg.RawSync.ResolveCredential()
	require.NoError(t, err)
	assert.Equal(t, "default-credential", credential)
}

func TestLoaderDisablesUpdateCheckFromEnvironmentOrFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  string
		file string
		want bool
	}{
		{name: "neither", file: "port = 8080\n", want: false},
		{name: "variable without a file", env: "1", want: true},
		{name: "variable with a file that does not set it", env: "1", file: "port = 8080\n", want: true},
		{name: "variable over a file that allows checks", env: "true", file: "disable_update_check = false\n", want: true},
		{name: "file alone", file: "disable_update_check = true\n", want: true},
		{name: "variable set to 0 keeps the file's opt-out", env: "0", file: "disable_update_check = true\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tc.file != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte(tc.file), 0o600))
			}
			cfg, err := From(environ.Of(map[string]string{
				"HOME": dir, "USERPROFILE": dir,
				"AGENTSVIEW_DATA_DIR":             dir,
				"AGENTSVIEW_DISABLE_UPDATE_CHECK": tc.env,
			})).LoadMinimal()
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.DisableUpdateCheck)
		})
	}
}

func TestLoaderDisablesPromoFromEnvironmentOrFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  string
		file string
		want bool
	}{
		{name: "neither"},
		{name: "variable", env: "1", want: true},
		{name: "variable over a file that allows it", env: "true", file: "disable_promo = false\n", want: true},
		{name: "file", file: "disable_promo = true\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte(tc.file), 0o600))
			cfg, err := From(environ.Of(map[string]string{
				"HOME": dir, "USERPROFILE": dir,
				"AGENTSVIEW_DATA_DIR": dir,
				"KENN_NO_PROMO":       tc.env,
			})).LoadMinimal()
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.DisablePromo)
		})
	}
}

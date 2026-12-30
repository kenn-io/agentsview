package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
)

func recallSetupConfig(t *testing.T, content string) Config {
	t.Helper()
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = testutil.PrivateTempDir(t)
	if content != "" {
		require.NoError(t, os.WriteFile(cfg.configPath(), []byte(content), 0o600))
	}
	return cfg
}

func reloadRecall(t *testing.T, cfg Config) RecallExtractConfig {
	t.Helper()
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	loaded, err := Default()
	require.NoError(t, err)
	require.NoError(t, loaded.applyConfigTOML(string(data)))
	require.NoError(t, resolveRecallExtractSecrets(&loaded.Recall.Extract))
	return loaded.Recall.Extract
}

func localSetup(key *string) RecallExtractSetup {
	return RecallExtractSetup{
		Enabled: true, Endpoint: "http://localhost:11434/v1", Model: "m", APIKey: key,
	}
}

func serverKey(t *testing.T, c RecallExtractConfig, name string) string {
	t.Helper()
	key, err := c.Servers[name].APIKey()
	require.NoError(t, err)
	return key
}

const handWrittenRecall = `[recall.extract]
enabled = true
model = "old"
quiet_period = "5m"
server = "box"

[recall.extract.servers.box]
endpoint = "https://box.example/v1"
api_key_env = "BOX_KEY"
timeout = "300s"
concurrency = 4
allow_http = true

[recall.extract.servers.other]
endpoint = "https://other.example/v1"
api_key_env = "OTHER_KEY"
`

func TestSaveRecallExtractKeepsUnrelatedServersAndSettings(t *testing.T) {
	t.Run("omitted key", func(t *testing.T) {
		cfg := recallSetupConfig(t, handWrittenRecall)
		require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{Enabled: true, Model: "new"}))

		saved := reloadRecall(t, cfg)
		assert.Equal(t, "new", saved.Model)
		assert.Equal(t, "5m", saved.QuietPeriod)
		box := saved.Servers["box"]
		assert.Equal(t, "https://box.example/v1", box.Endpoint)
		assert.Equal(t, "BOX_KEY", box.APIKeyEnv, "an omitted key keeps the key source")
		assert.Equal(t, "300s", box.Timeout)
		assert.Equal(t, 4, box.Concurrency)
		assert.True(t, box.AllowHTTP)
		assert.Equal(t, "OTHER_KEY", saved.Servers["other"].APIKeyEnv)
	})
	t.Run("turn off", func(t *testing.T) {
		cfg := recallSetupConfig(t, handWrittenRecall)
		before := reloadRecall(t, cfg)
		// Turning off skips the caller's check.
		require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{
			Enabled: false,
			Check:   func(RecallExtractConfig) error { return errors.New("empty prompt file") },
		}))

		after := reloadRecall(t, cfg)
		assert.False(t, after.Enabled)
		after.Enabled = true
		assert.Equal(t, before, after)
	})
}

func TestSaveRecallExtractExpandsPromptDirectory(t *testing.T) {
	home := canonicalTempDir(t)
	setTestHome(t, home)
	cfg := recallSetupConfig(t, "[recall.extract.prompts]\ndir = \"~/recall-prompts\"\n")
	require.NoError(t, cfg.SaveRecallExtract(localSetup(nil)))
	assert.Equal(t, filepath.Join(home, "recall-prompts"), cfg.Recall.Extract.Prompts.Dir)
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Contains(t, string(data), "~/recall-prompts")
}

func TestSaveRecallExtractReplacesOtherKeySources(t *testing.T) {
	cfg := recallSetupConfig(t, handWrittenRecall)
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{
		Enabled: true, Model: "m", APIKey: new("typed"),
	}))
	saved := reloadRecall(t, cfg)
	assert.Empty(t, saved.Servers["box"].APIKeyEnv)
	assert.Equal(t, "typed", serverKey(t, saved, "box"))
}

func TestSaveRecallExtractNewAddressDropsKeyAndAllowHTTP(t *testing.T) {
	cfg := recallSetupConfig(t, handWrittenRecall)
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{
		Enabled: true, Model: "m", Endpoint: "https://elsewhere.example/v1",
	}))
	box := reloadRecall(t, cfg).Servers["box"]
	assert.Equal(t, "https://elsewhere.example/v1", box.Endpoint)
	assert.Empty(t, box.APIKeyEnv)
	assert.Empty(t, box.APIKeyFile)
	assert.False(t, box.AllowHTTP, "plaintext permission stays with the old address")
}

func TestSaveRecallExtractSeveralServersNoneSelected(t *testing.T) {
	cfg := recallSetupConfig(t, strings.Replace(handWrittenRecall, `server = "box"`, "", 1))
	require.NoError(t, cfg.SaveRecallExtract(localSetup(nil)))

	saved := reloadRecall(t, cfg)
	assert.Equal(t, "settings", saved.Server)
	assert.Equal(t, "http://localhost:11434/v1", saved.Servers["settings"].Endpoint)
	assert.Equal(t, "https://box.example/v1", saved.Servers["box"].Endpoint)
}

func TestSaveRecallExtractIgnoresUnselectedServerKeyFile(t *testing.T) {
	cfg := recallSetupConfig(t, "[recall.extract]\nserver = \"live\"\n"+
		"[recall.extract.servers.live]\nendpoint = \"https://l.example/v1\"\n"+
		"[recall.extract.servers.dead]\nendpoint = \"https://x.example/v1\"\napi_key_file = \"/nonexistent/key\"\n")
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{
		Enabled: true, Model: "m",
		Check: func(RecallExtractConfig) error { return nil },
	}))
}

func TestSaveRecallExtractRejectsWithoutWriting(t *testing.T) {
	failing := func(RecallExtractConfig) error { return errors.New("bad prompt profile") }
	tests := []struct {
		name     string
		savedKey string
		setup    RecallExtractSetup
		want     string
	}{
		{"caller check", "", RecallExtractSetup{
			Enabled: true, Model: "m", Endpoint: "http://localhost:11434/v1", Check: failing,
		}, "bad prompt profile"},
		{"caller check with a saved key", "first", RecallExtractSetup{
			Enabled: true, Model: "m", Endpoint: "http://localhost:11434/v1",
			APIKey: new("second"), Check: failing,
		}, "bad prompt profile"},
		{"plaintext to another computer", "", RecallExtractSetup{
			Enabled: true, Model: "m", Endpoint: "http://box.example/v1",
		}, "plaintext http"},
		{"no address", "", RecallExtractSetup{Enabled: true, Model: "m"}, "endpoint is required"},
		{"not a url", "", RecallExtractSetup{Enabled: true, Model: "m", Endpoint: "localhost"}, "must be an http(s) URL"},
		{"no model", "", RecallExtractSetup{
			Enabled: true, Endpoint: "http://localhost:1/v1",
		}, "model is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := recallSetupConfig(t, "")
			if tt.savedKey != "" {
				require.NoError(t, cfg.SaveRecallExtract(localSetup(new(tt.savedKey))))
			}
			before, _ := os.ReadFile(cfg.configPath())
			keyFiles := recallKeyFiles(t, cfg)

			err := cfg.SaveRecallExtract(tt.setup)
			require.ErrorIs(t, err, ErrInvalidRecallSetup)
			require.ErrorContains(t, err, tt.want)
			after, _ := os.ReadFile(cfg.configPath())
			assert.Equal(t, string(before), string(after))
			assert.Equal(t, keyFiles, recallKeyFiles(t, cfg))
			if tt.savedKey != "" {
				assert.Equal(t, tt.savedKey, serverKey(t, reloadRecall(t, cfg), "settings"))
			}
		})
	}
}

func recallKeyFiles(t *testing.T, cfg Config) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(cfg.DataDir, recallKeyFilePrefix+"*"))
	require.NoError(t, err)
	return files
}

func TestSaveRecallExtractWritesKeyToPrivateFile(t *testing.T) {
	cfg := recallSetupConfig(t, "[recall.extract]\nquiet_period = \"5m\"\n")
	require.NoError(t, os.Chmod(cfg.configPath(), 0o644))
	require.NoError(t, cfg.SaveRecallExtract(localSetup(new("sekret-key"))))

	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "sekret-key")
	files := recallKeyFiles(t, cfg)
	require.Len(t, files, 1)
	saved := reloadRecall(t, cfg)
	assert.True(t, saved.Enabled)
	assert.Equal(t, "m", saved.Model)
	assert.Equal(t, "settings", saved.Server)
	assert.Equal(t, files[0], saved.Servers["settings"].APIKeyFile)
	assert.Equal(t, "sekret-key", serverKey(t, saved, "settings"))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(files[0])
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	assert.Equal(t, saved.Model, cfg.Recall.Extract.Model)
}

func TestSaveRecallExtractKeyFileCleanup(t *testing.T) {
	generated := func(t *testing.T, cfg *Config) string {
		t.Helper()
		require.NoError(t, cfg.SaveRecallExtract(localSetup(new("first"))))
		return reloadRecall(t, *cfg).Servers["settings"].APIKeyFile
	}
	shared := func(section string, home bool) func(*testing.T, *Config) string {
		return func(t *testing.T, cfg *Config) string {
			t.Helper()
			if home {
				setTestHome(t, filepath.Dir(cfg.DataDir))
			}
			keyFile := generated(t, cfg)
			reference := keyFile
			if home {
				reference = filepath.Join("~", filepath.Base(cfg.DataDir), filepath.Base(keyFile))
			}
			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			extra := fmt.Sprintf("\n%s\napi_key_file = %q\n", section, reference)
			require.NoError(t, os.WriteFile(cfg.configPath(), append(data, extra...), 0o600))
			return keyFile
		}
	}
	retained := func(t *testing.T, cfg *Config, path string) {
		t.Helper()
		key, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "first", string(key))
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Config) string
		check func(*testing.T, *Config, string)
	}{
		{"replaced", func(t *testing.T, cfg *Config) string {
			t.Helper()
			path := generated(t, cfg)
			require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{Enabled: true, Model: "m2"}))
			assert.Equal(t, "first", serverKey(t, reloadRecall(t, *cfg), "settings"))
			assert.Equal(t, []string{path}, recallKeyFiles(t, *cfg))
			return path
		}, func(t *testing.T, cfg *Config, path string) {
			t.Helper()
			assert.NoFileExists(t, path)
			files := recallKeyFiles(t, *cfg)
			require.Len(t, files, 1)
			assert.NotEqual(t, path, files[0])
		}},
		{"clear key", generated, func(t *testing.T, cfg *Config, _ string) {
			t.Helper()
			require.NoError(t, cfg.SaveRecallExtract(localSetup(new(""))))
			assert.Empty(t, recallKeyFiles(t, *cfg))
			assert.Empty(t, serverKey(t, reloadRecall(t, *cfg), "settings"))
		}},
		{"other recall server", shared("[recall.extract.servers.other]\nendpoint = \"https://other.example/v1\"", false), func(t *testing.T, cfg *Config, path string) {
			t.Helper()
			retained(t, cfg, path)
			assert.Equal(t, "first", serverKey(t, reloadRecall(t, *cfg), "other"))
		}},
		{"insights", shared("[insights]", false), retained},
		// A key-file reference expands home separately from prompt paths.
		{"insights home", shared("[insights]", true), retained},
		{"remote relative token", func(t *testing.T, cfg *Config) string {
			t.Helper()
			t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
			t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
			path := generated(t, cfg)
			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			extra := fmt.Sprintf("\n[remote]\nurl = \"https://example.test\"\ntoken_file = %q\n", filepath.Base(path))
			require.NoError(t, os.WriteFile(cfg.configPath(), append(data, extra...), 0o600))
			return path
		}, func(t *testing.T, cfg *Config, path string) {
			t.Helper()
			remote, err := LoadRemote()
			require.NoError(t, err)
			assert.Equal(t, path, remote.TokenFile)
			key, err := remote.ReadServerToken("")
			require.NoError(t, err)
			assert.Equal(t, "first", key)
		}},
		{"hand written", func(t *testing.T, cfg *Config) string {
			t.Helper()
			path := filepath.Join(testutil.PrivateTempDir(t), "box.key")
			require.NoError(t, os.WriteFile(path, []byte("first"), 0o600))
			content := fmt.Sprintf("[recall.extract]\nserver = \"box\"\n[recall.extract.servers.box]\nendpoint = \"https://box.example/v1\"\napi_key_file = %q\n", path)
			require.NoError(t, os.WriteFile(cfg.configPath(), []byte(content), 0o600))
			return path
		}, retained},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := recallSetupConfig(t, "")
			path := tc.setup(t, &cfg)
			require.NoError(t, cfg.SaveRecallExtract(localSetup(new("second"))))
			saved := reloadRecall(t, cfg)
			assert.Equal(t, "second", serverKey(t, saved, saved.Server))
			tc.check(t, &cfg, path)
		})
	}
}

func TestSaveRecallExtractRejectsKeyFileStartupWouldReject(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	cfg := recallSetupConfig(t, "")
	require.NoError(t, cfg.SaveRecallExtract(localSetup(new("first"))))
	oldFiles := recallKeyFiles(t, cfg)
	require.Len(t, oldFiles, 1)

	// Startup refuses a key file under a group-writable folder, such as a
	// home folder with mode 775.
	parent := filepath.Dir(cfg.DataDir)
	info, err := os.Stat(parent)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(parent, 0o775))
	t.Cleanup(func() { _ = os.Chmod(parent, info.Mode().Perm()) })

	require.ErrorIs(t, cfg.SaveRecallExtract(localSetup(new("second"))), ErrInvalidRecallSetup)
	assert.Equal(t, oldFiles, recallKeyFiles(t, cfg))
}

func TestSaveRecallExtractRefusesNonTables(t *testing.T) {
	for _, key := range []string{"recall", "recall.extract", "recall.extract.servers", "recall.extract.servers.settings"} {
		t.Run(key, func(t *testing.T) {
			original := key + " = 'keep'\n"
			cfg := recallSetupConfig(t, original)
			require.ErrorIs(t, cfg.SaveRecallExtract(localSetup(nil)), ErrConfigEdit)
			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			assert.Equal(t, original, string(data))
			assert.Empty(t, recallKeyFiles(t, cfg))
		})
	}
}

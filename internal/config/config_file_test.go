package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveSettingsAtomicallyReplacesFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"new", 0},
		{"existing group-readable", 0o640},
		{"existing world-readable", 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{DataDir: filepath.Join(t.TempDir(), "data")}
			path := cfg.configPath()
			if tc.mode != 0 {
				require.NoError(t, os.Mkdir(cfg.DataDir, 0o700))
				require.NoError(t, os.WriteFile(path, []byte("[custom]\nvalue = 'keep'\n"), 0o600))
				require.NoError(t, os.Chmod(path, tc.mode))
			} else {
				require.NoError(t, cfg.SaveSettings(map[string]any{"custom": map[string]any{"value": "keep"}}))
			}

			mode := tc.mode
			if mode == 0 {
				mode = 0o600
			}
			initial := configFileInfo(t, path)
			assertConfigMode(t, initial, mode)
			for _, token := range []string{"first", "second"} {
				require.NoError(t, cfg.SaveSettings(map[string]any{"github_token": token}))
				var saved struct {
					GithubToken string `toml:"github_token"`
					Custom      struct{ Value string }
				}
				_, err := toml.DecodeFile(path, &saved)
				require.NoError(t, err)
				assert.Equal(t, token, saved.GithubToken)
				assert.Equal(t, "keep", saved.Custom.Value)

				current := configFileInfo(t, path)
				assert.False(t, os.SameFile(initial, current), "save should publish a new file")
				assertConfigMode(t, current, mode)
				initial = current
			}
			assertNoConfigTemps(t, cfg.DataDir)
		})
	}
}

func TestSaveSettingsThroughSymlink(t *testing.T) {
	for _, tc := range []struct {
		name     string
		target   string
		absolute bool
		chain    bool
		exists   bool
	}{
		{name: "relative", target: "real.toml", exists: true},
		{name: "cross-directory", target: filepath.Join("other", "real.toml"), exists: true},
		{name: "absolute", target: filepath.Join("other", "real.toml"), absolute: true, exists: true},
		{name: "dangling chain", target: "real.toml", chain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir()}
			path := cfg.configPath()
			target := filepath.Join(cfg.DataDir, tc.target)
			dest := tc.target
			if tc.absolute {
				dest = target
			}
			if tc.chain {
				const hop = "hop.toml"
				makeConfigSymlink(t, dest, filepath.Join(cfg.DataDir, hop))
				dest = hop
			}
			mode := os.FileMode(0o600)
			if tc.exists {
				mode = 0o640
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
				require.NoError(t, os.WriteFile(target, []byte("require_auth = true\n"), 0o600))
				require.NoError(t, os.Chmod(target, mode))
			}
			makeConfigSymlink(t, dest, path)

			require.NoError(t, cfg.SaveSettings(map[string]any{"github_token": "saved"}))

			assertConfigLink(t, path, dest)
			if tc.chain {
				assertConfigLink(t, filepath.Join(cfg.DataDir, dest), tc.target)
			}
			var saved Config
			_, err := toml.DecodeFile(target, &saved)
			require.NoError(t, err)
			assert.Equal(t, "saved", saved.GithubToken)
			assert.Equal(t, tc.exists, saved.RequireAuth)
			info, err := os.Stat(target)
			require.NoError(t, err)
			assertConfigMode(t, info, mode)
			assertNoConfigTemps(t, cfg.DataDir)
			assertNoConfigTemps(t, filepath.Dir(target))
		})
	}
}

func TestConfigMigrationsPreserveSymlink(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, cfg *Config, target string)
	}{
		{"legacy JSON", func(t *testing.T, cfg *Config, _ string) {
			t.Helper()
			original := []byte(`{"require_auth": true}`)
			jsonPath := cfg.jsonConfigPath()
			require.NoError(t, os.WriteFile(jsonPath, original, 0o600))
			require.NoError(t, cfg.migrateJSONToTOML())
			assert.NoFileExists(t, jsonPath)
			backup, err := os.ReadFile(jsonPath + ".bak")
			require.NoError(t, err)
			assert.Equal(t, original, backup)
		}},
		{"legacy agent table", func(t *testing.T, cfg *Config, target string) {
			t.Helper()
			original := []byte("require_auth = true\nclaude_project_dirs = ['sessions']\n")
			require.NoError(t, os.WriteFile(target, original, 0o600))
			require.NoError(t, os.Chmod(target, 0o640))
			require.NoError(t, cfg.migrateAgentTables())
			var saved map[string]any
			_, err := toml.DecodeFile(target, &saved)
			require.NoError(t, err)
			assert.NotContains(t, saved, "claude_project_dirs")
			entry, ok := saved["agents"].(map[string]any)
			require.True(t, ok)
			claude, ok := entry["claude"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, []any{"sessions"}, claude["dirs"])
			info, err := os.Stat(target)
			require.NoError(t, err)
			assertConfigMode(t, info, 0o640)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir()}
			const dest = "real.toml"
			target := filepath.Join(cfg.DataDir, dest)
			makeConfigSymlink(t, dest, cfg.configPath())
			tc.run(t, &cfg, target)

			assertConfigLink(t, cfg.configPath(), dest)
			var saved Config
			_, err := toml.DecodeFile(target, &saved)
			require.NoError(t, err)
			assert.True(t, saved.RequireAuth)
			assertNoConfigTemps(t, cfg.DataDir)
		})
	}
}

func TestSaveSettingsConcurrentPatchesPreserveAllKeys(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteTOML(t, map[string]any{"custom": map[string]any{"value": "keep"}})

	const workers = 8
	runConcurrent(t, workers, func(i int) error {
		cfg := Config{DataDir: f.Dir}
		return cfg.SaveSettings(map[string]any{fmt.Sprintf("patch_%d", i): int64(i)})
	})

	saved := f.ReadTOMLMap(t)
	assert.Equal(t, map[string]any{"value": "keep"}, saved["custom"])
	for i := range workers {
		assert.Equal(t, int64(i), saved[fmt.Sprintf("patch_%d", i)])
	}
	assertNoConfigTemps(t, f.Dir)
}

func makeConfigSymlink(t *testing.T, dest, path string) {
	t.Helper()
	if err := os.Symlink(dest, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable: %v", err)
		}
		require.NoError(t, err)
	}
}

func assertConfigLink(t *testing.T, path, dest string) {
	t.Helper()
	got, err := os.Readlink(path)
	require.NoError(t, err)
	assert.Equal(t, dest, got)
}

func configFileInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	// Stat through a handle so Windows captures the file ID before replacement.
	file, err := os.Open(path)
	require.NoError(t, err)
	info, err := file.Stat()
	require.NoError(t, file.Close())
	require.NoError(t, err)
	return info
}

func assertConfigMode(t *testing.T, info os.FileInfo, mode os.FileMode) {
	t.Helper()
	if runtime.GOOS != "windows" {
		assert.Equal(t, mode, info.Mode().Perm())
	}
}

func assertNoConfigTemps(t *testing.T, dir string) {
	t.Helper()
	temps, err := filepath.Glob(filepath.Join(dir, ".*.tmp-*"))
	require.NoError(t, err)
	assert.Empty(t, temps)
}

func TestSaveSettingsWhileConfigReaderIsOpen(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": false}))
	reader, err := openReplaceableFile(cfg.configPath())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })

	// Keep a real config reader open across replacement, without a timing race.
	require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": true}))
	old, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Contains(t, string(old), "require_auth = false")
	data, err := readReplaceableFile(cfg.configPath())
	require.NoError(t, err)
	require.Contains(t, string(data), "require_auth = true")
}

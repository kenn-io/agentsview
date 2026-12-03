package config

import (
	"errors"
	"fmt"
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
		{name: "dangling chain with missing parent", target: filepath.Join("other", "real.toml"), chain: true},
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

func TestSaveSettingsRejectsReadOnlyConfig(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write files without write permission bits")
	}
	for _, tc := range []struct {
		name   string
		linked bool
	}{
		{name: "regular file"},
		{name: "relative symlink", linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir()}
			path := cfg.configPath()
			target := path
			const dest = "real.toml"
			if tc.linked {
				target = filepath.Join(cfg.DataDir, dest)
			}
			original := []byte("sentinel = 'keep'\n")
			require.NoError(t, os.WriteFile(target, original, 0o600))
			require.NoError(t, os.Chmod(target, 0o400))
			if tc.linked {
				makeConfigSymlink(t, dest, path)
			}
			initial := configFileInfo(t, target)
			assertConfigMode(t, initial, 0o400)

			require.ErrorIs(t, cfg.SaveSettings(map[string]any{"port": 9001}), os.ErrPermission)

			got, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, original, got)
			current := configFileInfo(t, target)
			assert.Equal(t, initial.Mode().Perm(), current.Mode().Perm())
			assert.True(t, os.SameFile(initial, current), "failed save should keep the original file")
			if tc.linked {
				assertConfigLink(t, path, dest)
			}
			assertNoConfigTemps(t, cfg.DataDir)
		})
	}
}

func TestSaveSettingsRejectsTargetExposedByDirectoryCreation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX traversal of a missing directory before '..'")
	}
	for _, tc := range []struct {
		name string
		leaf string
	}{
		{"entry link", configFileName},
		{"existing file", "real.toml"},
		{"another link", "hop.toml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir()}
			const realName = "real.toml"
			target := filepath.Join(cfg.DataDir, realName)
			original := []byte("sentinel = 'keep'\n")
			require.NoError(t, os.WriteFile(target, original, 0o600))
			require.NoError(t, os.Chmod(target, 0o640))
			hop := filepath.Join(cfg.DataDir, tc.leaf)
			if tc.leaf == "hop.toml" {
				makeConfigSymlink(t, realName, hop)
			}
			dest := "missing/../" + tc.leaf
			makeConfigSymlink(t, dest, cfg.configPath())
			_, err := os.Stat(cfg.configPath())
			require.ErrorIs(t, err, os.ErrNotExist)

			require.Error(t, cfg.SaveSettings(map[string]any{"port": 9001}))

			got, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, original, got)
			assertConfigMode(t, configFileInfo(t, target), 0o640)
			assertNoConfigTemps(t, cfg.DataDir)
			assertConfigLink(t, cfg.configPath(), dest)
			if tc.leaf == "hop.toml" {
				assertConfigLink(t, hop, realName)
			}
		})
	}
}

func TestSaveSettingsResolvesDotDotAfterDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX traversal of directory symlinks before '..'")
	}
	cfg := Config{DataDir: t.TempDir()}
	sub := filepath.Join(cfg.DataDir, "sub")
	require.NoError(t, os.MkdirAll(filepath.Join(sub, "dir"), 0o700))
	const aliasDest = "sub/dir"
	alias := filepath.Join(cfg.DataDir, "alias")
	makeConfigSymlink(t, aliasDest, alias)
	const dest = "alias/../real.toml"
	makeConfigSymlink(t, dest, cfg.configPath())
	target := filepath.Join(sub, "real.toml")
	require.NoError(t, os.WriteFile(target, []byte("sentinel = 'keep'\n"), 0o600))
	require.NoError(t, os.Chmod(target, 0o640))

	require.NoError(t, cfg.SaveSettings(map[string]any{"port": 9001}))

	var saved map[string]any
	_, err := toml.DecodeFile(target, &saved)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"sentinel": "keep", "port": int64(9001)}, saved)
	assertConfigMode(t, configFileInfo(t, target), 0o640)
	assert.NoFileExists(t, filepath.Join(cfg.DataDir, "real.toml"))
	assertConfigLink(t, cfg.configPath(), dest)
	assertConfigLink(t, alias, aliasDest)
	assertNoConfigTemps(t, sub)
}

func TestConfigReplacementFailureLeavesOldFile(t *testing.T) {
	for _, name := range []string{"regular file", "symlink"} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir()}
			path := cfg.configPath()
			target := path
			dest := filepath.Join("other", "real.toml")
			if name == "symlink" {
				target = filepath.Join(cfg.DataDir, dest)
				require.NoError(t, os.Mkdir(filepath.Dir(target), 0o700))
			}
			original := []byte("github_token = 'old'\n")
			require.NoError(t, os.WriteFile(target, original, 0o600))
			require.NoError(t, os.Chmod(target, 0o640))
			if name == "symlink" {
				makeConfigSymlink(t, dest, path)
			}

			newData := []byte("github_token = 'new'\n")
			publishErr := errors.New("replacement denied")
			var stagedPath, finalPath string
			var stagedData []byte
			var readErr error
			err := stageAndReplaceConfig(path, newData, func(staged, final string) error {
				stagedPath, finalPath = staged, final
				stagedData, readErr = os.ReadFile(staged)
				return publishErr
			})
			require.ErrorIs(t, err, publishErr)
			require.NoError(t, readErr)
			assert.Equal(t, newData, stagedData)
			expectedDir, err := filepath.EvalSymlinks(filepath.Dir(target))
			require.NoError(t, err)
			stagedDir, err := filepath.EvalSymlinks(filepath.Dir(stagedPath))
			require.NoError(t, err)
			assert.Equal(t, expectedDir, stagedDir)
			assert.True(t, os.SameFile(configFileInfo(t, target), configFileInfo(t, finalPath)))
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, original, got)
			assertConfigMode(t, configFileInfo(t, target), 0o640)
			if name == "symlink" {
				assertConfigLink(t, path, dest)
			}
			assertNoConfigTemps(t, cfg.DataDir)
			assertNoConfigTemps(t, filepath.Dir(target))
		})
	}
}

func TestSaveSettingsRejectsSymlinkLoop(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	const hop = "hop.toml"
	hopPath := filepath.Join(cfg.DataDir, hop)
	makeConfigSymlink(t, hop, cfg.configPath())
	makeConfigSymlink(t, configFileName, hopPath)

	require.Error(t, cfg.SaveSettings(map[string]any{"github_token": "not saved"}))
	assertConfigLink(t, cfg.configPath(), hop)
	assertConfigLink(t, hopPath, configFileName)
	assertNoConfigTemps(t, cfg.DataDir)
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
	temps, err := filepath.Glob(filepath.Join(dir, ".config.toml.*"))
	require.NoError(t, err)
	assert.Empty(t, temps)
}

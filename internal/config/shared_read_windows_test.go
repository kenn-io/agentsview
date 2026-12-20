package config

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestLoadSymlinkConfigWhileTargetOpenForDelete(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.toml")
	require.NoError(t, os.WriteFile(target, []byte("require_auth = true\n"), 0o600))
	cfg := Config{DataDir: dir}
	if err := os.Symlink(target, cfg.configPath()); err != nil {
		t.Skipf("creating symlink: %v", err)
	}
	path, err := windows.UTF16PtrFromString(target)
	require.NoError(t, err)
	handle, err := windows.CreateFile(path, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, windows.CloseHandle(handle)) })
	require.NoError(t, cfg.loadConfigFile(true))
	assert.True(t, cfg.RequireAuth)
}

func TestSaveSettingsWhileConfigOpen(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	path := cfg.configPath()
	old := []byte("[custom]\nvalue = 'keep'\n")
	require.NoError(t, os.WriteFile(path, old, 0o600))

	held, err := openSharedFile(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, held.Close()) })
	require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": true}))
	data, err := io.ReadAll(held)
	require.NoError(t, err)
	assert.Equal(t, old, data)
	loaded, err := LoadReadOnlyAt(cfg.DataDir)
	require.NoError(t, err)
	assert.True(t, loaded.RequireAuth)
	saved, err := cfg.readConfigMap()
	require.NoError(t, err)
	custom, ok := saved["custom"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "keep", custom["value"])
}

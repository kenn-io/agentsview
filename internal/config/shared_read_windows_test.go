package config

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestSaveSettingsWhileConfigOpen(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	path := cfg.configPath()
	old := []byte("[custom]\nvalue = 'keep'\n")
	require.NoError(t, os.WriteFile(path, old, 0o600))

	ordinary, err := os.Open(path)
	require.NoError(t, err)
	err = writeConfigFileAtomically(path, old)
	require.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
	require.NoError(t, ordinary.Close())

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

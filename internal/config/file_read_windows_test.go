package config

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestConfigReadersDuringPublishingRename(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": true}))
	path16, err := windows.UTF16PtrFromString(cfg.configPath())
	require.NoError(t, err)
	// Atomic replacement retains DELETE access briefly after publishing the name.
	// Holding that handle also makes ordinary os.ReadFile fail deterministically.
	handle, err := windows.CreateFile(path16, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })

	t.Run("load", func(t *testing.T) {
		loaded := Config{DataDir: cfg.DataDir}
		require.NoError(t, loaded.loadConfigFile(true))
		require.True(t, loaded.RequireAuth)
	})
	t.Run("capture", func(t *testing.T) {
		_, found, err := readCaptureConfig(cfg.configPath())
		require.NoError(t, err)
		require.True(t, found)
	})
	t.Run("save", func(t *testing.T) {
		require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": false}))
	})
}

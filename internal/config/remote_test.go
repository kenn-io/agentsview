package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteConfigLayering(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "https://override.example")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[remote]\nurl = 'https://hub.example'\ntoken_file = 'token'\n[vector]\nprovider = 'invalid'\n"), 0600))
	cfg, err := LoadRemote()
	require.NoError(t, err)
	assert.Equal(t, "https://override.example", cfg.URL)
	assert.Equal(t, filepath.Join(dir, "token"), cfg.TokenFile)
}

func TestRemoteConfigWhitespaceOverrideIsUnset(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_REMOTE_URL", " \t ")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "  ")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[remote]\nurl = 'https://hub.example'\ntoken_file = 'token'\n"), 0o600))
	cfg, err := LoadRemote()
	require.NoError(t, err)
	assert.Equal(t, "https://hub.example", cfg.URL)
	assert.Equal(t, "[remote]", cfg.URLOrigin)
	assert.Equal(t, filepath.Join(dir, "token"), cfg.TokenFile)
	assert.Equal(t, "[remote] token_file", cfg.TokenOrigin)
}

func TestRemoteConfigRejectsUnknownKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[remote]\nurl = 'https://hub.example'\ntoken_fil = 'token'\n[other]\nkey = 1\n"), 0o600))
	_, err := LoadRemote()
	require.ErrorContains(t, err, "remote.token_fil: unknown config key")
}

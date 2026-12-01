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

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteConfigLayering(t *testing.T) {
	for _, tc := range []struct{ name, urlEnv, tokenEnv, config, wantURL, wantURLOrigin, wantTokenOrigin, wantError string }{
		{name: "environment override", urlEnv: "https://override.example", config: "[remote]\nurl = 'https://hub.example'\ntoken_file = 'token'\n[vector]\nprovider = 'invalid'\n", wantURL: "https://override.example"},
		{name: "whitespace is unset", urlEnv: " \t ", tokenEnv: "  ", config: "[remote]\nurl = 'https://hub.example'\ntoken_file = 'token'\n", wantURL: "https://hub.example", wantURLOrigin: "[remote]", wantTokenOrigin: "[remote] token_file"},
		{name: "unknown key", config: "[remote]\nurl = 'https://hub.example'\ntoken_fil = 'token'\n", wantError: "remote.token_fil: unknown config key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dir)
			t.Setenv("AGENTSVIEW_REMOTE_URL", tc.urlEnv)
			t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", tc.tokenEnv)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.config), 0o600))
			cfg, err := LoadRemote()
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantURL, cfg.URL)
			if tc.wantURLOrigin != "" {
				assert.Equal(t, tc.wantURLOrigin, cfg.URLOrigin)
				assert.Equal(t, tc.wantTokenOrigin, cfg.TokenOrigin)
				assert.Equal(t, filepath.Join(dir, "token"), cfg.TokenFile)
			}
		})
	}
}

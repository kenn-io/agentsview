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
		{name: "whitespace token_file in toml is unset", config: "[remote]\nurl = 'https://hub.example'\ntoken_file = ' \t '\n", wantURL: "https://hub.example", wantURLOrigin: "[remote]"},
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
				if tc.wantTokenOrigin != "" {
					assert.Equal(t, filepath.Join(dir, "token"), cfg.TokenFile)
				} else {
					assert.Empty(t, cfg.TokenFile)
				}
			}
		})
	}
}

func TestRemoteConfigValidate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		cfg     RemoteConfig
		wantErr string
	}{
		{name: "empty is valid"},
		{name: "token file requires url", cfg: RemoteConfig{TokenFile: "/tmp/token"}, wantErr: "requires url"},
		{name: "https valid", cfg: RemoteConfig{URL: "https://hub.example"}},
		{name: "loopback http valid", cfg: RemoteConfig{URL: "http://127.0.0.1:8080"}},
		{name: "non-loopback http rejected", cfg: RemoteConfig{URL: "http://hub.example"}, wantErr: "plaintext http"},
		{name: "non-loopback http allowed when opted in", cfg: RemoteConfig{URL: "http://hub.example", AllowInsecureHTTP: true}},
		{name: "empty hostname with port rejected", cfg: RemoteConfig{URL: "https://:443"}, wantErr: "has no host"},
		{name: "empty fragment delimiter rejected", cfg: RemoteConfig{URL: "https://hub.example#"}, wantErr: "query or fragment"},
		{name: "query rejected", cfg: RemoteConfig{URL: "https://hub.example?a=1"}, wantErr: "query or fragment"},
		{name: "userinfo rejected", cfg: RemoteConfig{URL: "https://user:pass@hub.example"}, wantErr: "URL credentials"},
		{name: "unix scheme rejected", cfg: RemoteConfig{URL: "unix:///tmp/sock"}, wantErr: "https:// or http://"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.cfg.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestRemoteConfigReadTokenPreservesReason(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-token")
	_, err := (RemoteConfig{
		URL:         "https://hub.example",
		TokenFile:   missing,
		TokenOrigin: "[remote] token_file",
	}).ReadToken()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "[remote] token_file")
	assert.Contains(t, err.Error(), missing)
	assert.NotContains(t, err.Error(), "check ownership and permissions")
}

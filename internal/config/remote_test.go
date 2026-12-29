package config

import (
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/environ"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestRemoteEditPreservesConfig(t *testing.T) {
	t.Parallel()
	for name, old := range map[string]string{
		"inline table": "remote = { url = 'https://old.example', token = 'old-token' }",
		"dotted keys":  "remote.url = 'https://old.example'\nremote.token = 'old-token'",
		"mixed case":   "[Remote]\nurl = 'https://old.example'\ntoken = 'old-token'",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{DataDir: t.TempDir()}
			path := cfg.configPath()
			const other = "[server]\nlabel = 'sample' # custom setting\n"
			require.NoError(t, os.WriteFile(path, []byte(old+"\n"+other), 0o600))
			require.NoError(t, os.Chmod(path, 0o640))
			target := RemoteConfig{URL: "https://new.example", TokenFile: "new-token"}
			require.NoError(t, cfg.ReplaceRemote(t.Context(), &target))
			got, err := cfg.SavedRemote(t.Context())
			require.NoError(t, err)
			assert.Equal(t, target, got)
			if runtime.GOOS != "windows" {
				info, err := os.Stat(path)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
			}
			target.TokenFile, target.Token = "", "inline-token"
			require.NoError(t, cfg.ReplaceRemote(t.Context(), &target))
			if runtime.GOOS != "windows" {
				info, err := os.Stat(path)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			}
			require.NoError(t, cfg.ReplaceRemote(t.Context(), nil))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, other, strings.TrimLeft(string(data), "\n"))
		})
	}
}

func TestRemoteEditRefusesBrokenConfig(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	const broken = "[remote_hosts\nhost = 'peer'\n"
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(broken), 0o600))
	for _, target := range []*RemoteConfig{nil, {URL: "https://hub.example"}} {
		require.ErrorIs(t, cfg.ReplaceRemote(t.Context(), target), ErrConfigEdit)
		data, err := os.ReadFile(cfg.configPath())
		require.NoError(t, err)
		assert.Equal(t, broken, string(data))
	}
}

func TestRemoteConfigLayering(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, urlEnv, tokenEnv, config, wantURL, wantURLOrigin, wantTokenOrigin, wantError string }{
		{name: "environment override", urlEnv: "https://override.example", config: "[remote]\nurl = 'https://hub.example'\ntoken_file = 'token'\n[vector]\nprovider = 'invalid'\n", wantURL: "https://override.example"},
		{name: "whitespace is unset", urlEnv: " \t ", tokenEnv: "  ", config: "[remote]\nurl = 'https://hub.example'\ntoken_file = 'token'\n", wantURL: "https://hub.example", wantURLOrigin: "[remote]", wantTokenOrigin: "[remote] token_file"},
		{name: "whitespace token_file in toml is unset", config: "[remote]\nurl = 'https://hub.example'\ntoken_file = ' \t '\n", wantURL: "https://hub.example", wantURLOrigin: "[remote]"},
		{name: "unknown key", config: "[remote]\nurl = 'https://hub.example'\ntoken_fil = 'token'\n", wantError: "remote.token_fil: unknown config key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			env := environ.Of(map[string]string{"HOME": dir, "USERPROFILE": dir, "AGENTSVIEW_DATA_DIR": dir, "AGENTSVIEW_REMOTE_TOKEN_FILE": tc.tokenEnv})
			if tc.urlEnv != "" {
				env = env.With("AGENTSVIEW_REMOTE_URL", tc.urlEnv)
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.config), 0o600))
			cfg, err := From(env).LoadRemote()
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
		{name: "localhost http valid", cfg: RemoteConfig{URL: "http://localhost:8080"}},
		{name: "IPv6 loopback http valid", cfg: RemoteConfig{URL: "http://[::1]:8080"}},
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
	}).ReadServerToken("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "[remote] token_file")
	assert.Contains(t, err.Error(), missing)
	assert.NotContains(t, err.Error(), "check ownership and permissions")
}

func TestRemoteSources(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ setting, want, wantErr string }{
		{"token='inline'", "inline", ""},
		{"token_env='ACCESS_TOKEN'", "from-env", ""},
		{"token_file='token'", "from-file", ""},
		{"token_env='MISSING'", "", "unset or empty"},
		{"token_env='9NAME'", "", "variable name"},
		{"token_env='bad-name'", "", "variable name"},
		{"credential_provider=[]", "", "executable"},
		{"credential_provider=['  ']", "", "executable"},
		{"token='inline'\ntoken_file='missing'", "", "only one"},
		{"token='inline'\ntoken_env='ACCESS_TOKEN'", "", "only one"},
		{"token_file='missing'\ntoken_env='ACCESS_TOKEN'", "", "only one"},
		{"credential_provider=['example-helper']\ntoken='inline'", "", "only one"},
		{"credential_provider=['example-helper']\ntoken_file='missing'", "", "only one"},
		{"credential_provider=['example-helper']\ntoken_env='ACCESS_TOKEN'", "", "only one"},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			t.Parallel()
			data := testutil.PrivateTempDir(t)
			testutil.WritePrivateFile(t, filepath.Join(data, "token"), "from-file\n")
			require.NoError(t, os.WriteFile(filepath.Join(data, "config.toml"), []byte("[remote]\nurl='https://hub.example'\n"+tc.setting+"\n"), 0o600))
			env := environ.Of(map[string]string{"HOME": data, "USERPROFILE": data, "AGENTSVIEW_DATA_DIR": data, "ACCESS_TOKEN": "from-env"})
			cfg, err := From(env).LoadRemote()
			if err == nil {
				err = cfg.Validate()
			}
			var token string
			if err == nil {
				token, err = cfg.ReadServerToken("")
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.NotContains(t, err.Error(), "inline")
				assert.NotContains(t, err.Error(), "from-env")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, token)
		})
	}
}

func TestRemoteFilePermissions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	dir := testutil.PrivateTempDir(t)
	path := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(path, []byte("private-value"), 0o600))
	require.NoError(t, os.Chmod(path, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[remote]\nurl='https://hub.example'\ntoken_file='token'"), 0o600))
	cfg, err := From(environ.Of(map[string]string{"HOME": dir, "USERPROFILE": dir, "AGENTSVIEW_DATA_DIR": dir})).LoadRemote()
	require.NoError(t, err)
	_, err = cfg.ReadServerToken("")
	require.ErrorContains(t, err, "token_file")
	assert.NotContains(t, err.Error(), "private-value")
}

func TestRemoteDisabledAndLocalLoaders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := environ.Of(map[string]string{"AGENTSVIEW_DATA_DIR": dir, "HOME": dir, "USERPROFILE": dir})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("auth_token='local'\n[remote]\nurl='http://hub.example'\nallow_insecure=true\ntoken_env='MISSING'"), 0o600))
	cfg, err := From(env).LoadRemote()
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	cleared, err := From(env.With("AGENTSVIEW_REMOTE_URL", "")).LoadRemote()
	require.NoError(t, err)
	require.NoError(t, cleared.Validate())
	assert.Empty(t, cleared.URL)
	local, err := From(env).LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "local", local.AuthToken)
}

func TestRemoteCertificates(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTLSServer(nil)
	t.Cleanup(srv.Close)
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("example")}))
	require.NoError(t, RemoteConfig{URL: srv.URL, Certificate: cert + cert}.Validate())
	for _, invalid := range []string{key, cert + key, key + cert, "extra\n" + cert, cert + "trailing", "-----BEGIN CERTIFICATE-----\n" + cert, "  ", "-----BEGIN CERTIFICATE-----\nYQ==\n-----END CERTIFICATE-----"} {
		require.ErrorContains(t, RemoteConfig{URL: srv.URL, Certificate: invalid}.Validate(), "certificate")
	}
	require.ErrorContains(t, RemoteConfig{URL: "http://localhost", Certificate: cert}.Validate(), "HTTPS")
}

package config

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestHostedRawConfigLoadingAndEnvOverride(t *testing.T) {
	tests := []struct {
		name     string
		tomlBody string
		env      string
		want     bool
	}{
		{name: "default false"},
		{name: "toml true", tomlBody: "[raw_sync]\nhosted = true\n", want: true},
		{name: "toml false", tomlBody: "[raw_sync]\nhosted = false\n", want: false},
		{name: "env true overrides toml false", tomlBody: "[raw_sync]\nhosted = false\n", env: "true", want: true},
		{name: "env false overrides toml true", tomlBody: "[raw_sync]\nhosted = true\n", env: "false", want: false},
		{name: "env 1 without file", env: "1", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dir)
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", tc.env)
			if tc.tomlBody != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.tomlBody), 0o600))
			}

			cfg, err := LoadReadOnlyFor(ScopeLocal)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.HostedRawMode())

			hosted, err := LoadHostedRawMode()
			require.NoError(t, err)
			assert.Equal(t, tc.want, hosted)
		})
	}
}

func TestHostedRawConfigValidationAndErrorPrecedence(t *testing.T) {
	tests := []struct {
		name           string
		tomlBody       string
		env            string
		wantErr        error
		mustNotContain string
	}{
		{
			name:     "unknown raw_sync key",
			tomlBody: "[raw_sync]\nhostd = true\n",
			wantErr:  ErrRawSyncConfig,
		},
		{
			name:           "non-boolean hosted value hides rejected literal",
			tomlBody:       "[raw_sync]\nhosted = \"secret-literal\"\n",
			wantErr:        ErrRawSyncConfig,
			mustNotContain: "secret-literal",
		},
		{
			name:           "non-table raw_sync section",
			tomlBody:       "raw_sync = \"secret-section\"\n",
			wantErr:        ErrRawSyncConfig,
			mustNotContain: "secret-section",
		},
		{
			name:           "invalid env hides rejected literal",
			env:            "definitely-not-bool",
			wantErr:        ErrRawSyncHostedEnv,
			mustNotContain: "definitely-not-bool",
		},
		{
			name:     "invalid file raw_sync beats invalid env in both loaders",
			tomlBody: "[raw_sync]\nhostd = true\n",
			env:      "not-a-bool",
			wantErr:  ErrRawSyncConfig,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dir)
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", tc.env)
			if tc.tomlBody != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.tomlBody), 0o600))
			}

			_, err := LoadReadOnlyFor(ScopeLocal)
			require.ErrorIs(t, err, tc.wantErr)
			if tc.mustNotContain != "" {
				assert.NotContains(t, err.Error(), tc.mustNotContain)
			}

			_, err = LoadHostedRawMode()
			require.ErrorIs(t, err, tc.wantErr)
			if tc.mustNotContain != "" {
				assert.NotContains(t, err.Error(), tc.mustNotContain)
			}
		})
	}
}

func TestLoadHostedRawModeIgnoresUnrelatedPricingErrors(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
	// Invalid custom pricing type, valid [raw_sync] hosted = true.
	body := "[raw_sync]\nhosted = true\n[custom_model_pricing.\"m\"]\ninput_per_1m = \"bad\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600))

	hosted, err := LoadHostedRawMode()
	require.NoError(t, err)
	assert.True(t, hosted)

	// Unreadable TOML still honors AGENTSVIEW_RAW_SYNC_HOSTED=true.
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[broken toml"), 0o600))
	hosted, err = LoadHostedRawMode()
	require.NoError(t, err)
	assert.True(t, hosted)
}

func TestLoadPreservesLegacyJSONSettingsAcrossReloadsWhenHostedEnvSet(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	jsonPath := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(jsonPath, []byte(`{"host":"127.0.0.2"}`), 0o600))

	first, err := Load(nil)
	require.NoError(t, err)
	assert.True(t, first.HostedRawMode())
	assert.Equal(t, "127.0.0.2", first.Host)

	second, err := Load(nil)
	require.NoError(t, err)
	assert.True(t, second.HostedRawMode())
	assert.Equal(t, "127.0.0.2", second.Host)
}

func TestLoadDoesNotMigrateLegacyJSONOnInvalidHostedEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "not-a-bool")
	jsonPath := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(jsonPath, []byte(`{"host":"127.0.0.2"}`), 0o600))

	_, err := Load(nil)
	require.ErrorIs(t, err, ErrRawSyncHostedEnv)
	_, err = os.Stat(jsonPath)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, "config.toml"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRawSyncUploadConfigAndCredentialResolution(t *testing.T) {
	t.Run("loads upload fields and resolves private credential file", func(t *testing.T) {
		dir := secretDir(t)
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")

		credPath := filepath.Join(dir, "raw-sync.credential")
		testutil.WritePrivateFile(t, credPath, "avdc_test_secret_123\n")

		body := "[raw_sync]\n" +
			"upload = true\n" +
			"server = \"https://agents.example.test\"\n" +
			"device_id = \"laptop-1\"\n" +
			"credential_file = " + quoteTOMLString(credPath) + "\n" +
			"allow_insecure_http = true\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600))

		cfg, err := LoadReadOnlyFor(ScopeLocal)
		require.NoError(t, err)
		assert.True(t, cfg.RawSyncUploadEnabled())
		assert.False(t, cfg.HostedRawMode())
		assert.Equal(t, "https://agents.example.test", cfg.RawSync.Server)
		assert.Equal(t, "laptop-1", cfg.RawSync.DeviceID)
		assert.Equal(t, credPath, cfg.RawSync.CredentialFile)
		assert.True(t, cfg.RawSync.AllowInsecureHTTP)

		cred, err := cfg.RawSync.ResolveCredential()
		require.NoError(t, err)
		assert.Equal(t, "avdc_test_secret_123", cred)

		// CredentialFile must never appear in JSON serialization regardless of key spelling.
		encoded, err := json.Marshal(cfg.RawSync)
		require.NoError(t, err)
		encodedCredPath, err := json.Marshal(credPath)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), string(encodedCredPath))
		assert.NotContains(t, string(encoded), credPath)
		assert.NotContains(t, string(encoded), "CredentialFile")
		assert.NotContains(t, string(encoded), "credential_file")
	})

	t.Run("env credential overrides credential_file", func(t *testing.T) {
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "avdc_env_secret")
		rc := RawSyncConfig{CredentialFile: filepath.Join(t.TempDir(), "absent")}
		cred, err := rc.ResolveCredential()
		require.NoError(t, err)
		assert.Equal(t, "avdc_env_secret", cred)
	})

	t.Run("rejects world-readable credential file without leaking secret", func(t *testing.T) {
		skipIfNotUnix(t)
		t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")
		dir := secretDir(t)
		credPath := filepath.Join(dir, "shared.credential")
		testutil.WritePrivateFile(t, credPath, "avdc_leaked_check\n")
		require.NoError(t, os.Chmod(credPath, 0o644))

		rc := RawSyncConfig{CredentialFile: credPath}
		_, err := rc.ResolveCredential()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "[raw_sync] credential_file")
		assert.NotContains(t, err.Error(), "avdc_leaked_check")
	})

	t.Run("rejects inline credential and bad field types without echoing values", func(t *testing.T) {
		tests := []struct {
			name           string
			tomlBody       string
			mustNotContain string
			wantContains   string
		}{
			{
				name:           "inline credential",
				tomlBody:       "[raw_sync]\ncredential = \"avdc_inline_secret\"\n",
				mustNotContain: "avdc_inline_secret",
				wantContains:   "raw_sync.credential is not supported",
			},
			{
				name:           "non-bool upload",
				tomlBody:       "[raw_sync]\nupload = \"yes-secret\"\n",
				mustNotContain: "yes-secret",
				wantContains:   "raw_sync.upload must be a boolean",
			},
			{
				name:         "non-bool allow_insecure_http",
				tomlBody:     "[raw_sync]\nallow_insecure_http = \"true\"\n",
				wantContains: "raw_sync.allow_insecure_http must be a boolean",
			},
			{
				name:         "non-string server",
				tomlBody:     "[raw_sync]\nserver = 42\n",
				wantContains: "raw_sync.server must be a string",
			},
			{
				name:         "non-string device_id",
				tomlBody:     "[raw_sync]\ndevice_id = true\n",
				wantContains: "raw_sync.device_id must be a string",
			},
			{
				name:         "non-string credential_file",
				tomlBody:     "[raw_sync]\ncredential_file = 123\n",
				wantContains: "raw_sync.credential_file must be a string",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("AGENTSVIEW_DATA_DIR", dir)
				t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.tomlBody), 0o600))

				_, err := LoadReadOnlyFor(ScopeLocal)
				require.ErrorIs(t, err, ErrRawSyncConfig)
				assert.Contains(t, err.Error(), tc.wantContains)
				if tc.mustNotContain != "" {
					assert.NotContains(t, err.Error(), tc.mustNotContain)
				}
			})
		}
	})
}

func quoteTOMLString(s string) string {
	return stringutil.QuoteJSON(s)
}

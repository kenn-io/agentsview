package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

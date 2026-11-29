package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostedRawConfigPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, file, env string
		want            bool
	}{
		{"default", "", "", false},
		{"file", "[raw_sync]\nhosted = true\n", "", true},
		{"env enables", "[raw_sync]\nhosted = false\n", "true", true},
		{"env disables", "[raw_sync]\nhosted = true\n", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dir)
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", tc.env)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.file), 0o600))
			cfg, err := LoadReadOnlyFor(ScopeLocal)
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.HostedRawMode())
			capture, err := LoadCapture()
			require.NoError(t, err)
			require.Equal(t, tc.want, capture.HostedRawMode)
		})
	}
}

// TestHostedRawConfigRejectsUnknownRawSyncKeys also owns the invalid-value
// diagnostics of the recognized raw_sync section: the error is the
// ErrRawSyncConfig sentinel that callers forward, and it never echoes the
// rejected value.
func TestHostedRawConfigRejectsUnknownRawSyncKeys(t *testing.T) {
	loaders := map[string]func() error{
		"normal":  func() error { _, err := LoadReadOnlyFor(ScopeLocal); return err },
		"capture": func() error { _, err := LoadCapture(); return err },
	}
	for _, tc := range []struct {
		name, file string
		want       []string
	}{
		{"raw sync key", "[raw_sync]\nhostd = true\n", []string{"raw_sync.hostd", "unknown"}},
		{"invalid hosted type", "[raw_sync]\nhosted = \"secret-value\"\n", []string{"raw_sync.hosted must be a boolean"}},
		{"invalid section type", "raw_sync = \"secret-value\"\n", []string{"raw_sync must be a table"}},
		{"invalid section array", "[[raw_sync]]\nhosted = true\n", []string{"raw_sync must be a table"}},
		{"other keys", "unknown_top = 1\n[unknown_table]\nkey = 1\n[raw_sync]\nhosted = true\n", nil},
	} {
		for _, env := range []string{"", "false"} {
			for name, load := range loaders {
				t.Run(tc.name+"/"+name+" env="+env, func(t *testing.T) {
					dir := t.TempDir()
					t.Setenv("AGENTSVIEW_DATA_DIR", dir)
					t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", env)
					require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.file), 0o600))
					err := load()
					if tc.want == nil {
						require.NoError(t, err)
						return
					}
					require.ErrorIs(t, err, ErrRawSyncConfig)
					for _, want := range tc.want {
						require.ErrorContains(t, err, want)
					}
					require.NotContains(t, err.Error(), "secret-value")
				})
			}
		}
	}
}

func TestHostedRawEnvironmentErrorIsSentinel(t *testing.T) {
	t.Setenv("AGENTSVIEW_DATA_DIR", t.TempDir())
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "2")
	_, err := LoadReadOnlyFor(ScopeLocal)
	require.ErrorIs(t, err, ErrRawSyncHostedEnv)
	_, err = LoadCapture()
	require.ErrorIs(t, err, ErrRawSyncHostedEnv)
}

// An unrelated pricing or file error must not hide an effective hosted setting
// that is determinable, while raw_sync diagnostics keep their own sentinel.
func TestLoadCaptureReportsHostedSettingBesidePricingError(t *testing.T) {
	const badPricing = "[custom_model_pricing.fixture]\ninput_microdollars_per_mtok = -1\n"
	for _, tc := range []struct {
		name, file, env string
		unreadable      bool
		wantHosted      bool
		wantSentinel    error
	}{
		{"env true, bad pricing", badPricing, "true", false, true, nil},
		{"env true, unreadable file", "", "true", true, true, nil},
		{"valid TOML hosted, bad pricing", "[raw_sync]\nhosted = true\n" + badPricing, "", false, true, nil},
		{"env false overrides TOML hosted", "[raw_sync]\nhosted = true\n" + badPricing, "false", false, false, nil},
		{"not hosted, bad pricing", badPricing, "", false, false, nil},
		{"invalid env with bad pricing", badPricing, "invalid", false, false, ErrRawSyncHostedEnv},
		{"invalid env and invalid raw_sync keep raw_sync diagnostic", "[raw_sync]\nhostd = true\n", "invalid", false, false, ErrRawSyncConfig},
		{"env true keeps raw_sync diagnostic", "[raw_sync]\nhostd = true\n" + badPricing, "true", false, false, ErrRawSyncConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dir)
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", tc.env)
			path := filepath.Join(dir, "config.toml")
			if tc.unreadable {
				require.NoError(t, os.Mkdir(path, 0o700))
			} else {
				require.NoError(t, os.WriteFile(path, []byte(tc.file), 0o600))
			}
			cfg, err := LoadCapture()
			require.Error(t, err)
			if tc.wantSentinel != nil {
				require.ErrorIs(t, err, tc.wantSentinel)
			}
			require.Equal(t, tc.wantHosted, cfg.HostedRawMode)
			require.Empty(t, cfg.CustomModelPricing)
		})
	}
}

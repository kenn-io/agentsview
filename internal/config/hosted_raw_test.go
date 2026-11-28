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

func TestHostedRawConfigRejectsUnknownRawSyncKeys(t *testing.T) {
	loaders := map[string]func() error{
		"normal":  func() error { _, err := LoadReadOnlyFor(ScopeLocal); return err },
		"capture": func() error { _, err := LoadCapture(); return err },
	}
	for _, tc := range []struct {
		name, file string
		reject     bool
	}{
		{"raw sync key", "[raw_sync]\nhostd = true\n", true},
		{"other keys", "unknown_top = 1\n[unknown_table]\nkey = 1\n[raw_sync]\nhosted = true\n", false},
	} {
		for _, env := range []string{"", "false"} {
			for name, load := range loaders {
				t.Run(tc.name+"/"+name+" env="+env, func(t *testing.T) {
					dir := t.TempDir()
					t.Setenv("AGENTSVIEW_DATA_DIR", dir)
					t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", env)
					require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.file), 0o600))
					err := load()
					if tc.reject {
						require.ErrorContains(t, err, "raw_sync.hostd")
						require.ErrorContains(t, err, "unknown")
					} else {
						require.NoError(t, err)
					}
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

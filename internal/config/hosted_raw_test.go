package config

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestHostedRawConfigPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, file, env string
		want            bool
	}{
		{"default", "", "", false}, {"file", "[raw_sync]\nhosted = true\n", "", true},
		{"env enables", "[raw_sync]\nhosted = false\n", "true", true},
		{"env disables", "[raw_sync]\nhosted = true\n", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dir)
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", tc.env)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.file), 0600))
			cfg, err := LoadReadOnlyFor(ScopeLocal)
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.HostedRawMode())
		})
	}
}

func TestHostedRawConfigRejectsInvalidEnvironment(t *testing.T) {
	t.Setenv("AGENTSVIEW_DATA_DIR", t.TempDir())
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "2")
	_, err := LoadReadOnlyFor(ScopeLocal)
	require.ErrorContains(t, err, "AGENTSVIEW_RAW_SYNC_HOSTED")
}

func TestHostedRawConfigRejectsUnknownRawSyncKeys(t *testing.T) {
	loaders := map[string]func() error{
		"normal":  func() error { _, err := LoadReadOnlyFor(ScopeLocal); return err },
		"capture": func() error { _, err := LoadCapture(); return err },
	}
	for _, env := range []string{"", "false"} {
		for name, load := range loaders {
			t.Run(name+" env="+env, func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("AGENTSVIEW_DATA_DIR", dir)
				t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", env)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"),
					[]byte("[raw_sync]\nhostd = true\n"), 0600))
				err := load()
				require.ErrorContains(t, err, "raw_sync.hostd")
				require.ErrorContains(t, err, "unknown")
			})
		}
	}
}

func TestHostedRawConfigKeepsOtherUnknownKeysAccepted(t *testing.T) {
	file := "unknown_top = 1\n[unknown_table]\nkey = 1\n[raw_sync]\nhosted = true\n"
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(file), 0600))
	cfg, err := LoadReadOnlyFor(ScopeLocal)
	require.NoError(t, err)
	require.True(t, cfg.HostedRawMode())
	capture, err := LoadCapture()
	require.NoError(t, err)
	require.True(t, capture.HostedRawMode)
}

func TestHostedRawEnvironmentErrorIsSentinel(t *testing.T) {
	t.Setenv("AGENTSVIEW_DATA_DIR", t.TempDir())
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "2")
	_, err := LoadReadOnlyFor(ScopeLocal)
	require.ErrorIs(t, err, ErrRawSyncHostedEnv)
	_, err = LoadCapture()
	require.ErrorIs(t, err, ErrRawSyncHostedEnv)
}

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

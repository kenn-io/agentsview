//go:build !windows

package gittrailer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHookPermissions(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		want os.FileMode
	}{
		{name: "executable legacy", mode: 0o700, want: 0o700},
		{name: "non-executable legacy", mode: 0o640, want: 0o740},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "commit-msg")
			require.NoError(t, os.WriteFile(path, []byte(legacyHookScript), 0o600))
			require.NoError(t, os.Chmod(path, tc.mode))
			require.NoError(t, upgradeHook(path, legacyHookScript, "replacement"))
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, tc.want, info.Mode().Perm())
			require.NoError(t, installHook(path, "replacement"))
			info, err = os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, tc.want, info.Mode().Perm())
		})
	}
}

func TestWriteHookNeedsReadableMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commit-msg")
	require.Error(t, writeHook(path, "replacement"))
	require.NoFileExists(t, path)
}

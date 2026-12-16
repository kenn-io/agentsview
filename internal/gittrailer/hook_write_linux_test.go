package gittrailer

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestUpgradeHookFailedWritePreservesLegacy(t *testing.T) {
	if path := os.Getenv("AGENTSVIEW_TEST_HOOK_WRITE"); path != "" {
		require.NoError(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{}))
		require.Error(t, writeHook(path, "replacement"))
		return
	}
	path := filepath.Join(t.TempDir(), "commit-msg")
	require.NoError(t, os.WriteFile(path, []byte(legacyHookScript), 0o755))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUpgradeHookFailedWritePreservesLegacy$")
	cmd.Env = append(os.Environ(), "AGENTSVIEW_TEST_HOOK_WRITE="+path)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, legacyHookScript, string(data))
}

func TestUpgradeHookFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	path := filepath.Join(dir, "commit-msg")
	require.NoError(t, os.WriteFile(target, []byte(legacyHookScript), 0o600))
	require.NoError(t, os.Symlink("target", path))
	require.NoError(t, writeHook(path, "replacement"))
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	info, err = os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "replacement", string(data))
}

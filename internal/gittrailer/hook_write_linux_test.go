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

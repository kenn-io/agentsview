//go:build !windows

package exportcmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
)

func TestReadOnlyStartupProbePreservesDirectoryPermissions(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	for _, held := range []bool{false, true} {
		if held {
			runtimetest.HoldExternalDaemonStartLock(t, dir)
		}
		require.NoError(t, os.Chmod(dir, 0o750))
		assert.Equal(t, held, runtimestate.IsExternalDaemonStartingReadOnly(t.Context(), dir))
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
	}
}

func TestConversationExportPreservesDaemonState(t *testing.T) {
	dir, _ := clitest.StaleExportArchive(t)
	clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dir))
	path := runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord("127.0.0.1", 1, clitest.WithRuntimePID(clitest.DeadPID(t))))
	require.NoError(t, os.Chmod(dir, 0o750))

	_, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.ErrorContains(t, err, "daemon restart")
	assert.FileExists(t, path)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
}

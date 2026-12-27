//go:build !windows

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadOnlyStartupProbePreservesDirectoryPermissions(t *testing.T) {
	dir := runtimeTestDir(t)
	for _, held := range []bool{false, true} {
		if held {
			holdExternalDaemonStartLock(t, dir)
		}
		require.NoError(t, os.Chmod(dir, 0o750))
		assert.Equal(t, held, isExternalDaemonStartingReadOnly(t.Context(), dir))
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
	}
}

func TestConversationExportPreservesDaemonState(t *testing.T) {
	dir, _ := staleExportArchive(t)
	startExternalLockHolderForHardKill(t, daemonOwnerLockPath(dir))
	path := writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord("127.0.0.1", 1, withRuntimePID(deadPID(t))))
	require.NoError(t, os.Chmod(dir, 0o750))

	_, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.ErrorContains(t, err, "daemon restart")
	assert.FileExists(t, path)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
}

//go:build !windows

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaleExportPreservesDirectoryPermissions(t *testing.T) {
	dataDir, _ := staleExportArchive(t)
	for _, starting := range []bool{false, true} {
		if starting {
			holdExternalDaemonStartLock(t, dataDir)
		}
		for _, args := range staleArchiveExportCommands {
			require.NoError(t, os.Chmod(dataDir, 0o750))
			_, _, err := executeExportSessionsCommand(newRootCommand(), args...)
			require.Error(t, err, args)
			info, err := os.Stat(dataDir)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o750), info.Mode().Perm(), args)
		}
	}
}

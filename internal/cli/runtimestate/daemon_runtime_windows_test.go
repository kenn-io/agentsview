//go:build windows

package runtimestate_test

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

func TestDaemonRuntimeFindsLegacyWindowsStartLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.lock")
	assert.False(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir))
	assert.NoFileExists(t, path)

	stdin := clitest.StartExternalDaemonStartLockHelper(t, path)
	assert.True(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir))

	require.NoError(t, stdin.Close())
	require.Eventually(t, func() bool {
		return !runtimestate.IsExternalDaemonStarting(t.Context(), dir)
	}, 5*time.Second, 10*time.Millisecond, "legacy daemon start lock should be released")
	assert.FileExists(t, path)

	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o700))
	assert.False(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir), "an unopenable lock is not a starting daemon")
	assert.DirExists(t, path)
}

func TestDaemonRuntimeMakesNewDataDirPrivate(t *testing.T) {
	dir := t.TempDir()
	require.Error(t, safefileio.ValidatePrivateDir(dir), "temp dirs inherit their parent's DACL")

	runtimestate.IsDaemonActive(t.Context(), dir)
	assert.NoError(t, safefileio.ValidatePrivateDir(dir))
}

func TestDaemonRuntimePreservesArchiveChangeTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Earlier versions already made the data dir private.
	require.NoError(t, safefileio.EnsurePrivateDir(dir))
	legacyLock := filepath.Join(dir, "daemon.lock")
	require.NoError(t, os.WriteFile(legacyLock, nil, 0o600))
	// An upgraded data directory can contain a record from a crashed daemon.
	rec := daemon.NewRuntimeRecord(runtimestate.DaemonService, "test", daemon.Endpoint{
		Network: daemon.NetworkTCP, Address: "127.0.0.1:1",
	})
	rec.PID = clitest.DeadPID(t)
	legacyPath := filepath.Join(dir, fmt.Sprintf("daemon.%d.json", rec.PID))
	body, err := json.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(legacyPath, body, 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o700))
	paths := []string{
		filepath.Join(dir, "sentinel"),
		filepath.Join(dir, "assets", "sentinel"),
	}
	before := make([]int64, len(paths))
	for i, path := range paths {
		require.NoError(t, os.WriteFile(path, []byte("archive content"), 0o600))
		before[i] = testutil.FileChangeTime(t, path)
	}
	runtimestate.IsDaemonActive(t.Context(), dir)
	runtimestate.FindDaemonRuntime(t.Context(), dir)
	runtimestate.IsDaemonStarting(t.Context(), dir)
	_, err = runtimestate.WriteDaemonRuntime(dir, "127.0.0.1", 1, "test", false)
	require.NoError(t, err)
	runtimestate.RemoveDaemonRuntime(dir)
	for i, path := range paths {
		assert.Equal(t, before[i], testutil.FileChangeTime(t, path), "%s ChangeTime changed", path)
	}
}

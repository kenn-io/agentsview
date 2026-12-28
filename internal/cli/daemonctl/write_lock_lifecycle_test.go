package daemonctl_test

import (
	"os"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
)

func holdBackgroundLaunchLockForTest(t *testing.T, dataDir string) *flock.Flock {
	t.Helper()
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	launchLock, ok := daemonctl.AcquireBackgroundLaunchLock(dataDir)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, launchLock.Unlock()) })
	return launchLock
}

func TestOpenWriteDBRefusesSecondOwner(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)

	runtimetest.HoldWriteOwnerLock(t, dataDir)

	daemontest.AssertOpenWriteDBRefused(t, cfg, runtimestate.WriteOwnerLockPath(dataDir))
}

func TestOpenWriteDBReleasesOwnerAfterClose(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)

	database, lock := daemontest.RequireOpenWriteDB(t, cfg)
	daemonctl.CloseWriteDB(database, lock)

	next := runtimetest.AcquireWriteOwnerLock(t, dataDir)
	require.NoError(t, next.Close())
}

func TestOpenWriteDBRefusesLiveWritableRuntime(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	_, err := runtimestate.WriteDaemonRuntime(dataDir, "127.0.0.1", 9, "test", false)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dataDir) })

	daemontest.AssertOpenWriteDBRefused(t, cfg, "refusing to write directly",
		"agentsview daemon stop")
}

func TestOpenWriteDBAllowsStartupLockHeldByCurrentServe(t *testing.T) {
	t.Parallel()
	dataDir, cfg := clitest.WriteDBConfig(t)
	runtimestate.MarkDaemonStarting(t.Context(), dataDir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dataDir) })

	database, lock := daemontest.RequireOpenWriteDB(t, cfg)
	daemonctl.CloseWriteDB(database, lock)
}

func TestOpenWriteDBRefusesExternalStartupLock(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	runtimetest.HoldStartupLock(t, dataDir)

	err := daemontest.AssertOpenWriteDBRefused(t, cfg)
	assert.EqualError(t, err,
		"local daemon is starting and owns the SQLite archive; refusing to "+
			"write directly. Retry once it is ready")
}

func TestOpenWriteDBRefusesBackgroundLaunchLock(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	holdBackgroundLaunchLockForTest(t, dataDir)

	err := daemontest.AssertOpenWriteDBRefused(t, cfg)
	assert.EqualError(t, err,
		"local daemon launch is in progress and owns the SQLite archive; "+
			"refusing to write directly. Retry once it is ready")
}

func TestOpenWriteDBAllowsBackgroundChildWithLaunchLock(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	t.Setenv(runtimestate.BackgroundChildEnvVar, "1")
	holdBackgroundLaunchLockForTest(t, dataDir)

	database, lock := daemontest.RequireOpenWriteDB(t, cfg)
	daemonctl.CloseWriteDB(database, lock)
}

package main

import (
	"os"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func assertOpenWriteDBRefused(
	t *testing.T,
	cfg config.Config,
	wantSubstrings ...string,
) error {
	t.Helper()

	database, lock, err := openWriteDB(t.Context(), cfg)
	require.Error(t, err)
	require.Nil(t, database)
	require.Nil(t, lock)
	clitest.AssertErrorContainsAll(t, err, wantSubstrings...)
	return err
}

func requireOpenWriteDBForTest(
	t *testing.T,
	cfg config.Config,
) (*db.DB, *runtimestate.WriteOwnerLock) {
	t.Helper()

	database, lock, err := openWriteDB(t.Context(), cfg)
	require.NoError(t, err)
	require.NotNil(t, database)
	require.NotNil(t, lock)
	return database, lock
}

func holdBackgroundLaunchLockForTest(t *testing.T, dataDir string) *flock.Flock {
	t.Helper()
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	launchLock, ok := acquireBackgroundLaunchLock(dataDir)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, launchLock.Unlock()) })
	return launchLock
}

func holdExternalStartupLockForTest(t *testing.T, dataDir string) *flock.Flock {
	t.Helper()

	lockPath, err := runtimestate.RuntimeStore(dataDir).LockPath()
	require.NoError(t, err)
	startLock := flock.New(lockPath)
	locked, err := startLock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { require.NoError(t, startLock.Unlock()) })
	return startLock
}

func TestOpenWriteDBRefusesSecondOwner(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)

	runtimetest.HoldWriteOwnerLock(t, dataDir)

	assertOpenWriteDBRefused(t, cfg, runtimestate.WriteOwnerLockPath(dataDir))
}

func TestOpenWriteDBReleasesOwnerAfterClose(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)

	database, lock := requireOpenWriteDBForTest(t, cfg)
	closeWriteDB(database, lock)

	next := runtimetest.AcquireWriteOwnerLock(t, dataDir)
	require.NoError(t, next.Close())
}

func TestOpenWriteDBRefusesLiveWritableRuntime(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	_, err := runtimestate.WriteDaemonRuntime(dataDir, "127.0.0.1", 9, "test", false)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dataDir) })

	assertOpenWriteDBRefused(t, cfg, "refusing to write directly",
		"agentsview daemon stop")
}

func TestOpenWriteDBAllowsStartupLockHeldByCurrentServe(t *testing.T) {
	t.Parallel()
	dataDir, cfg := clitest.WriteDBConfig(t)
	runtimestate.MarkDaemonStarting(t.Context(), dataDir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dataDir) })

	database, lock := requireOpenWriteDBForTest(t, cfg)
	closeWriteDB(database, lock)
}

func TestOpenWriteDBRefusesExternalStartupLock(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	holdExternalStartupLockForTest(t, dataDir)

	err := assertOpenWriteDBRefused(t, cfg)
	assert.EqualError(t, err,
		"local daemon is starting and owns the SQLite archive; refusing to "+
			"write directly. Retry once it is ready")
}

func TestOpenWriteDBRefusesBackgroundLaunchLock(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	holdBackgroundLaunchLockForTest(t, dataDir)

	err := assertOpenWriteDBRefused(t, cfg)
	assert.EqualError(t, err,
		"local daemon launch is in progress and owns the SQLite archive; "+
			"refusing to write directly. Retry once it is ready")
}

func TestOpenWriteDBAllowsBackgroundChildWithLaunchLock(t *testing.T) {
	dataDir, cfg := clitest.WriteDBConfig(t)
	t.Setenv(runtimestate.BackgroundChildEnvVar, "1")
	holdBackgroundLaunchLockForTest(t, dataDir)

	database, lock := requireOpenWriteDBForTest(t, cfg)
	closeWriteDB(database, lock)
}

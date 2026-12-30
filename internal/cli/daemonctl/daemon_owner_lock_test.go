package daemonctl_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/daemon"
)

func TestWriteDaemonRuntimeStampsOwnerLockOnlyForOwnedWritableDaemon(t *testing.T) {
	tests := []struct {
		name      string
		holdLock  bool
		readOnly  bool
		wantStamp bool
	}{
		{
			name:      "writable with owner lock held stamps owner_lock",
			holdLock:  true,
			readOnly:  false,
			wantStamp: true,
		},
		{
			name:      "writable without owner lock omits owner_lock",
			holdLock:  false,
			readOnly:  false,
			wantStamp: false,
		},
		{
			name:      "read-only never stamps owner_lock even when held",
			holdLock:  true,
			readOnly:  true,
			wantStamp: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			if tt.holdLock {
				release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
				require.NoError(t, err)
				require.True(t, acquired)
				t.Cleanup(release)
			}

			path, err := runtimestate.WriteDaemonRuntime(dir, "127.0.0.1", 8080, "test", tt.readOnly)
			require.NoError(t, err)
			t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dir) })

			rec := clitest.ReadRuntimeRecord(t, path)
			assert.Equal(t, tt.wantStamp, runtimestate.RuntimeRecordHasOwnerLock(rec))
			if tt.wantStamp {
				assert.Equal(t, "true", rec.Metadata[runtimestate.RuntimeOwnerLock])
			} else {
				_, exists := rec.Metadata[runtimestate.RuntimeOwnerLock]
				assert.False(t, exists)
			}
		})
	}
}

func TestForeignRecordWithoutOwnerLockOrMissingLockFileFailsClosed(t *testing.T) {
	t.Run("legacy record without owner_lock stays protected when owner lock is free", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()
		require.FileExists(t, runtimestate.DaemonOwnerLockPath(dir))

		rec := runtimetest.DaemonRuntimeRecord("127.0.0.1", 1, clitest.WithRuntimePID(os.Getpid()))
		rec.ProcessIdentityV2 = "future-v1:unavailable"
		path := runtimetest.WriteRuntimeRecordFixture(t, dir, rec)

		assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
		writers, err := runtimestate.WritableDaemonRecords(t.Context(), dir, "")
		require.NoError(t, err)
		assert.Len(t, writers, 1)
		daemontest.AssertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")
		assert.FileExists(t, path)
	})

	t.Run("owner_lock record fails closed when daemon.lock.owner file is missing", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		_, path := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid())
		require.NoFileExists(t, runtimestate.DaemonOwnerLockPath(dir))

		assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
		daemontest.AssertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")
		assert.FileExists(t, path)
		assert.NoFileExists(t, runtimestate.DaemonOwnerLockPath(dir),
			"probing a missing owner lock must not create a fresh lock inode")
	})

	t.Run("read-only record is never reclaimed by daemon.lock.owner", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		_, path := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid(), runtimetest.WithRuntimeReadOnly(true))

		assert.True(t, runtimestate.HasLiveDaemonRuntime(t.Context(), dir))
		assert.Len(t, runtimestate.LiveDaemonRecords(t.Context(), dir), 1)
		assert.FileExists(t, path)
	})

	t.Run("locally confirmed record is never reclaimed even when owner lock is free", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		rec := runtimetest.DaemonRuntimeRecord(
			"127.0.0.1", 1,
			clitest.WithRuntimePID(os.Getpid()),
			clitest.WithRuntimeMetadata(runtimestate.RuntimeOwnerLock, "true"),
		)
		identity, ok := daemon.ReadProcessIdentity(os.Getpid())
		require.True(t, ok)
		rec.ProcessIdentityV2 = identity
		path := runtimetest.WriteRuntimeRecordFixture(t, dir, rec)
		require.Equal(t, runtimestate.ProcessCreateTimeMatch, runtimestate.RuntimeRecordIdentityState(rec))

		assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
		assert.FileExists(t, path)
	})
}

func TestStartupWithMissingOwnerLockRejectsUnresolvedRecordWithoutCreatingLock(t *testing.T) {
	assertMissingLockRejected := func(t *testing.T, dir string, cfg config.Config, lockPath, recordPath string) {
		t.Helper()
		require.NoFileExists(t, lockPath)

		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		assert.False(t, acquired)
		assert.Nil(t, release)
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)

		_, err = daemonctl.AcquireServeDaemonOwnerLock(t.Context(), cfg)
		require.ErrorContains(t, err, "local daemon owns the SQLite archive")
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)

		daemontest.AssertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)

		deps := daemonctl.DefaultDaemonCommandDeps()
		deps.ResolveDataDir = func() (string, error) { return dir, nil }
		deps.LoadConfig = func() (config.Config, error) { return cfg, nil }
		var stopOut bytes.Buffer
		err = daemonctl.RunDaemonStop(t.Context(), &stopOut, deps)
		require.ErrorContains(t, err, "cannot confirm every writable agentsview daemon")
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)
	}

	t.Run("missing owner lock file with unresolved record blocks sibling startup", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		lockPath := runtimestate.DaemonOwnerLockPath(dir)
		_, recordPath := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		assertMissingLockRejected(t, dir, cfg, lockPath, recordPath)
	})

	t.Run("unlinked owner lock file while live daemon runs blocks sibling startup", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows refuses unlinking an open lock file")
		}
		dir := runtimetest.RuntimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		lockPath := runtimestate.DaemonOwnerLockPath(dir)
		_ = clitest.StartExternalLockHolderForHardKill(t, lockPath)
		_, recordPath := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		// Deleting daemon.lock.owner while the holder still runs unlinks the
		// original inode; a sibling starting up must not create a fresh inode
		// and use it to delete the unresolved runtime record.
		require.NoError(t, os.Remove(lockPath))
		assertMissingLockRejected(t, dir, cfg, lockPath, recordPath)
	})

	t.Run("freshly created owner lock does not authorize reclaiming an unresolved record", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		lockPath := runtimestate.DaemonOwnerLockPath(dir)
		require.NoFileExists(t, lockPath)

		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		defer release()

		rec, recordPath := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		reclaimed, err := runtimestate.ReclaimStaleOwnerLockedRecord(runtimestate.RuntimeStore(dir), rec, true)
		require.NoError(t, err)
		assert.False(t, reclaimed)
		assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
		assert.FileExists(t, recordPath)
	})

	t.Run("clean first startup creates owner lock when no unresolved records exist", func(t *testing.T) {
		dir, cfg := clitest.WriteDBConfig(t)
		lockPath := runtimestate.DaemonOwnerLockPath(dir)
		require.NoFileExists(t, lockPath)

		release, err := daemonctl.AcquireServeDaemonOwnerLock(t.Context(), cfg)
		require.NoError(t, err)
		defer release()
		assert.FileExists(t, lockPath)

		database, writeLock := daemontest.RequireOpenWriteDB(t, cfg)
		daemonctl.CloseWriteDB(database, writeLock)
	})
}

func TestReclaimStaleOwnerLockedRecordChecksFileUnderLock(t *testing.T) {
	t.Run("replaces with non-owner-locked record before lock acquire", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		staleRec, path := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		// Simulate an older binary overwriting daemon.<pid>.json without
		// owner_lock before reclaim acquires daemon.lock.owner.
		replacement := runtimetest.DaemonRuntimeRecord("127.0.0.1", 2, clitest.WithRuntimePID(os.Getpid()))
		replacement.ProcessIdentityV2 = "future-v1:older"
		runtimetest.WriteRuntimeRecordFixture(t, dir, replacement)

		reclaimed, err := runtimestate.ReclaimStaleOwnerLockedRecord(runtimestate.RuntimeStore(dir), staleRec, true)
		require.NoError(t, err)
		assert.False(t, reclaimed)
		assert.FileExists(t, path)
		assert.Equal(t, replacement.ProcessIdentityV2, clitest.ReadRuntimeRecord(t, path).ProcessIdentityV2)
	})

	t.Run("replaces with different identity before lock acquire", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		staleRec, path := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		replacement := runtimetest.DaemonRuntimeRecord(
			"127.0.0.1", 2,
			clitest.WithRuntimePID(os.Getpid()),
			clitest.WithRuntimeMetadata(runtimestate.RuntimeOwnerLock, "true"),
		)
		replacement.ProcessIdentityV2 = "future-v1:newer"
		runtimetest.WriteRuntimeRecordFixture(t, dir, replacement)

		reclaimed, err := runtimestate.ReclaimStaleOwnerLockedRecord(runtimestate.RuntimeStore(dir), staleRec, true)
		require.NoError(t, err)
		assert.False(t, reclaimed)
		assert.FileExists(t, path)
		assert.Equal(t, replacement.ProcessIdentityV2, clitest.ReadRuntimeRecord(t, path).ProcessIdentityV2)
	})

	t.Run("already deleted record reports reclaimed", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		release, acquired, err := runtimestate.TryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		staleRec, path := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dir, os.Getpid())
		require.NoError(t, os.Remove(path))

		reclaimed, err := runtimestate.ReclaimStaleOwnerLockedRecord(runtimestate.RuntimeStore(dir), staleRec, true)
		require.NoError(t, err)
		assert.True(t, reclaimed)
	})
}

func TestFinishServeWriteOwnershipKeepsOwnerLockOnCloseFailureAndOrdersCleanup(t *testing.T) {
	restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
	defer restore()

	dir, cfg := clitest.WriteDBConfig(t)
	releaseOwner, err := daemonctl.AcquireServeDaemonOwnerLock(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(releaseOwner)

	database, writeLock := daemontest.RequireOpenWriteDB(t, cfg)
	recordPath, err := runtimestate.WriteDaemonRuntime(dir, "127.0.0.1", 9, "test", false)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dir) })
	require.True(t, runtimestate.RuntimeRecordHasOwnerLock(clitest.ReadRuntimeRecord(t, recordPath)))

	rows, err := database.Reader().Query(t.Context(), "SELECT 1")
	require.NoError(t, err, "pin a reader connection so database.Close fails to drain")
	defer rows.Close()

	releasedCalled := false
	daemonctl.FinishServeWriteOwnership(database, writeLock, dir, func() {
		releasedCalled = true
		releaseOwner()
	})
	assert.False(t, releasedCalled, "failed database close must not release daemon.lock.owner")
	assert.True(t, runtimestate.OwnsDaemonOwnerLock(dir))
	runtimetest.AssertWriteOwnerLockHeld(t, dir, "failed database close must keep db.write.lock")
	assert.FileExists(t, recordPath, "failed database close must keep runtime record")

	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())

	recordRemovedBeforeOwnerRelease := false
	daemonctl.FinishServeWriteOwnership(database, writeLock, dir, func() {
		_, statErr := os.Stat(recordPath)
		recordRemovedBeforeOwnerRelease = os.IsNotExist(statErr)
		releaseOwner()
	})
	assert.True(t, recordRemovedBeforeOwnerRelease,
		"RemoveDaemonRuntime must finish before daemon.lock.owner is released")
	assert.False(t, runtimestate.OwnsDaemonOwnerLock(dir))
	assert.NoFileExists(t, recordPath)
	runtimetest.RequireWriteOwnerLockReleased(t, dir, "successful close releases db.write.lock")
}

func TestWaitForStoppedDaemonWriterWaitsForDaemonOwnerLock(t *testing.T) {
	t.Run("missing owner lock does not block or create file", func(t *testing.T) {
		dir, cfg := clitest.WriteDBConfig(t)
		require.NoError(t, runtimestate.WaitForStoppedDaemonWriter(t.Context(), cfg))
		assert.NoFileExists(t, runtimestate.DaemonOwnerLockPath(dir))
	})

	t.Run("waits until external owner lock is released", func(t *testing.T) {
		dir, cfg := clitest.WriteDBConfig(t)
		killHolder := clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dir))

		done := make(chan error, 1)
		go func() {
			done <- runtimestate.WaitForStoppedDaemonWriter(t.Context(), cfg)
		}()

		select {
		case err := <-done:
			require.FailNow(t, "wait returned while daemon.lock.owner was still held", "err=%v", err)
		case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; held daemon.lock.owner must keep waitForStoppedDaemonWriter blocked
		}

		killHolder()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "waitForStoppedDaemonWriter did not return after daemon.lock.owner release")
		}
	})

	t.Run("canceled context reports daemon owner lock", func(t *testing.T) {
		dir, cfg := clitest.WriteDBConfig(t)
		_ = clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dir))

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond) //nolint:kennlint // deadlinetest: deadline expiration is the expected result while daemon.lock.owner stays held
		defer cancel()
		err := runtimestate.WaitForStoppedDaemonWriter(ctx, cfg)
		require.ErrorContains(t, err, "daemon owner lock")
	})
}

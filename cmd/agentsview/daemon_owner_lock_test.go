package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/daemon"
)

func startExternalLockHolderForHardKill(t *testing.T, lockPath string) func() {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))

	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestHoldExternalDaemonStartLockHelperProcess$",
	)
	cmd.Env = append(
		os.Environ(),
		"AGENTSVIEW_TEST_REAL_CLI=",
		"AGENTSVIEW_HOLD_EXTERNAL_START_LOCK_HELPER=1",
		"AGENTSVIEW_HOLD_EXTERNAL_START_LOCK_PATH="+lockPath,
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var killOnce sync.Once
	killAndWait := func() {
		killOnce.Do(func() {
			_ = cmd.Process.Kill()
			_ = stdin.Close()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "external lock holder did not exit after kill")
			}
		})
	}
	t.Cleanup(killAndWait)

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		killAndWait()
		require.NoError(t, err)
	}
	if strings.TrimSpace(line) != "ready" {
		killAndWait()
		require.Equal(t, "ready", strings.TrimSpace(line))
	}
	return killAndWait
}

func writeUnjudgedOwnerLockedRecord(
	t *testing.T,
	dir string,
	pid int,
	opts ...runtimeRecordOption,
) (daemon.RuntimeRecord, string) {
	t.Helper()
	allOpts := append([]runtimeRecordOption{
		withRuntimePID(pid),
		withRuntimeMetadata(runtimeOwnerLock, "true"),
	}, opts...)
	rec := daemonRuntimeRecord("127.0.0.1", 1, allOpts...)
	// Unjudged process identity mirrors a same-boot foreign Linux PID namespace
	// when the caller is also in a nested namespace (container restart).
	rec.ProcessIdentityV2 = "future-v1:unavailable"
	path := writeRuntimeRecordFixture(t, dir, rec)
	rec.SourcePath = path
	return rec, path
}

func TestWriteDaemonRuntimeStampsOwnerLockOnlyForOwnedWritableDaemon(t *testing.T) {
	t.Parallel()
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
			dir := runtimeTestDir(t)
			if tt.holdLock {
				release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
				require.NoError(t, err)
				require.True(t, acquired)
				t.Cleanup(release)
			}

			path, err := WriteDaemonRuntime(dir, "127.0.0.1", 8080, "test", tt.readOnly)
			require.NoError(t, err)
			t.Cleanup(func() { RemoveDaemonRuntime(dir) })

			rec := readRuntimeRecord(t, path)
			assert.Equal(t, tt.wantStamp, runtimeRecordHasOwnerLock(rec))
			if tt.wantStamp {
				assert.Equal(t, "true", rec.Metadata[runtimeOwnerLock])
			} else {
				_, exists := rec.Metadata[runtimeOwnerLock]
				assert.False(t, exists)
			}
		})
	}
}

func TestForeignOwnerLockedRecordPreservedWhileHeldAndReclaimedAfterHardKill(t *testing.T) {
	// While an external process holds daemon.lock.owner, even with db.write.lock
	// free (sync-worker handoff window) and a PID colliding with os.Getpid()
	// (container PID 1), every discovery and lifecycle path must preserve the
	// record and refuse a second writer or stop signal.
	t.Run("held owner lock preserves cross-namespace record even with write lock free", func(t *testing.T) {
		dir := runtimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		_ = startExternalLockHolderForHardKill(t, daemonOwnerLockPath(dir))
		_, path := writeUnjudgedOwnerLockedRecord(
			t, dir, os.Getpid(),
			withRuntimeMetadata(runtimeNoSync, "true"),
		)

		assert.True(t, hasLiveWritableDaemonRuntime(t.Context(), dir))
		assert.True(t, hasLiveDaemonRuntime(t.Context(), dir))
		assert.True(t, IsLocalDaemonActive(t.Context(), dir))
		assert.Len(t, liveDaemonRecords(t.Context(), dir), 1)
		assert.Equal(t, apiclient.NotCollectingWarning, exportCollectionWarning(t.Context(), cfg))

		writers, err := writableDaemonRecords(t.Context(), dir, "")
		require.NoError(t, err)
		assert.Len(t, writers, 1)

		statusRecs, err := daemonStatusRecords(t.Context(), dir, "")
		require.NoError(t, err)
		assert.Len(t, statusRecs, 1)

		assertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")

		_, err = acquireServeDaemonOwnerLock(t.Context(), cfg)
		require.ErrorContains(t, err, "local daemon owns the SQLite archive")

		deps := defaultDaemonCommandDeps()
		deps.resolveDataDir = func() (string, error) { return dir, nil }
		deps.loadConfig = func() (config.Config, error) { return cfg, nil }
		var stopOut bytes.Buffer
		err = runDaemonStop(t.Context(), &stopOut, deps)
		require.ErrorContains(t, err, "cannot confirm every writable agentsview daemon")
		assert.FileExists(t, path)
	})

	// After the external owner is hard-killed (SIGKILL / TerminateProcess), the
	// kernel releases daemon.lock.owner while leaving the lock file and stale
	// runtime record on disk. Every recovery path must recognize the record as
	// stale and allow the server or CLI to proceed.
	recoveryCases := []struct {
		name string
		run  func(t *testing.T, dir string, cfg config.Config, recordPath string)
	}{
		{
			name: "serve owner lock and openWriteDB reclaim stale record",
			run: func(t *testing.T, dir string, cfg config.Config, recordPath string) {
				t.Helper()
				release, err := acquireServeDaemonOwnerLock(t.Context(), cfg)
				require.NoError(t, err)
				defer release()

				database, writeLock := requireOpenWriteDBForTest(t, cfg)
				closeWriteDB(database, writeLock)
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "daemon stop clears stale record",
			run: func(t *testing.T, dir string, cfg config.Config, recordPath string) {
				t.Helper()
				deps := defaultDaemonCommandDeps()
				deps.resolveDataDir = func() (string, error) { return dir, nil }
				deps.loadConfig = func() (config.Config, error) { return cfg, nil }
				var out bytes.Buffer
				require.NoError(t, runDaemonStop(t.Context(), &out, deps))
				assert.Contains(t, out.String(), "not running")
				assert.NoFileExists(t, recordPath)

				database, writeLock := requireOpenWriteDBForTest(t, cfg)
				closeWriteDB(database, writeLock)
			},
		},
		{
			name: "daemon status clears stale record",
			run: func(t *testing.T, dir string, cfg config.Config, recordPath string) {
				t.Helper()
				deps := defaultDaemonCommandDeps()
				deps.loadReadOnlyConfig = func() (config.Config, error) { return cfg, nil }
				var out bytes.Buffer
				require.NoError(t, runDaemonStatus(t.Context(), &out, deps))
				assert.Contains(t, out.String(), "No agentsview daemon is running.")
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "FindDaemonRuntime clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.Nil(t, FindDaemonRuntime(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "FindIncompatibleDaemonRuntime clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				rt, err := FindIncompatibleDaemonRuntime(t.Context(), dir)
				require.NoError(t, err)
				assert.Nil(t, rt)
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "liveDaemonRecords clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.Empty(t, liveDaemonRecords(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "IsLocalDaemonActive clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.False(t, IsLocalDaemonActive(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "IsDaemonActive clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.False(t, IsDaemonActive(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "read-only export collection warning ignores stale record without deleting it",
			run: func(t *testing.T, _ string, cfg config.Config, recordPath string) {
				t.Helper()
				assert.Empty(t, exportCollectionWarning(t.Context(), cfg))
				assert.FileExists(t, recordPath)
			},
		},
	}

	for _, tc := range recoveryCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := runtimeTestDir(t)
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
			killHolder := startExternalLockHolderForHardKill(t, daemonOwnerLockPath(dir))
			_, path := writeUnjudgedOwnerLockedRecord(
				t, dir, os.Getpid(),
				withRuntimeMetadata(runtimeNoSync, "true"),
			)

			killHolder()
			require.FileExists(t, daemonOwnerLockPath(dir))
			require.FileExists(t, path)

			tc.run(t, dir, cfg, path)
		})
	}
}

func TestForeignRecordWithoutOwnerLockOrMissingLockFileFailsClosed(t *testing.T) {
	t.Run("legacy record without owner_lock stays protected when owner lock is free", func(t *testing.T) {
		dir := runtimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()
		require.FileExists(t, daemonOwnerLockPath(dir))

		rec := daemonRuntimeRecord("127.0.0.1", 1, withRuntimePID(os.Getpid()))
		rec.ProcessIdentityV2 = "future-v1:unavailable"
		path := writeRuntimeRecordFixture(t, dir, rec)

		assert.True(t, hasLiveWritableDaemonRuntime(t.Context(), dir))
		writers, err := writableDaemonRecords(t.Context(), dir, "")
		require.NoError(t, err)
		assert.Len(t, writers, 1)
		assertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")
		assert.FileExists(t, path)
	})

	t.Run("owner_lock record fails closed when daemon.lock.owner file is missing", func(t *testing.T) {
		dir := runtimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		_, path := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid())
		require.NoFileExists(t, daemonOwnerLockPath(dir))

		assert.True(t, hasLiveWritableDaemonRuntime(t.Context(), dir))
		assertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")
		assert.FileExists(t, path)
		assert.NoFileExists(t, daemonOwnerLockPath(dir),
			"probing a missing owner lock must not create a fresh lock inode")
	})

	t.Run("read-only record is never reclaimed by daemon.lock.owner", func(t *testing.T) {
		dir := runtimeTestDir(t)
		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		_, path := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid(), withRuntimeReadOnly(true))

		assert.True(t, hasLiveDaemonRuntime(t.Context(), dir))
		assert.Len(t, liveDaemonRecords(t.Context(), dir), 1)
		assert.FileExists(t, path)
	})

	t.Run("locally confirmed record is never reclaimed even when owner lock is free", func(t *testing.T) {
		dir := runtimeTestDir(t)
		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		rec := daemonRuntimeRecord(
			"127.0.0.1", 1,
			withRuntimePID(os.Getpid()),
			withRuntimeMetadata(runtimeOwnerLock, "true"),
		)
		identity, ok := daemon.ReadProcessIdentity(os.Getpid())
		require.True(t, ok)
		rec.ProcessIdentityV2 = identity
		path := writeRuntimeRecordFixture(t, dir, rec)
		require.Equal(t, processCreateTimeMatch, runtimeRecordIdentityState(rec))

		assert.True(t, hasLiveWritableDaemonRuntime(t.Context(), dir))
		assert.FileExists(t, path)
	})
}

func TestStartupWithMissingOwnerLockRejectsUnresolvedRecordWithoutCreatingLock(t *testing.T) {
	assertMissingLockRejected := func(t *testing.T, dir string, cfg config.Config, lockPath, recordPath string) {
		t.Helper()
		require.NoFileExists(t, lockPath)

		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		assert.False(t, acquired)
		assert.Nil(t, release)
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)

		_, err = acquireServeDaemonOwnerLock(t.Context(), cfg)
		require.ErrorContains(t, err, "local daemon owns the SQLite archive")
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)

		assertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)

		deps := defaultDaemonCommandDeps()
		deps.resolveDataDir = func() (string, error) { return dir, nil }
		deps.loadConfig = func() (config.Config, error) { return cfg, nil }
		var stopOut bytes.Buffer
		err = runDaemonStop(t.Context(), &stopOut, deps)
		require.ErrorContains(t, err, "cannot confirm every writable agentsview daemon")
		assert.NoFileExists(t, lockPath)
		assert.FileExists(t, recordPath)
	}

	t.Run("missing owner lock file with unresolved record blocks sibling startup", func(t *testing.T) {
		dir := runtimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		lockPath := daemonOwnerLockPath(dir)
		_, recordPath := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		assertMissingLockRejected(t, dir, cfg, lockPath, recordPath)
	})

	t.Run("unlinked owner lock file while live daemon runs blocks sibling startup", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows refuses unlinking an open lock file")
		}
		dir := runtimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		lockPath := daemonOwnerLockPath(dir)
		_ = startExternalLockHolderForHardKill(t, lockPath)
		_, recordPath := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		// Deleting daemon.lock.owner while the holder still runs unlinks the
		// original inode; a sibling starting up must not create a fresh inode
		// and use it to delete the unresolved runtime record.
		require.NoError(t, os.Remove(lockPath))
		assertMissingLockRejected(t, dir, cfg, lockPath, recordPath)
	})

	t.Run("freshly created owner lock does not authorize reclaiming an unresolved record", func(t *testing.T) {
		dir := runtimeTestDir(t)
		lockPath := daemonOwnerLockPath(dir)
		require.NoFileExists(t, lockPath)

		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		defer release()

		rec, recordPath := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		reclaimed, err := reclaimStaleOwnerLockedRecord(runtimeStore(dir), rec, true)
		require.NoError(t, err)
		assert.False(t, reclaimed)
		assert.True(t, hasLiveWritableDaemonRuntime(t.Context(), dir))
		assert.FileExists(t, recordPath)
	})

	t.Run("clean first startup creates owner lock when no unresolved records exist", func(t *testing.T) {
		dir, cfg := writeDBConfigForTest(t)
		lockPath := daemonOwnerLockPath(dir)
		require.NoFileExists(t, lockPath)

		release, err := acquireServeDaemonOwnerLock(t.Context(), cfg)
		require.NoError(t, err)
		defer release()
		assert.FileExists(t, lockPath)

		database, writeLock := requireOpenWriteDBForTest(t, cfg)
		closeWriteDB(database, writeLock)
	})
}

func TestReclaimStaleOwnerLockedRecordChecksFileUnderLock(t *testing.T) {
	t.Run("replaces with non-owner-locked record before lock acquire", func(t *testing.T) {
		dir := runtimeTestDir(t)
		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		staleRec, path := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		// Simulate an older binary overwriting daemon.<pid>.json without
		// owner_lock before reclaim acquires daemon.lock.owner.
		replacement := daemonRuntimeRecord("127.0.0.1", 2, withRuntimePID(os.Getpid()))
		replacement.ProcessIdentityV2 = "future-v1:older"
		writeRuntimeRecordFixture(t, dir, replacement)

		reclaimed, err := reclaimStaleOwnerLockedRecord(runtimeStore(dir), staleRec, true)
		require.NoError(t, err)
		assert.False(t, reclaimed)
		assert.FileExists(t, path)
		assert.Equal(t, replacement.ProcessIdentityV2, readRuntimeRecord(t, path).ProcessIdentityV2)
	})

	t.Run("replaces with different identity before lock acquire", func(t *testing.T) {
		dir := runtimeTestDir(t)
		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		staleRec, path := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid())

		replacement := daemonRuntimeRecord(
			"127.0.0.1", 2,
			withRuntimePID(os.Getpid()),
			withRuntimeMetadata(runtimeOwnerLock, "true"),
		)
		replacement.ProcessIdentityV2 = "future-v1:newer"
		writeRuntimeRecordFixture(t, dir, replacement)

		reclaimed, err := reclaimStaleOwnerLockedRecord(runtimeStore(dir), staleRec, true)
		require.NoError(t, err)
		assert.False(t, reclaimed)
		assert.FileExists(t, path)
		assert.Equal(t, replacement.ProcessIdentityV2, readRuntimeRecord(t, path).ProcessIdentityV2)
	})

	t.Run("already deleted record reports reclaimed", func(t *testing.T) {
		dir := runtimeTestDir(t)
		release, acquired, err := tryAcquireDaemonOwnerLock(t.Context(), dir)
		require.NoError(t, err)
		require.True(t, acquired)
		release()

		staleRec, path := writeUnjudgedOwnerLockedRecord(t, dir, os.Getpid())
		require.NoError(t, os.Remove(path))

		reclaimed, err := reclaimStaleOwnerLockedRecord(runtimeStore(dir), staleRec, true)
		require.NoError(t, err)
		assert.True(t, reclaimed)
	})
}

func TestExternalDaemonOwnerLockWithoutRecordBlocksDirectWriteButAllowsSyncWorker(t *testing.T) {
	dir := runtimeTestDir(t)
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
	killHolder := startExternalLockHolderForHardKill(t, daemonOwnerLockPath(dir))

	assert.True(t, IsLocalDaemonActive(t.Context(), dir))
	assert.True(t, IsDaemonActive(t.Context(), dir))
	assertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")

	// A sync-worker child spawned by the daemon that holds daemon.lock.owner
	// must still be allowed to acquire db.write.lock and open the archive.
	t.Run("sync worker proceeds while daemon holds owner lock", func(t *testing.T) {
		t.Setenv(syncWorkerChildEnvVar, "1")
		database, writeLock, err := openWorkerWriteDB(t.Context(), cfg, false, nil)
		require.NoError(t, err)
		closeWriteDB(database, writeLock)
	})

	killHolder()
	assert.False(t, IsLocalDaemonActive(t.Context(), dir))
	database, writeLock := requireOpenWriteDBForTest(t, cfg)
	closeWriteDB(database, writeLock)
}

func TestFinishServeWriteOwnershipKeepsOwnerLockOnCloseFailureAndOrdersCleanup(t *testing.T) {
	restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
	defer restore()

	dir, cfg := writeDBConfigForTest(t)
	releaseOwner, err := acquireServeDaemonOwnerLock(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(releaseOwner)

	database, writeLock := requireOpenWriteDBForTest(t, cfg)
	recordPath, err := WriteDaemonRuntime(dir, "127.0.0.1", 9, "test", false)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })
	require.True(t, runtimeRecordHasOwnerLock(readRuntimeRecord(t, recordPath)))

	rows, err := database.Reader().Query(t.Context(), "SELECT 1")
	require.NoError(t, err, "pin a reader connection so database.Close fails to drain")
	defer rows.Close()

	releasedCalled := false
	finishServeWriteOwnership(database, writeLock, dir, func() {
		releasedCalled = true
		releaseOwner()
	})
	assert.False(t, releasedCalled, "failed database close must not release daemon.lock.owner")
	assert.True(t, ownsDaemonOwnerLock(dir))
	assertWriteOwnerLockHeld(t, dir, "failed database close must keep db.write.lock")
	assert.FileExists(t, recordPath, "failed database close must keep runtime record")

	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())

	recordRemovedBeforeOwnerRelease := false
	finishServeWriteOwnership(database, writeLock, dir, func() {
		_, statErr := os.Stat(recordPath)
		recordRemovedBeforeOwnerRelease = os.IsNotExist(statErr)
		releaseOwner()
	})
	assert.True(t, recordRemovedBeforeOwnerRelease,
		"RemoveDaemonRuntime must finish before daemon.lock.owner is released")
	assert.False(t, ownsDaemonOwnerLock(dir))
	assert.NoFileExists(t, recordPath)
	requireWriteOwnerLockReleased(t, dir, "successful close releases db.write.lock")
}

func TestWaitForStoppedDaemonWriterWaitsForDaemonOwnerLock(t *testing.T) {
	t.Run("missing owner lock does not block or create file", func(t *testing.T) {
		dir, cfg := writeDBConfigForTest(t)
		require.NoError(t, waitForStoppedDaemonWriter(t.Context(), cfg))
		assert.NoFileExists(t, daemonOwnerLockPath(dir))
	})

	t.Run("waits until external owner lock is released", func(t *testing.T) {
		dir, cfg := writeDBConfigForTest(t)
		killHolder := startExternalLockHolderForHardKill(t, daemonOwnerLockPath(dir))

		done := make(chan error, 1)
		go func() {
			done <- waitForStoppedDaemonWriter(t.Context(), cfg)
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
		dir, cfg := writeDBConfigForTest(t)
		_ = startExternalLockHolderForHardKill(t, daemonOwnerLockPath(dir))

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond) //nolint:kennlint // deadlinetest: deadline expiration is the expected result while daemon.lock.owner stays held
		defer cancel()
		err := waitForStoppedDaemonWriter(ctx, cfg)
		require.ErrorContains(t, err, "daemon owner lock")
	})
}

func TestServeEndToEndRecoversFromHardKilledForeignOwnerRecord(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	cfg.Host, cfg.Port, cfg.NoSync = "127.0.0.1", 0, true

	// Simulate a hard-killed container that left daemon.lock.owner unlocked and
	// a foreign-namespace runtime record for our own PID on the shared volume.
	killOld := startExternalLockHolderForHardKill(t, daemonOwnerLockPath(dataDir))
	staleRec, stalePath := writeUnjudgedOwnerLockedRecord(t, dataDir, os.Getpid())
	killOld()
	require.FileExists(t, stalePath)
	require.FileExists(t, daemonOwnerLockPath(dataDir))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfg, serveOptions{SkipInitialSync: true}, 0) }()

	// Poll the runtime file directly instead of calling Find* helpers, which
	// themselves reclaim stale records and would mask broken startup recovery.
	var (
		liveRec  daemon.RuntimeRecord
		serveErr error
		exited   bool
	)
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			serveErr = err
			exited = true
			return true
		default:
		}
		data, err := os.ReadFile(stalePath)
		if err != nil {
			return false
		}
		var rec daemon.RuntimeRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return false
		}
		if rec.PID != os.Getpid() || rec.ProcessIdentityV2 == staleRec.ProcessIdentityV2 {
			return false
		}
		rec.SourcePath = stalePath
		liveRec = rec
		return true
	}, 30*time.Second, 100*time.Millisecond, "serve should reclaim stale foreign record and publish a replacement record")
	require.False(t, exited, "serve exited before replacing stale foreign record: %v", serveErr)

	var ping runtimePing
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			serveErr = err
			exited = true
			return true
		default:
		}
		var err error
		ping, err = probeRuntime(t.Context(), liveRec, cfg.AuthToken, daemon.ProbeOptions{
			ExpectedService: daemonService,
			Timeout:         runtimeProbeTimeout(),
		})
		return err == nil && ping.PID == os.Getpid()
	}, 30*time.Second, 100*time.Millisecond, "replaced runtime record should answer readiness probe")
	require.False(t, exited, "serve exited before answering readiness probe: %v", serveErr)

	assert.Equal(t, os.Getpid(), liveRec.PID)
	assert.Equal(t, os.Getpid(), ping.PID)
	assert.NotEqual(t, staleRec.ProcessIdentityV2, liveRec.ProcessIdentityV2)
	assert.False(t, daemonRuntimeFromRecord(liveRec).ReadOnly)
	assert.True(t, runtimeRecordHasOwnerLock(liveRec))
	assert.True(t, ownsDaemonOwnerLock(dataDir))

	probe := flock.New(daemonOwnerLockPath(dataDir), flock.SetFlag(ownerLockOpenFlag()))
	locked, err := probe.TryLock()
	require.NoError(t, err)
	assert.False(t, locked, "running serve must hold OS flock on daemon.lock.owner")
	_ = probe.Close()

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "serve did not exit after context cancellation")
	}

	assert.NoFileExists(t, stalePath)
	assert.False(t, ownsDaemonOwnerLock(dataDir))

	probe = flock.New(daemonOwnerLockPath(dataDir), flock.SetFlag(ownerLockOpenFlag()))
	locked, err = probe.TryLock()
	require.NoError(t, err)
	assert.True(t, locked, "shutdown must release OS flock on daemon.lock.owner")
	require.NoError(t, probe.Close())
}

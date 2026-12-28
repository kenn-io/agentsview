package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/kit/daemon"
)

func TestForeignOwnerLockedRecordPreservedWhileHeldAndReclaimedAfterHardKill(t *testing.T) {
	// While an external process holds daemon.lock.owner, even with db.write.lock
	// free (sync-worker handoff window) and a PID colliding with os.Getpid()
	// (container PID 1), every discovery and lifecycle path must preserve the
	// record and refuse a second writer or stop signal.
	t.Run("held owner lock preserves cross-namespace record even with write lock free", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
		_ = clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dir))
		_, path := runtimetest.WriteUnjudgedOwnerLockedRecord(
			t, dir, os.Getpid(),
			clitest.WithRuntimeMetadata(runtimestate.RuntimeNoSync, "true"),
		)

		assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
		assert.True(t, runtimestate.HasLiveDaemonRuntime(t.Context(), dir))
		assert.True(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
		assert.Len(t, runtimestate.LiveDaemonRecords(t.Context(), dir), 1)
		assert.Equal(t, apiclient.NotCollectingWarning, query.ExportCollectionWarning(t.Context(), cfg))

		writers, err := runtimestate.WritableDaemonRecords(t.Context(), dir, "")
		require.NoError(t, err)
		assert.Len(t, writers, 1)

		statusRecs, err := daemonctl.DaemonStatusRecords(t.Context(), dir, "")
		require.NoError(t, err)
		assert.Len(t, statusRecs, 1)

		daemontest.AssertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")

		_, err = daemonctl.AcquireServeDaemonOwnerLock(t.Context(), cfg)
		require.ErrorContains(t, err, "local daemon owns the SQLite archive")

		deps := daemonctl.DefaultDaemonCommandDeps()
		deps.ResolveDataDir = func() (string, error) { return dir, nil }
		deps.LoadConfig = func() (config.Config, error) { return cfg, nil }
		var stopOut bytes.Buffer
		err = daemonctl.RunDaemonStop(t.Context(), &stopOut, deps)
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
				release, err := daemonctl.AcquireServeDaemonOwnerLock(t.Context(), cfg)
				require.NoError(t, err)
				defer release()

				database, writeLock := daemontest.RequireOpenWriteDB(t, cfg)
				daemonctl.CloseWriteDB(database, writeLock)
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "daemon stop clears stale record",
			run: func(t *testing.T, dir string, cfg config.Config, recordPath string) {
				t.Helper()
				deps := daemonctl.DefaultDaemonCommandDeps()
				deps.ResolveDataDir = func() (string, error) { return dir, nil }
				deps.LoadConfig = func() (config.Config, error) { return cfg, nil }
				var out bytes.Buffer
				require.NoError(t, daemonctl.RunDaemonStop(t.Context(), &out, deps))
				assert.Contains(t, out.String(), "not running")
				assert.NoFileExists(t, recordPath)

				database, writeLock := daemontest.RequireOpenWriteDB(t, cfg)
				daemonctl.CloseWriteDB(database, writeLock)
			},
		},
		{
			name: "daemon status clears stale record",
			run: func(t *testing.T, dir string, cfg config.Config, recordPath string) {
				t.Helper()
				deps := daemonctl.DefaultDaemonCommandDeps()
				deps.LoadReadOnlyConfig = func() (config.Config, error) { return cfg, nil }
				var out bytes.Buffer
				require.NoError(t, daemonctl.RunDaemonStatus(t.Context(), &out, deps))
				assert.Contains(t, out.String(), "No agentsview daemon is running.")
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "FindDaemonRuntime clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "FindIncompatibleDaemonRuntime clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				rt, err := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
				require.NoError(t, err)
				assert.Nil(t, rt)
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "liveDaemonRecords clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.Empty(t, runtimestate.LiveDaemonRecords(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "IsLocalDaemonActive clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.False(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "IsDaemonActive clears stale record",
			run: func(t *testing.T, dir string, _ config.Config, recordPath string) {
				t.Helper()
				assert.False(t, runtimestate.IsDaemonActive(t.Context(), dir))
				assert.NoFileExists(t, recordPath)
			},
		},
		{
			name: "read-only export collection warning ignores stale record without deleting it",
			run: func(t *testing.T, _ string, cfg config.Config, recordPath string) {
				t.Helper()
				assert.Empty(t, query.ExportCollectionWarning(t.Context(), cfg))
				assert.FileExists(t, recordPath)
			},
		},
	}

	for _, tc := range recoveryCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
			killHolder := clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dir))
			_, path := runtimetest.WriteUnjudgedOwnerLockedRecord(
				t, dir, os.Getpid(),
				clitest.WithRuntimeMetadata(runtimestate.RuntimeNoSync, "true"),
			)

			killHolder()
			require.FileExists(t, runtimestate.DaemonOwnerLockPath(dir))
			require.FileExists(t, path)

			tc.run(t, dir, cfg, path)
		})
	}
}

func TestExternalDaemonOwnerLockWithoutRecordBlocksDirectWriteButAllowsSyncWorker(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
	killHolder := clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dir))

	assert.True(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
	assert.True(t, runtimestate.IsDaemonActive(t.Context(), dir))
	daemontest.AssertOpenWriteDBRefused(t, cfg, "local daemon owns the SQLite archive")

	// A sync-worker child spawned by the daemon that holds daemon.lock.owner
	// must still be allowed to acquire db.write.lock and open the archive.
	t.Run("sync worker proceeds while daemon holds owner lock", func(t *testing.T) {
		t.Setenv(daemonctl.SyncWorkerChildEnvVar, "1")
		database, writeLock, err := openWorkerWriteDB(t.Context(), cfg, nil)
		require.NoError(t, err)
		daemonctl.CloseWriteDB(database, writeLock)
	})

	killHolder()
	assert.False(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
	database, writeLock := daemontest.RequireOpenWriteDB(t, cfg)
	daemonctl.CloseWriteDB(database, writeLock)
}

func TestServeEndToEndRecoversFromHardKilledForeignOwnerRecord(t *testing.T) {
	_, dataDir := runtimetest.IsolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	cfg.Host, cfg.Port, cfg.NoSync = "127.0.0.1", 0, true

	// Simulate a hard-killed container that left daemon.lock.owner unlocked and
	// a foreign-namespace runtime record for our own PID on the shared volume.
	killOld := clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dataDir))
	staleRec, stalePath := runtimetest.WriteUnjudgedOwnerLockedRecord(t, dataDir, os.Getpid())
	killOld()
	require.FileExists(t, stalePath)
	require.FileExists(t, runtimestate.DaemonOwnerLockPath(dataDir))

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

	var ping runtimestate.RuntimePing
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			serveErr = err
			exited = true
			return true
		default:
		}
		var err error
		ping, err = runtimestate.ProbeRuntime(t.Context(), liveRec, cfg.AuthToken, daemon.ProbeOptions{
			ExpectedService: runtimestate.DaemonService,
			Timeout:         runtimestate.RuntimeProbeTimeout(),
		})
		return err == nil && ping.PID == os.Getpid()
	}, 30*time.Second, 100*time.Millisecond, "replaced runtime record should answer readiness probe")
	require.False(t, exited, "serve exited before answering readiness probe: %v", serveErr)

	assert.Equal(t, os.Getpid(), liveRec.PID)
	assert.Equal(t, os.Getpid(), ping.PID)
	assert.NotEqual(t, staleRec.ProcessIdentityV2, liveRec.ProcessIdentityV2)
	assert.False(t, runtimestate.DaemonRuntimeFromRecord(liveRec).ReadOnly)
	assert.True(t, runtimestate.RuntimeRecordHasOwnerLock(liveRec))
	assert.True(t, runtimestate.OwnsDaemonOwnerLock(dataDir))

	probe := flock.New(runtimestate.DaemonOwnerLockPath(dataDir), flock.SetFlag(runtimestate.OwnerLockOpenFlag()))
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
	assert.False(t, runtimestate.OwnsDaemonOwnerLock(dataDir))

	probe = flock.New(runtimestate.DaemonOwnerLockPath(dataDir), flock.SetFlag(runtimestate.OwnerLockOpenFlag()))
	locked, err = probe.TryLock()
	require.NoError(t, err)
	assert.True(t, locked, "shutdown must release OS flock on daemon.lock.owner")
	require.NoError(t, probe.Close())
}

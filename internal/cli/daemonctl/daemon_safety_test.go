package daemonctl_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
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
	"go.kenn.io/kit/daemon"
)

func TestDaemonWaitForLaunchContentionDoesNotAcceptRecordWhileLockHeld(t *testing.T) {
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	lock, ok := daemonctl.AcquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	locked := true
	t.Cleanup(func() {
		if locked {
			_ = lock.Unlock()
		}
	})

	path, err := runtimetest.WriteRuntimeRecord(
		dir, runtimetest.WritableRecord(os.Getpid(), ""),
	)
	require.NoError(t, err)

	attempted := make(chan struct{})
	var attemptOnce sync.Once
	waitDeps := daemonctl.DefaultDaemonLaunchWaitDeps()
	waitDeps.OnAttempt = func() { attemptOnce.Do(func() { close(attempted) }) }
	resultCh := make(chan daemonctl.DaemonLaunchObservation, 1)
	go func() {
		resultCh <- daemonctl.WaitForDaemonLaunchContentionWithDeps(t.Context(), dir, waitDeps)
	}()
	select {
	case <-attempted:
	case <-time.After(10 * time.Second):
		require.Fail(t, "waiter never attempted the held launch lock")
	}
	select {
	case observation := <-resultCh:
		assert.Fail(t, "contender returned while mutating owner held lock",
			"observation: %+v", observation)
		return
	case <-time.After(75 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held launch lock keeps the contender waiting
	}

	require.NoError(t, os.Remove(path), "simulated stop removes old writer")
	require.NoError(t, lock.Unlock())
	locked = false

	select {
	case observation := <-resultCh:
		assert.False(t, observation.LockHeld)
		assert.Empty(t, observation.Records,
			"removed writer must not be reported after owner releases lock")
		assert.False(t, observation.Starting)
	case <-time.After(10 * time.Second):
		require.Fail(t, "waiter did not inspect final state after lock release")
	}
}

func TestDaemonWaitForLaunchContentionRejectsUnconfirmedLiveWriter(t *testing.T) {
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	lock, ok := daemonctl.AcquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	locked := true
	t.Cleanup(func() {
		if locked {
			_ = lock.Unlock()
		}
	})

	pid := clitest.StartSleepProcess(t)
	rec := runtimetest.WritableRecord(pid, "")
	rec.Address = "127.0.0.1:1"
	rec.Metadata[runtimestate.RuntimePort] = "1"
	path, err := runtimetest.WriteRuntimeRecord(dir, rec)
	require.NoError(t, err)

	attempted := make(chan struct{})
	var attemptOnce sync.Once
	waitDeps := daemonctl.DefaultDaemonLaunchWaitDeps()
	waitDeps.OnAttempt = func() { attemptOnce.Do(func() { close(attempted) }) }
	resultCh := make(chan daemonctl.DaemonLaunchObservation, 1)
	go func() {
		resultCh <- daemonctl.WaitForDaemonLaunchContentionWithDeps(t.Context(), dir, waitDeps)
	}()
	select {
	case <-attempted:
	case <-time.After(10 * time.Second):
		require.Fail(t, "waiter never attempted the held launch lock")
	}
	require.NoError(t, lock.Unlock())
	locked = false

	var observation daemonctl.DaemonLaunchObservation
	select {
	case observation = <-resultCh:
	case <-time.After(10 * time.Second):
		require.Fail(t, "waiter did not inspect writer after lock release")
	}
	assert.Empty(t, observation.Records)
	require.Len(t, observation.UnconfirmedRecords, 1)
	assert.Equal(t, pid, observation.UnconfirmedRecords[0].PID)

	var out bytes.Buffer
	err = daemonctl.ReportDaemonLaunchContention(&out, dir, observation, time.Now())
	require.Error(t, err)
	require.ErrorContains(t, err, fmt.Sprintf("pid %d", pid))
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, "verify")
	require.ErrorContains(t, err, "terminate")
	assert.NotContains(t, out.String(), "already running")
	assert.True(t, daemon.ProcessAlive(pid))
}

func TestDaemonWaitForLaunchContentionRejectsIncompatibleResponsiveWriter(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	endpoint, probed := runtimetest.NewPingDaemonWithProbeSignal(t)
	rec := runtimetest.WritableRecord(os.Getpid(), "/runtime/incompatible.json")
	rec.Address = endpoint.Addr
	rec.Metadata[runtimestate.RuntimeHost] = endpoint.Host
	rec.Metadata[runtimestate.RuntimePort] = strconv.Itoa(endpoint.Port)
	rec.Metadata[runtimestate.RuntimeAPIVersion] = strconv.Itoa(runtimestate.DaemonAPIVersion + 1)

	waitDeps := daemonctl.DefaultDaemonLaunchWaitDeps()
	waitDeps.LoadReadOnlyConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir}, nil
	}
	waitDeps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{rec}, nil
	}

	observation := daemonctl.WaitForDaemonLaunchContentionWithDeps(t.Context(), dir, waitDeps)
	select {
	case <-probed:
	case <-time.After(10 * time.Second):
		require.Fail(t, "responsive writer was not probed")
	}
	var out bytes.Buffer
	err := daemonctl.ReportDaemonLaunchContention(&out, dir, observation, time.Now())
	require.Error(t, err)
	require.ErrorContains(t, err, "incompatible")
	require.ErrorContains(t, err, fmt.Sprintf("pid %d", rec.PID))
	require.ErrorContains(t, err, "daemon restart")
	assert.NotContains(t, out.String(), "already running")
}

func TestDaemonWaitForLaunchContentionRejectsCompatibleUnresponsiveWriter(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	rec := runtimetest.WritableRecord(os.Getpid(), "/runtime/unresponsive.json")
	rec.Address = "127.0.0.1:1"
	rec.Metadata[runtimestate.RuntimePort] = "1"
	createTime, ok := runtimestate.ProcessCreateTimeMillis(rec.PID)
	require.True(t, ok)
	rec.Metadata[runtimestate.RuntimeCreateTime] = strconv.FormatInt(createTime, 10)

	waitDeps := daemonctl.DefaultDaemonLaunchWaitDeps()
	waitDeps.LoadReadOnlyConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir}, nil
	}
	waitDeps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{rec}, nil
	}

	observation := daemonctl.WaitForDaemonLaunchContentionWithDeps(t.Context(), dir, waitDeps)
	var out bytes.Buffer
	err := daemonctl.ReportDaemonLaunchContention(&out, dir, observation, time.Now())
	require.Error(t, err)
	require.ErrorContains(t, err, "not responding")
	require.ErrorContains(t, err, fmt.Sprintf("pid %d", rec.PID))
	require.ErrorContains(t, err, "daemon restart")
	assert.NotContains(t, out.String(), "already running")
}

func TestDaemonWaitForLaunchContentionSurfacesReadOnlyConfigError(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	waitDeps := daemonctl.DefaultDaemonLaunchWaitDeps()
	waitDeps.LoadReadOnlyConfig = func() (config.Config, error) {
		return config.Config{}, errors.New("read-only config failed")
	}

	observation := daemonctl.WaitForDaemonLaunchContentionWithDeps(t.Context(), dir, waitDeps)
	require.Error(t, observation.Err)
	require.ErrorContains(t, observation.Err, "read-only config failed")
	var out bytes.Buffer
	err := daemonctl.ReportDaemonLaunchContention(&out, dir, observation, time.Now())
	require.Error(t, err)
	assert.ErrorContains(t, err, "read-only config failed")
}

func TestDaemonStopRevalidatesIdentityBeforeEverySignal(t *testing.T) {
	deps, out := daemontest.DaemonCommandTestDeps(t)
	records := []daemon.RuntimeRecord{
		runtimetest.WritableRecord(201, "/runtime/201.json"),
		runtimetest.WritableRecord(202, "/runtime/202.json"),
		runtimetest.WritableRecord(203, "/runtime/203.json"),
	}
	deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return records, nil }
	identityChanged := false
	var confirmations, signalled []int
	deps.StopTargetConfirmed = func(rec daemon.RuntimeRecord, _ string) bool {
		confirmations = append(confirmations, rec.PID)
		return !identityChanged || rec.PID != 202
	}
	deps.StopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		signalled = append(signalled, rec.PID)
		identityChanged = true
		return nil
	}

	err := daemontest.ExecuteDaemonCommand(t, *deps, out, "stop")
	require.Error(t, err)
	require.ErrorContains(t, err, "partial stop")
	require.ErrorContains(t, err, "stopped pid 201")
	require.ErrorContains(t, err, "remaining pids 202, 203")
	require.ErrorContains(t, err, "verify")
	assert.Equal(t, []int{201, 202, 203, 201, 202}, confirmations)
	assert.Equal(t, []int{201}, signalled,
		"changed and later identities must never be signalled")
}

func TestDaemonStopRequiresLocalIdentityDespiteMatchingPing(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "uses disposable processes to observe SIGTERM")
	for _, knownIdentity := range []bool{false, true} {
		t.Run(fmt.Sprintf("known_identity_%t", knownIdentity), func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			pid, reaped := clitest.StartReapedSleepProcess(t)
			rec := runtimetest.RuntimeRecordForEndpoint(runtimetest.NewPingDaemonWithPID(t, pid), clitest.WithRuntimePID(pid))
			identity, ok := daemon.ReadProcessIdentity(pid)
			require.True(t, ok)
			rec.ProcessIdentityV2 = identity
			if !knownIdentity {
				// A foreign PID namespace is likewise unjudged by Kit. The
				// endpoint's PID here collides with an unrelated local child.
				rec.ProcessIdentityV2 = "future-v1:unavailable"
			}
			path := runtimetest.WriteRuntimeRecordFixture(t, dir, rec)
			require.NotNil(t, runtimestate.FindDaemonRuntime(t.Context(), dir), "both identities remain discoverable")
			deps := daemonctl.DefaultDaemonCommandDeps()
			deps.ResolveDataDir = func() (string, error) { return dir, nil }
			deps.LoadConfig = func() (config.Config, error) {
				return config.Config{DataDir: dir}, nil
			}
			var out bytes.Buffer
			err := daemonctl.RunDaemonStop(t.Context(), &out, deps)
			if knownIdentity {
				require.NoError(t, err)
				<-reaped
				assert.False(t, daemon.ProcessAlive(pid))
				assert.NoFileExists(t, path)
				return
			}
			require.ErrorContains(t, err, "cannot confirm")
			assert.True(t, daemon.ProcessAlive(pid), "a ping must not authorize signaling this child")
			assert.FileExists(t, path)
			assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir), "the record must still exclude another writer")
			assert.True(t, daemonctl.DaemonRecordPingConfirmed(rec, ""))

			rt := runtimestate.FindDaemonRuntime(t.Context(), dir)
			require.NotNil(t, rt)
			err = daemonctl.StopDaemonRuntimeForUpgradeImpl(t.Context(), config.Config{DataDir: dir}, rt)
			require.ErrorContains(t, err, "cannot confirm")
			assert.True(t, daemon.ProcessAlive(pid), "replacement must also refuse to signal")
			assert.FileExists(t, path)
		})
	}
}

func TestDaemonStopRevalidationFailureBeforeFirstSignalSaysAborted(t *testing.T) {
	deps, out := daemontest.DaemonCommandTestDeps(t)
	rec := runtimetest.WritableRecord(204, "/runtime/204.json")
	deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{rec}, nil
	}
	confirmations := 0
	deps.StopTargetConfirmed = func(daemon.RuntimeRecord, string) bool {
		confirmations++
		return confirmations == 1
	}
	signals := 0
	deps.StopProcess = func(daemon.RuntimeRecord, time.Duration) error {
		signals++
		return nil
	}

	err := daemontest.ExecuteDaemonCommand(t, *deps, out, "stop")
	require.Error(t, err)
	require.ErrorContains(t, err, "stop aborted before signaling")
	require.ErrorContains(t, err, "no process was signalled")
	require.ErrorContains(t, err, "remaining pids 204")
	assert.NotContains(t, err.Error(), "partial stop")
	assert.Zero(t, signals)
}

func TestDaemonStartSlowReadinessIsNotReportedRunning(t *testing.T) {
	deps, out := daemontest.DaemonCommandTestDeps(t)
	deps.StartBackground = func(context.Context, config.Config, []string, daemonctl.ServeReplacementOptions, daemonctl.BackgroundLaunchPolicy) (daemonctl.BackgroundLaunchResult, error) {
		return daemonctl.BackgroundLaunchResult{
			Started: true, LogPath: "/tmp/slow-start.log", ChildPID: 301,
		}, nil
	}

	err := daemontest.ExecuteDaemonCommand(t, *deps, out, "start")
	require.Error(t, err)
	require.ErrorContains(t, err, "startup is still in progress")
	require.ErrorContains(t, err, "pid 301")
	require.ErrorContains(t, err, "/tmp/slow-start.log")
	assert.NotContains(t, out.String(), "agentsview running")
}

func TestDaemonRestartSlowReadinessIsNotReportedSuccessful(t *testing.T) {
	for _, wasRunning := range []bool{false, true} {
		t.Run(fmt.Sprintf("was-running-%t", wasRunning), func(t *testing.T) {
			deps, out := daemontest.DaemonCommandTestDeps(t)
			if wasRunning {
				deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
					return []daemon.RuntimeRecord{runtimetest.WritableRecord(302, "/runtime/302.json")}, nil
				}
			}
			deps.StartBackground = func(context.Context, config.Config, []string, daemonctl.ServeReplacementOptions, daemonctl.BackgroundLaunchPolicy) (daemonctl.BackgroundLaunchResult, error) {
				return daemonctl.BackgroundLaunchResult{
					Started: true, LogPath: "/tmp/slow-restart.log", ChildPID: 303,
				}, nil
			}

			err := daemontest.ExecuteDaemonCommand(t, *deps, out, "restart")
			require.Error(t, err)
			require.ErrorContains(t, err, "startup is still in progress")
			require.ErrorContains(t, err, "pid 303")
			require.ErrorContains(t, err, "/tmp/slow-restart.log")
			assert.NotContains(t, out.String(), "restarted")
			assert.NotContains(t, out.String(), "started (was not running)")
		})
	}
}

func TestDaemonCanonicalCleanupFailureStopsRestart(t *testing.T) {
	for _, command := range []string{"stop", "restart"} {
		t.Run(command, func(t *testing.T) {
			deps, out := daemontest.DaemonCommandTestDeps(t)
			deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{runtimetest.WritableRecord(401, "/runtime/401.json")}, nil
			}
			deps.StopCaddy = func(w io.Writer, rec daemon.RuntimeRecord) error {
				fmt.Fprintf(w, "managed caddy cleanup failed for owner %d\n", rec.PID)
				return errors.New("caddy would not stop")
			}
			starts := 0
			deps.StartBackground = func(context.Context, config.Config, []string, daemonctl.ServeReplacementOptions, daemonctl.BackgroundLaunchPolicy) (daemonctl.BackgroundLaunchResult, error) {
				starts++
				return daemonctl.BackgroundLaunchResult{}, nil
			}

			err := daemontest.ExecuteDaemonCommand(t, *deps, out, command)
			require.Error(t, err)
			require.ErrorContains(t, err, "managed caddy")
			require.ErrorContains(t, err, "caddy would not stop")
			assert.Contains(t, out.String(), "managed caddy cleanup failed")
			assert.Zero(t, starts, "restart must not start after cleanup failure")
		})
	}
}

func TestDaemonStatusReportsIncompatibleAndNotResponding(t *testing.T) {
	t.Parallel()
	deps, out := daemontest.DaemonCommandTestDeps(t)
	deps.StatusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		rec := runtimetest.WritableRecord(501, "/runtime/501.json")
		rec.Metadata[runtimestate.RuntimeAPIVersion] = "0"
		return []daemon.RuntimeRecord{rec}, nil
	}
	deps.ProbeRecord = func(daemon.RuntimeRecord, string) (daemon.PingInfo, bool) {
		return daemon.PingInfo{}, false
	}

	require.NoError(t, daemontest.ExecuteDaemonCommand(t, *deps, out, "status"))
	assert.Contains(t, out.String(), "incompatible")
	assert.Contains(t, out.String(), "API version")
	assert.Contains(t, out.String(), "not responding")
	assert.Contains(t, out.String(), "pid:     501")
}

func TestDaemonCanonicalCommandsSurfaceLaunchLockErrors(t *testing.T) {
	for _, command := range []string{"start", "stop", "restart"} {
		t.Run(command, func(t *testing.T) {
			deps, out := daemontest.DaemonCommandTestDeps(t)
			deps.AcquireLaunchLockWithError = func(string) (daemonctl.DaemonLaunchLock, bool, error) {
				return nil, false, errors.New("permission denied")
			}
			configLoads := 0
			deps.LoadConfig = func() (config.Config, error) {
				configLoads++
				return config.Config{}, nil
			}

			err := daemontest.ExecuteDaemonCommand(t, *deps, out, command)
			require.Error(t, err)
			require.ErrorContains(t, err, "acquiring launch lock")
			require.ErrorContains(t, err, "permission denied")
			assert.NotContains(t, err.Error(), "busy")
			assert.Zero(t, configLoads)
		})
	}
}

func TestDaemonMutationRejectsLoadedDataDirMismatch(t *testing.T) {
	for _, command := range []string{"start", "stop", "restart"} {
		t.Run(command, func(t *testing.T) {
			deps, out := daemontest.DaemonCommandTestDeps(t)
			lockedDir := t.TempDir()
			loadedDir := t.TempDir()
			deps.ResolveDataDir = func() (string, error) { return lockedDir, nil }
			deps.MkdirAll = func(string, os.FileMode) error { return nil }
			deps.LoadConfig = func() (config.Config, error) {
				return config.Config{
					DataDir: loadedDir,
					DBPath:  filepath.Join(loadedDir, "sessions.db"),
				}, nil
			}
			discoveries, signals, starts := 0, 0, 0
			deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				discoveries++
				return nil, nil
			}
			deps.StopProcess = func(daemon.RuntimeRecord, time.Duration) error { signals++; return nil }
			deps.StartBackground = func(context.Context, config.Config, []string, daemonctl.ServeReplacementOptions, daemonctl.BackgroundLaunchPolicy) (daemonctl.BackgroundLaunchResult, error) {
				starts++
				return daemonctl.BackgroundLaunchResult{}, nil
			}

			err := daemontest.ExecuteDaemonCommand(t, *deps, out, command)
			require.Error(t, err)
			require.ErrorContains(t, err, "data dir changed after launch lock")
			require.ErrorContains(t, err, strconv.Quote(lockedDir))
			require.ErrorContains(t, err, strconv.Quote(loadedDir))
			assert.Zero(t, discoveries)
			assert.Zero(t, signals)
			assert.Zero(t, starts)
		})
	}
}

func TestStopOrphanedCaddyChildWithWriterReportsCanonicalOutput(t *testing.T) {
	t.Parallel()
	clitest.RequirePOSIXSignals(t, "graceful SIGTERM termination is POSIX-specific")
	pid, reaped := clitest.StartReapedSleepProcess(t)
	created, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	rec := daemon.RuntimeRecord{Metadata: map[string]string{
		runtimestate.RuntimeCaddyPID:        strconv.Itoa(pid),
		runtimestate.RuntimeCaddyCreateTime: strconv.FormatInt(created, 10),
	}}
	var out bytes.Buffer

	require.NoError(t, daemonctl.StopOrphanedCaddyChildWithWriter(&out, rec))
	<-reaped
	assert.Contains(t, out.String(), fmt.Sprintf("Stopped managed caddy (pid %d).", pid))
}

func TestStopOrphanedCaddyChildWithWriterRejectsUnknownIdentity(t *testing.T) {
	pid := clitest.StartSleepProcess(t)
	rec := daemon.RuntimeRecord{Metadata: map[string]string{
		runtimestate.RuntimeCaddyPID: strconv.Itoa(pid),
	}}
	var out bytes.Buffer

	err := daemonctl.StopOrphanedCaddyChildWithWriter(&out, rec)
	require.Error(t, err)
	require.ErrorContains(t, err, "identity could not be confirmed")
	require.ErrorContains(t, err, fmt.Sprintf("pid %d", pid))
	assert.True(t, daemon.ProcessAlive(pid))
	assert.Empty(t, out.String())
}

func TestStopOrphanedCaddyChildLegacyWarnsOnUnknownIdentity(t *testing.T) {
	pid := clitest.StartSleepProcess(t)
	rec := daemon.RuntimeRecord{Metadata: map[string]string{
		runtimestate.RuntimeCaddyPID: strconv.Itoa(pid),
	}}

	out := clitest.CaptureStdout(t, func() { daemonctl.StopOrphanedCaddyChild(rec) })
	assert.Contains(t, out, "warning: could not stop managed caddy")
	assert.Contains(t, out, fmt.Sprintf("pid %d", pid))
	assert.Contains(t, out, "identity could not be confirmed")
	assert.True(t, daemon.ProcessAlive(pid))
}

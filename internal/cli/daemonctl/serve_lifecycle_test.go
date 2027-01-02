package daemonctl

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/kit/daemon"
)

func TestLiveDaemonRecordsFiltersDeadProcesses(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)

	// WriteDaemonRuntime stamps the record with this live test process PID.
	host, port := runtimetest.PingServer(t)
	_, err := runtimestate.WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)

	// A record for a dead process must be excluded.
	dead := clitest.DeadPID(t)
	_, err = runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:     dead,
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
	})
	require.NoError(t, err)

	records := runtimestate.LiveDaemonRecords(t.Context(), dir)
	require.Len(t, records, 1)
	assert.NotEqual(t, dead, records[0].PID)
	assert.NotEmpty(t, records[0].SourcePath,
		"List must populate SourcePath so stop can clean up the record")
}

func TestServeStatusLinesWritable(t *testing.T) {
	t.Parallel()
	rt := &runtimestate.DaemonRuntime{
		Record: daemon.RuntimeRecord{
			PID:       4242,
			Version:   "9.9.9",
			StartedAt: time.Now().Add(-90 * time.Second),
		},
		Host: "127.0.0.1",
		Port: 8080,
	}

	out := strings.Join(serveStatusLines(rt), "\n")
	assert.Contains(t, out, "running at http://127.0.0.1:8080")
	assert.Contains(t, out, "pid:     4242")
	assert.Contains(t, out, "version: 9.9.9")
	assert.Contains(t, out, "uptime:")
	assert.NotContains(t, out, "read-only")
}

func TestServeStatusLinesReadOnly(t *testing.T) {
	t.Parallel()
	rt := &runtimestate.DaemonRuntime{
		Record:   daemon.RuntimeRecord{PID: 7},
		Host:     "127.0.0.1",
		Port:     9000,
		ReadOnly: true,
	}

	out := strings.Join(serveStatusLines(rt), "\n")
	assert.Contains(t, out, "mode:    read-only")
	assert.NotContains(t, out, "uptime:", "zero StartedAt must omit uptime")
}

func TestRunServeStatusReportsIncompatibleWritableDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port,
		clitest.WithRuntimeVersion("1.0.0"),
		runtimetest.WithRuntimeAPIVersion(0),
	))

	out := clitest.CaptureStdout(t, func() {
		RunServeStatus(t.Context(), config.Config{DataDir: dir})
	})

	assert.Contains(t, out, "incompatible")
	assert.Contains(t, out, "running")
	assert.Contains(t, out, fmt.Sprintf("http://%s:%d", host, port))
	assert.Contains(t, out, strconv.Itoa(os.Getpid()))
	assert.Contains(t, out, "daemon version")
	assert.Contains(t, out, "binary version")
	assert.Contains(t, out, "API version")
	assert.Contains(t, out, "data version")
	assert.Contains(t, out, "compatibility")
	assert.Contains(t, out, "agentsview daemon restart")
	assert.Contains(t, out, "agentsview daemon stop")
	assert.NotContains(t, out, "not responding")
}

func TestRunServeStatusPrefersIncompatibleWritableOverReadOnly(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	readOnlyHost, readOnlyPort := runtimetest.PingServer(t)
	_, err := runtimestate.WriteDaemonRuntime(
		dir, readOnlyHost, readOnlyPort, "1.0.0", true,
	)
	require.NoError(t, err)

	writablePID := clitest.StartSleepProcess(t)
	writableEndpoint := runtimetest.NewPingDaemonWithPID(t, writablePID)
	_, err = runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
		writableEndpoint.Host, writableEndpoint.Port,
		clitest.WithRuntimePID(writablePID),
		clitest.WithRuntimeVersion("1.0.0"),
		runtimetest.WithRuntimeAPIVersion(0),
	))
	require.NoError(t, err)

	out := clitest.CaptureStdout(t, func() {
		RunServeStatus(t.Context(), config.Config{DataDir: dir})
	})

	assert.Contains(t, out, "incompatible")
	assert.Contains(t, out, strconv.Itoa(writablePID))
	assert.Contains(t, out, "agentsview daemon restart")
	assert.NotContains(t, out, "mode:    read-only")
}

func TestRunServeStatusPrefersStartingOverReadOnly(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	readOnlyHost, readOnlyPort := runtimetest.PingServer(t)
	_, err := runtimestate.WriteDaemonRuntime(
		dir, readOnlyHost, readOnlyPort, "1.0.0", true,
	)
	require.NoError(t, err)
	runtimestate.MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })

	out := clitest.CaptureStdout(t, func() {
		RunServeStatus(t.Context(), config.Config{DataDir: dir})
	})

	assert.Contains(t, out, "agentsview is starting up.")
	assert.NotContains(t, out, "mode:    read-only")
}

func TestRunServeStatusReportsStartupProgress(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimestate.MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })

	// Backdated started_at keeps the elapsed assertion stable.
	state, err := json.Marshal(runtimestate.StartupState{
		PID:       os.Getpid(),
		StartedAt: time.Now().Add(-90 * time.Second),
		Phase:     "full resync",
		Detail:    "claude: 12/38 sessions (32%)",
		LogPath:   runtimestate.ServeLogPath(dir),
		UpdatedAt: time.Now(),
	})
	require.NoError(t, err, "marshal startup state")
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), state, 0o600),
		"write startup state")

	out := clitest.CaptureStdout(t, func() {
		RunServeStatus(t.Context(), config.Config{DataDir: dir})
	})

	assert.Contains(t, out, "agentsview is starting up.")
	assert.Contains(t, out, fmt.Sprintf("pid:     %d", os.Getpid()))
	// RunServeStatus computes elapsed from a live clock, so allow a
	// few seconds of scheduler slack; exact rendering is covered by
	// the fixed-clock serveStartingStatusLines unit test.
	assert.Regexp(t, `elapsed: 1m3[0-5]s`, out)
	assert.Contains(t, out,
		"phase:   full resync: claude: 12/38 sessions (32%)")
	assert.Contains(t, out, "log:     "+runtimestate.ServeLogPath(dir))
}

func TestRunServeStatusStartingWithoutStateFallsBack(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimestate.MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	require.NoError(t, os.WriteFile(
		runtimestate.StartupStatePath(dir), []byte("{corrupt"), 0o600,
	), "plant corrupt state file")

	out := clitest.CaptureStdout(t, func() {
		RunServeStatus(t.Context(), config.Config{DataDir: dir})
	})

	assert.Contains(t, out, "agentsview is starting up.")
	assert.NotContains(t, out, "phase:")
}

func TestRunServeStatus_StartupStateFallbackWithoutRuntimeRecord(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))

	out := clitest.CaptureStdout(t, func() {
		RunServeStatus(t.Context(), config.Config{DataDir: dir})
	})

	assert.Contains(t, out, "agentsview running at")
	assert.Contains(t, out, fmt.Sprintf("http://%s:%d", host, port))
	assert.Contains(t, out, "runtime record unwritten")
}

func TestRunServeStatus_StartupStateFallbackStaleStateDoesNotClaimRunning(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), "1")

	out := clitest.CaptureStdout(t, func() {
		RunServeStatus(t.Context(), config.Config{DataDir: dir})
	})

	assert.NotContains(t, out, "agentsview running at")
	assert.Contains(t, out, "agentsview is starting up.")
	assert.Contains(t, out, "stale fallback")
}

func TestRunServeStopWaitsOnlyForWriter(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGENTSVIEW_TEST_SERVE_STOP_TARGET") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	if dir := os.Getenv("AGENTSVIEW_TEST_SERVE_STOP_DIR"); dir != "" {
		cli.NewRoot = cli.NewRootCommand
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		t.Cleanup(cancel)
		RunServeStop(ctx, config.Config{DataDir: dir})
		return
	}
	for _, readOnly := range []bool{false, true} {
		t.Run("readOnly="+strconv.FormatBool(readOnly), func(t *testing.T) {
			t.Parallel()
			dir := runtimetest.RuntimeTestDir(t)
			target := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunServeStopWaitsOnlyForWriter$")
			target.Env = append(os.Environ(), "AGENTSVIEW_TEST_SERVE_STOP_TARGET=1")
			stdin, err := target.StdinPipe()
			require.NoError(t, err)
			require.NoError(t, target.Start())
			reaped := make(chan struct{})
			go func() {
				_ = target.Wait()
				close(reaped)
			}()
			t.Cleanup(func() {
				_ = stdin.Close()
				<-reaped
			})
			pid := target.Process.Pid
			identity, ok := daemon.ReadProcessIdentity(pid)
			require.True(t, ok)
			rec := runtimetest.DaemonRuntimeRecord("127.0.0.1", 1, runtimetest.WithRuntimeReadOnly(readOnly))
			rec.PID, rec.ProcessIdentityV2 = pid, identity
			runtimetest.WriteRuntimeRecordFixture(t, dir, rec)
			clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dir))

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunServeStopWaitsOnlyForWriter$")
			cmd.Env = append(os.Environ(), "AGENTSVIEW_TEST_SERVE_STOP_DIR="+dir)
			out, err := cmd.CombinedOutput()
			require.Contains(t, string(out), fmt.Sprintf("Stopped agentsview (pid %d)", pid))
			if readOnly {
				require.NoError(t, err, "%s", out)
			} else {
				require.Error(t, err)
				assert.Contains(t, string(out), "daemon owner lock")
			}
		})
	}
}

func TestRunServeStop_StartupStateFallbackWithoutRuntimeRecord(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))

	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.True(t, StopTargetConfirmed(rt.Record, ""))
}

func TestRunServeStop_StartupStateFallbackRequiresIdentity(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), "1")

	assert.Nil(t, runtimestate.FindWritableDaemonRuntime(t.Context(), dir), "stale fallback must not authorize stop")
}

func TestUnmarkDaemonStartingRemovesStartupState(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	runtimestate.MarkDaemonStarting(t.Context(), dir)
	runtimestate.NewStartupStateWriter(dir, time.Now).SetPhase("opening database")
	require.NotNil(t, runtimestate.ReadStartupState(dir), "state written during startup")

	runtimestate.UnmarkDaemonStarting(dir)
	assert.Nil(t, runtimestate.ReadStartupState(dir),
		"state must not outlive the start lock")
}

func TestAcquireBackgroundLaunchLockSerializes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	first, ok := AcquireBackgroundLaunchLock(dir)
	require.True(t, ok, "first launch must acquire the lock")

	_, ok = AcquireBackgroundLaunchLock(dir)
	assert.False(t, ok, "a concurrent launch must not acquire the lock")

	require.NoError(t, first.Unlock())

	third, ok := AcquireBackgroundLaunchLock(dir)
	require.True(t, ok, "lock must be reacquirable after release")
	require.NoError(t, third.Unlock())
}

func TestStopWritableDaemonsForUpdateStopsAllAndRestartsOne(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	secondPID := clitest.StartSleepProcess(t)

	now := time.Now()
	_, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:       os.Getpid(),
		Network:   daemon.NetworkTCP,
		Address:   "127.0.0.1:18080",
		Service:   runtimestate.DaemonService,
		Version:   "1.0.0",
		StartedAt: now.Add(-time.Minute),
		Metadata: map[string]string{
			runtimestate.RuntimeHost:        "127.0.0.1",
			runtimestate.RuntimePort:        "18080",
			runtimestate.RuntimeReadOnly:    "false",
			runtimestate.RuntimeRequireAuth: "true",
			runtimestate.RuntimeNoSync:      "true",
		},
	})
	require.NoError(t, err)
	_, err = runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:       secondPID,
		Network:   daemon.NetworkTCP,
		Address:   "127.0.0.1:18081",
		Service:   runtimestate.DaemonService,
		Version:   "1.0.0",
		StartedAt: now,
		Metadata: map[string]string{
			runtimestate.RuntimeHost:        "127.0.0.1",
			runtimestate.RuntimePort:        "18081",
			runtimestate.RuntimeReadOnly:    "false",
			runtimestate.RuntimeRequireAuth: "false",
			runtimestate.RuntimeNoSync:      "false",
		},
	})
	require.NoError(t, err)

	oldStop := StopDaemonRuntimeForUpgrade
	var stopped []int
	StopDaemonRuntimeForUpgrade = func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		stopped = append(stopped, rt.Record.PID)
		return nil
	}
	t.Cleanup(func() { StopDaemonRuntimeForUpgrade = oldStop })

	result, err := StopWritableDaemonsForUpdate(t.Context(), config.Config{DataDir: dir})
	require.NoError(t, err)
	assert.True(t, result.Stopped)
	assert.Equal(t, "127.0.0.1", result.Host)
	assert.Equal(t, 18080, result.Port)
	assert.True(t, result.RequireAuth)
	assert.True(t, result.RequireAuthKnown)
	assert.True(t, result.NoSync)
	assert.ElementsMatch(t, []int{os.Getpid(), secondPID}, stopped)
}

func TestStopWritableDaemonsForUpdateUsesStartupStateFallback(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))

	oldStop := StopDaemonRuntimeForUpgrade
	var stopped *runtimestate.DaemonRuntime
	StopDaemonRuntimeForUpgrade = func(ctx context.Context, _ config.Config, rt *runtimestate.DaemonRuntime) error {
		stopped = rt
		return nil
	}
	t.Cleanup(func() { StopDaemonRuntimeForUpgrade = oldStop })

	result, err := StopWritableDaemonsForUpdate(t.Context(), config.Config{DataDir: dir})
	require.NoError(t, err)
	assert.True(t, result.Stopped)
	assert.Equal(t, host, result.Host)
	assert.Equal(t, port, result.Port)
	require.NotNil(t, stopped)
	assert.Equal(t, os.Getpid(), stopped.Record.PID)
}

func TestStopDaemonProcessTerminatesAndCleansRecord(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "graceful SIGTERM termination is POSIX-specific")
	dir := runtimetest.RuntimeTestDir(t)

	pid, reaped := clitest.StartReapedSleepProcess(t)
	identity, ok := daemon.ReadProcessIdentity(pid)
	require.True(t, ok)

	_, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:               pid,
		Network:           daemon.NetworkTCP,
		Address:           "127.0.0.1:1",
		ProcessIdentityV2: identity,
	})
	require.NoError(t, err)

	require.NoError(t, StopDaemonProcess(runtimetest.OnlyLiveRuntimeRecord(t, dir), 5*time.Second))
	<-reaped
	assert.False(t, daemon.ProcessAlive(pid))
	assert.Empty(t, runtimestate.LiveDaemonRecords(t.Context(), dir),
		"runtime record must be removed after stop")
}

func TestStopDaemonRuntimeForUpgradeChecksExplicitPortBeforeStop(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "uses a child process to observe replacement signals")
	for _, tt := range []struct {
		name        string
		explicit    bool
		ownEndpoint bool
		wildcard    bool
		host        string
		otherHost   string
		ephemeral   bool
		wantError   bool
	}{
		{name: "occupied explicit port preserves incumbent", explicit: true, wantError: true},
		{name: "incumbent endpoint can be replaced", explicit: true, ownEndpoint: true},
		{name: "incumbent wildcard can narrow to loopback", explicit: true, ownEndpoint: true, wildcard: true},
		{name: "same endpoint through localhost", explicit: true, ownEndpoint: true, host: "localhost"},
		{name: "widening preserves incumbent on shared port", explicit: true, ownEndpoint: true, host: "0.0.0.0", otherHost: "127.0.0.2", wantError: true},
		{name: "implicit port retains fallback"},
		{name: "explicit zero retains automatic selection", explicit: true, ephemeral: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			pid, _ := clitest.StartReapedSleepProcess(t)
			endpoint := runtimetest.NewPingDaemonWithPID(t, pid)
			rec := runtimetest.RuntimeRecordForEndpoint(endpoint, clitest.WithRuntimePID(pid))
			identity, ok := daemon.ReadProcessIdentity(pid)
			require.True(t, ok)
			rec.ProcessIdentityV2 = identity
			runtimetest.WriteRuntimeRecordFixture(t, dir, rec)
			rt := runtimestate.FindDaemonRuntime(t.Context(), dir)
			require.NotNil(t, rt)
			if tt.wildcard {
				rt.Host = "0.0.0.0"
			}
			listener, port := clitest.HeldLoopbackPort(t)
			t.Cleanup(func() { listener.Close() })
			if tt.ownEndpoint {
				port = endpoint.Port
			} else if tt.ephemeral {
				port = 0
			}
			if tt.otherHost != "" {
				other, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(tt.otherHost, strconv.Itoa(port)))
				if err != nil {
					t.Skipf("second loopback address unavailable: %v", err)
				}
				t.Cleanup(func() { other.Close() })
			}
			cfg := config.Config{DataDir: dir, Host: endpoint.Host, Port: port, PortExplicit: tt.explicit}
			if tt.host != "" {
				cfg.Host = tt.host
			}
			err := StopDaemonRuntimeForUpgradeImpl(t.Context(), cfg, rt)
			if tt.wantError {
				require.ErrorContains(t, err, "requested port")
				assert.True(t, daemon.ProcessAlive(pid), "failed preflight must leave the incumbent running")
				assert.FileExists(t, rt.Record.SourcePath)
				return
			}
			require.NoError(t, err)
			assert.False(t, daemon.ProcessAlive(pid))
			assert.NoFileExists(t, rt.Record.SourcePath)
		})
	}
}

func TestStopDaemonProcessDoesNotSignalUnknownIdentity(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "uses disposable processes to observe SIGTERM")
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)

	tests := []struct {
		name       string
		createTime string
	}{
		{name: "missing"},
		{name: "malformed", createTime: "not-a-time"},
		{name: "zero", createTime: "0"},
		{name: "negative", createTime: "-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			pid, reaped := clitest.StartReapedSleepProcess(t)
			path, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
				PID:      pid,
				Network:  daemon.NetworkTCP,
				Address:  "127.0.0.1:1",
				Metadata: map[string]string{runtimestate.RuntimeCreateTime: tt.createTime},
			})
			require.NoError(t, err)

			err = StopDaemonProcess(runtimetest.OnlyLiveRuntimeRecord(t, dir), 50*time.Millisecond)
			require.Error(t, err)
			require.ErrorContains(t, err, "identity")
			require.ErrorContains(t, err, "before graceful shutdown")
			assert.True(t, daemon.ProcessAlive(pid),
				"unknown identity must not authorize any signal")
			select {
			case <-reaped:
				assert.Fail(t, "unknown identity process was killed")
			default:
			}
			assert.FileExists(t, path,
				"unknown identity record must remain for manual recovery")
		})
	}
}

func TestStopDaemonProcessForceKillsMatchedIdentity(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "SIGTERM-ignore and SIGKILL behavior is POSIX-specific")
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	pid, reaped := clitest.StartReapedTERMIgnoringProcess(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	path, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:     pid,
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(createTime, 10),
		},
	})
	require.NoError(t, err)

	// The grace budget also bounds exit after SIGKILL. Allow the OS time to
	// schedule the child under race-detector CI load.
	require.NoError(t, StopDaemonProcess(
		runtimetest.OnlyLiveRuntimeRecord(t, dir), time.Second,
	))
	<-reaped
	assert.False(t, daemon.ProcessAlive(pid))
	clitest.AssertPathRemoved(t, path,
		"matched identity record should be removed after force kill")
}

func TestStopDaemonProcessRemovesRecordWhenPIDReused(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "uses a disposable process to observe SIGTERM")
	dir := runtimetest.RuntimeTestDir(t)

	pid, _ := clitest.StartReapedSleepProcess(t)

	// A create time that cannot match the live process models the daemon
	// having exited with the PID reused by something unrelated. The record
	// must be removed (not kept) so later commands do not think the DB is
	// still owned.
	_, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:      pid,
		Network:  daemon.NetworkTCP,
		Address:  "127.0.0.1:1",
		Metadata: map[string]string{runtimestate.RuntimeCreateTime: "1"},
	})
	require.NoError(t, err)

	err = StopDaemonProcess(runtimetest.OnlyLiveRuntimeRecord(t, dir), 100*time.Millisecond)
	require.NoError(t, err,
		"a reused PID means the daemon exited; stop should succeed")
	assert.Empty(t, runtimestate.LiveDaemonRecords(t.Context(), dir),
		"the stale record for a reused PID must be removed")
	assert.True(t, daemon.ProcessAlive(pid), "the unrelated process must not receive SIGTERM")
}

func TestStopDaemonProcessSparesReusedPIDBeforeForceKill(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "relies on POSIX signal semantics")
	dir := runtimetest.RuntimeTestDir(t)

	// A process that ignores SIGTERM stays alive through the grace wait,
	// reaching the force-kill escalation. The identity reader models a PID
	// reused after the initial signal, which must prevent SIGKILL.
	pid := startTERMIgnoringProcess(t)

	_, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:      pid,
		Network:  daemon.NetworkTCP,
		Address:  "127.0.0.1:1",
		Metadata: map[string]string{runtimestate.RuntimeCreateTime: "1"},
	})
	require.NoError(t, err)

	identityCalls := 0
	err = stopDaemonProcessWithIdentity(
		runtimetest.OnlyLiveRuntimeRecord(t, dir), 100*time.Millisecond,
		func(rec daemon.RuntimeRecord) runtimestate.ProcessCreateTimeState {
			assert.Equal(t, pid, rec.PID)
			identityCalls++
			if identityCalls == 1 {
				return runtimestate.ProcessCreateTimeMatch
			}
			return runtimestate.ProcessCreateTimeMismatch
		},
	)
	require.NoError(t, err,
		"a reused PID means the daemon exited; stop should succeed")
	assert.Equal(t, 2, identityCalls)
	assert.Empty(t, runtimestate.LiveDaemonRecords(t.Context(), dir),
		"the stale record for a reused PID must be removed")
	assert.True(t, daemon.ProcessAlive(pid),
		"the reused PID must not be force-killed")
}

func TestWriteDaemonRuntimePersistsCaddyMetadata(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	// Use this process as a stand-in caddy child: it is alive with a readable
	// create time. We never signal it here.
	_, err := runtimestate.WriteDaemonRuntime(dir, "127.0.0.1", 65535, "test", false, os.Getpid())
	require.NoError(t, err)

	rec := runtimetest.OnlyLiveRuntimeRecord(t, dir)
	assert.Equal(t, strconv.Itoa(os.Getpid()), rec.Metadata[runtimestate.RuntimeCaddyPID])
	ct, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	assert.Equal(t, strconv.FormatInt(ct, 10), rec.Metadata[runtimestate.RuntimeCaddyCreateTime])
}

func TestWriteDaemonRuntimeOmitsCaddyMetadataWhenAbsent(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	_, err := runtimestate.WriteDaemonRuntime(dir, "127.0.0.1", 65535, "test", false)
	require.NoError(t, err)
	_, has := runtimetest.OnlyLiveRuntimeRecord(t, dir).Metadata[runtimestate.RuntimeCaddyPID]
	assert.False(t, has, "no caddy pid means no caddy metadata")

	// A zero caddy pid must also be omitted.
	dir2 := runtimetest.RuntimeTestDir(t)
	_, err = runtimestate.WriteDaemonRuntime(dir2, "127.0.0.1", 65535, "test", false, 0)
	require.NoError(t, err)
	_, has = runtimetest.OnlyLiveRuntimeRecord(t, dir2).Metadata[runtimestate.RuntimeCaddyPID]
	assert.False(t, has)
}

func TestStopOrphanedCaddyChildTerminatesConfirmed(t *testing.T) {
	t.Parallel()
	clitest.RequirePOSIXSignals(t, "graceful SIGTERM termination is POSIX-specific")
	pid, reaped := clitest.StartReapedSleepProcess(t)

	ct, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	rec := daemon.RuntimeRecord{
		PID: os.Getpid(),
		Metadata: map[string]string{
			runtimestate.RuntimeCaddyPID:        strconv.Itoa(pid),
			runtimestate.RuntimeCaddyCreateTime: strconv.FormatInt(ct, 10),
		},
	}

	StopOrphanedCaddyChild(rec)
	<-reaped
	assert.False(t, daemon.ProcessAlive(pid),
		"a confirmed orphaned caddy child must be terminated")
}

func TestStopOrphanedCaddyChildSkipsMismatchedCreateTime(t *testing.T) {
	t.Parallel()
	clitest.RequirePOSIXSignals(t, "graceful SIGTERM termination is POSIX-specific")
	pid := clitest.StartSleepProcess(t)

	rec := daemon.RuntimeRecord{
		PID: os.Getpid(),
		Metadata: map[string]string{
			runtimestate.RuntimeCaddyPID:        strconv.Itoa(pid),
			runtimestate.RuntimeCaddyCreateTime: "1", // deliberately wrong: models a reused PID
		},
	}

	StopOrphanedCaddyChild(rec)
	assert.True(t, daemon.ProcessAlive(pid),
		"a reused caddy PID must not be signalled")
}

func TestCaddyStopRecordCarriesCreateTime(t *testing.T) {
	t.Parallel()
	rec := caddyStopRecord(4321, "1700000000000")
	assert.Equal(t, 4321, rec.PID)
	assert.Equal(t, "1700000000000", rec.Metadata[runtimestate.RuntimeCreateTime],
		"the caddy create time must be carried as runtimeCreateTime so the "+
			"pre-force-kill identity check guards a reused caddy PID")
	assert.Empty(t, rec.SourcePath,
		"a caddy stop record has no source file to remove")
}

func TestDaemonRecordPingConfirmedRespondingDaemon(t *testing.T) {
	t.Parallel()
	host, port := runtimetest.PingServer(t)
	rec := daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, strconv.Itoa(port)),
		Service: runtimestate.DaemonService,
	}
	assert.True(t, DaemonRecordPingConfirmed(rec, ""))
}

func TestDaemonRecordPingConfirmedUnresponsivePID(t *testing.T) {
	t.Parallel()
	// A live PID (this process) but a record pointing at a port with no
	// agentsview daemon. The probe must fail.
	rec := daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: runtimestate.DaemonService,
	}
	assert.False(t, DaemonRecordPingConfirmed(rec, ""))
}

func TestDaemonRecordPingConfirmedRequiresAuthToken(t *testing.T) {
	host, port := runtimetest.AuthenticatedPingServer(t, "secret")
	rec := daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, strconv.Itoa(port)),
		Service: runtimestate.DaemonService,
	}
	assert.False(t, DaemonRecordPingConfirmed(rec, ""),
		"a require_auth daemon must not be confirmed without the token")
	assert.True(t, DaemonRecordPingConfirmed(rec, "secret"))
}

func TestWriteDaemonRuntimePersistsCreateTimeForStop(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	_, err := runtimestate.WriteDaemonRuntime(dir, "127.0.0.1", 65535, "test", false)
	require.NoError(t, err)

	rec := runtimetest.OnlyLiveRuntimeRecord(t, dir)
	assert.NotEmpty(t, rec.Metadata[runtimestate.RuntimeCreateTime],
		"WriteDaemonRuntime must persist the process create time")

	// No server answers at that port, so ping confirmation fails; the
	// persisted create time must still confirm the record belongs to this
	// live process so a wedged daemon is stoppable.
	assert.False(t, DaemonRecordPingConfirmed(rec, ""))
	assert.True(t, StopTargetConfirmed(rec, ""))
}

func TestProcessIdentityConfirmed(t *testing.T) {
	t.Parallel()
	live, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok, "must be able to read this process's create time")

	// Exact create-time match: the recorded daemon is still on this PID.
	assert.True(t, processIdentityConfirmed(daemon.RuntimeRecord{
		PID: os.Getpid(),
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(live, 10),
		},
	}))

	// Different create time models a PID reused by another process: there is
	// no slack window, so a mismatch is always rejected.
	assert.False(t, processIdentityConfirmed(daemon.RuntimeRecord{
		PID: os.Getpid(),
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(live+1, 10),
		},
	}))

	// Missing or unparseable metadata cannot be confirmed this way.
	assert.False(t, processIdentityConfirmed(daemon.RuntimeRecord{
		PID: os.Getpid(),
	}))
	assert.False(t, processIdentityConfirmed(daemon.RuntimeRecord{
		PID:      os.Getpid(),
		Metadata: map[string]string{runtimestate.RuntimeCreateTime: "not-a-number"},
	}))
}

func TestStopTargetConfirmedHungDaemonByCreateTime(t *testing.T) {
	t.Parallel()
	// A daemon that is alive but no longer answers the ping probe (dead
	// address) must still be confirmed by its persisted create time, so a
	// wedged server remains stoppable.
	live, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	rec := daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: runtimestate.DaemonService,
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(live, 10),
		},
	}
	assert.False(t, DaemonRecordPingConfirmed(rec, ""),
		"precondition: the dead address must not ping-confirm")
	assert.True(t, StopTargetConfirmed(rec, ""),
		"a hung-but-alive daemon must remain stoppable via create-time identity")
}

func TestStopTargetConfirmedRejectsReusedPID(t *testing.T) {
	t.Parallel()
	// No ping and a create time that does not match this process: neither
	// check confirms, so stop must not signal the process holding the PID.
	live, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	rec := daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: runtimestate.DaemonService,
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(live+5000, 10),
		},
	}
	assert.False(t, StopTargetConfirmed(rec, ""))

	// A legacy record with no create time also cannot be confirmed.
	assert.False(t, StopTargetConfirmed(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: runtimestate.DaemonService,
	}, ""))
}

func TestServeStatusLinesLifetime(t *testing.T) {
	for _, tc := range []struct {
		timeout time.Duration
		want    string
	}{
		{20 * time.Minute, "Exits after 20m idle"},
		{0, "Stays running until agentsview daemon stop"},
		{2 * time.Second, "Exits after 2s idle"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			rt := &runtimestate.DaemonRuntime{Record: runtimetest.WritableRecord(79, ""), IdleTimeout: &tc.timeout}
			lines := serveStatusLines(rt)
			require.Greater(t, len(lines), 2)
			assert.Equal(t, "  "+tc.want, lines[1])
		})
	}
	rt := &runtimestate.DaemonRuntime{Record: runtimetest.WritableRecord(79, "")}
	assert.Contains(t, serveStatusLines(rt)[1], "pid:")
}

func TestServeStatusCollectionOff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		noSync, readOnly bool
		api              int
		want             bool
	}{
		{true, false, runtimestate.DaemonAPIVersion, true},
		{false, false, runtimestate.DaemonAPIVersion, false},
		{true, true, runtimestate.DaemonAPIVersion, false},
		{true, false, runtimestate.DaemonAPIVersion + 1, false},
	} {
		rt := &runtimestate.DaemonRuntime{NoSync: tc.noSync, ReadOnly: tc.readOnly, API: tc.api}
		assert.Equal(t, tc.want, strings.Contains(strings.Join(serveStatusLines(rt), "\n"), "  sync:    off"))
	}
}

func TestRunServeStatusNamesServeLogWhenStopped(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	status := func() string {
		return clitest.CaptureStdout(t, func() {
			RunServeStatus(t.Context(), config.Config{DataDir: dir})
		})
	}

	assert.Equal(t, "No agentsview server is running.\n", status())

	// A background service that died after its launcher returned leaves
	// only serve.log behind.
	require.NoError(t, os.WriteFile(
		runtimestate.ServeLogPath(dir), []byte("fatal: boom\n"), 0o600,
	))
	assert.Equal(t,
		"No agentsview server is running.\nLogs: "+runtimestate.ServeLogPath(dir)+"\n",
		status())
}

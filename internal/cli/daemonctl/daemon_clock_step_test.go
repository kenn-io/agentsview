//go:build linux

package daemonctl

import (
	"bytes"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/kit/daemon"
)

func writeClockShiftedRuntimeRecord(
	t *testing.T, dir string, endpoint clitest.DaemonEndpoint,
) (string, daemon.RuntimeRecord) {
	t.Helper()
	path, err := runtimestate.WriteDaemonRuntime(
		dir, endpoint.Host, endpoint.Port, "test", false,
	)
	require.NoError(t, err)
	rec, err := runtimestate.RuntimeStore(dir).Read(path)
	require.NoError(t, err)
	require.NotEmpty(t, rec.ProcessIdentityV2)
	createTime, err := strconv.ParseInt(rec.Metadata[runtimestate.RuntimeCreateTime], 10, 64)
	require.NoError(t, err)
	rec.Metadata[runtimestate.RuntimeCreateTime] = strconv.FormatInt(createTime+30000, 10)
	_, err = runtimestate.RuntimeStore(dir).Write(rec)
	require.NoError(t, err)
	rec.SourcePath = path
	return path, rec
}

func TestDaemonStatusKeepsClockShiftedLiveDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	endpoint := runtimetest.NewPingDaemon(t)
	path, rec := writeClockShiftedRuntimeRecord(t, dir, endpoint)

	deps := DefaultDaemonCommandDeps()
	deps.LoadReadOnlyConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir}, nil
	}
	deps.StatusRecords = DaemonStatusRecords
	var out bytes.Buffer
	require.NoError(t, RunDaemonStatus(t.Context(), &out, deps))
	assert.Contains(t, out.String(), "agentsview running at")
	assert.Contains(t, out.String(), strconv.Itoa(rec.PID))
	assert.FileExists(t, path)

	rt := runtimestate.FindDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.Equal(t, rec.PID, rt.Record.PID)
}

func TestClockShiftedRuntimeRecordStaysVisibleToDiscovery(t *testing.T) {
	tests := []struct {
		name  string
		check func(*testing.T, string, daemon.RuntimeRecord)
	}{
		{
			name: "find daemon",
			check: func(t *testing.T, dir string, rec daemon.RuntimeRecord) {
				t.Helper()
				rt := runtimestate.FindDaemonRuntime(t.Context(), dir)
				require.NotNil(t, rt)
				assert.Equal(t, rec.PID, rt.Record.PID)
			},
		},
		{
			name: "find incompatible daemon",
			check: func(t *testing.T, dir string, rec daemon.RuntimeRecord) {
				t.Helper()
				rec.Metadata[runtimestate.RuntimeAPIVersion] = "0"
				_, err := runtimestate.RuntimeStore(dir).Write(rec)
				require.NoError(t, err)
				rt, err := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
				require.Error(t, err)
				require.NotNil(t, rt)
				assert.Equal(t, rec.PID, rt.Record.PID)
			},
		},
		{
			name: "writable records",
			check: func(t *testing.T, dir string, rec daemon.RuntimeRecord) {
				t.Helper()
				records, err := runtimestate.WritableDaemonRecordsFromStore(runtimestate.RuntimeStore(dir))
				require.NoError(t, err)
				require.Len(t, records, 1)
				assert.Equal(t, rec.PID, records[0].PID)
			},
		},
		{
			name: "writable records with fallback",
			check: func(t *testing.T, _ string, rec daemon.RuntimeRecord) {
				t.Helper()
				resolved := false
				records, fallback := runtimestate.WritableDaemonRecordsWithFallback(
					[]daemon.RuntimeRecord{rec}, func() *runtimestate.DaemonRuntime {
						resolved = true
						return nil
					},
				)
				require.Len(t, records, 1)
				assert.Equal(t, rec.PID, records[0].PID)
				assert.False(t, fallback)
				assert.False(t, resolved)
			},
		},
		{
			name: "live daemon",
			check: func(t *testing.T, dir string, _ daemon.RuntimeRecord) {
				t.Helper()
				assert.True(t, runtimestate.HasLiveDaemonRuntime(t.Context(), dir))
			},
		},
		{
			name: "live writable daemon",
			check: func(t *testing.T, dir string, _ daemon.RuntimeRecord) {
				t.Helper()
				assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			endpoint := runtimetest.NewPingDaemon(t)
			_, rec := writeClockShiftedRuntimeRecord(t, dir, endpoint)
			tt.check(t, dir, rec)
		})
	}
}

func TestPresentInvalidV2PreservesRuntimeRecord(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	endpoint := runtimetest.NewPingDaemon(t)
	path, rec := writeClockShiftedRuntimeRecord(t, dir, endpoint)
	rec.ProcessIdentityV2 = "future-v1:12345"
	_, err := runtimestate.RuntimeStore(dir).Write(rec)
	require.NoError(t, err)

	records, err := DaemonStatusRecords(t.Context(), dir, "")
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, rec.PID, records[0].PID)
	assert.FileExists(t, path)

	rt := runtimestate.FindDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.Equal(t, rec.PID, rt.Record.PID)
}

func TestStopTargetConfirmedHungDaemonAfterClockStep(t *testing.T) {
	t.Parallel()
	identity, ok := daemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	rec := daemon.RuntimeRecord{
		PID:               os.Getpid(),
		Network:           daemon.NetworkTCP,
		Address:           "127.0.0.1:1",
		Service:           runtimestate.DaemonService,
		ProcessIdentityV2: identity,
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(createTime+30000, 10),
		},
	}

	assert.False(t, DaemonRecordPingConfirmed(rec, ""))
	assert.True(t, StopTargetConfirmed(rec, ""))
}

func TestStopTargetConfirmedRejectsMismatchedV2(t *testing.T) {
	t.Parallel()
	pid := clitest.StartSleepProcess(t)
	identity, ok := daemon.ReadProcessIdentity(pid)
	require.True(t, ok)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	rec := daemon.RuntimeRecord{
		PID:               pid,
		Network:           daemon.NetworkTCP,
		Address:           "127.0.0.1:1",
		Service:           runtimestate.DaemonService,
		ProcessIdentityV2: clitest.MismatchedProcessIdentity(t, identity),
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(createTime, 10),
		},
	}

	assert.False(t, DaemonRecordPingConfirmed(rec, ""))
	assert.False(t, StopTargetConfirmed(rec, ""))
}

func TestStopTargetConfirmedMatchingPingRequiresIdentity(t *testing.T) {
	t.Parallel()
	endpoint := runtimetest.NewPingDaemonWithPID(t, os.Getpid())
	rec := daemon.RuntimeRecord{
		PID:               os.Getpid(),
		Network:           daemon.NetworkTCP,
		Address:           endpoint.Addr,
		Service:           runtimestate.DaemonService,
		ProcessIdentityV2: "future-v1:12345",
	}

	assert.True(t, DaemonRecordPingConfirmed(rec, ""))
	assert.False(t, StopTargetConfirmed(rec, ""),
		"a matching ping does not prove the PID identifies a local process")
}

func TestStopDaemonProcessForceKillsHungDaemonAfterClockStep(t *testing.T) {
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	pid, reaped := clitest.StartReapedTERMIgnoringProcess(t)
	identity, ok := daemon.ReadProcessIdentity(pid)
	require.True(t, ok)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	path, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:               pid,
		Network:           daemon.NetworkTCP,
		Address:           "127.0.0.1:1",
		ProcessIdentityV2: identity,
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(createTime+30000, 10),
		},
	})
	require.NoError(t, err)

	// The grace budget also bounds exit after SIGKILL. Allow the OS time to
	// schedule the child under race-detector CI load.
	require.NoError(t, StopDaemonProcess(runtimetest.OnlyLiveRuntimeRecord(t, dir), time.Second))
	<-reaped
	assert.False(t, daemon.ProcessAlive(pid))
	assert.NoFileExists(t, path)
}

func TestStopDaemonProcessMismatchedV2DoesNotSignal(t *testing.T) {
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	pid, reaped := clitest.StartReapedSleepProcess(t)
	identity, ok := daemon.ReadProcessIdentity(pid)
	require.True(t, ok)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	mismatched := clitest.MismatchedProcessIdentity(t, identity)
	path, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:               pid,
		Network:           daemon.NetworkTCP,
		Address:           "127.0.0.1:1",
		ProcessIdentityV2: mismatched,
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(createTime, 10),
		},
	})
	require.NoError(t, err)

	require.NoError(t, StopDaemonProcess(runtimetest.OnlyLiveRuntimeRecord(t, dir), 50*time.Millisecond))
	assert.True(t, daemon.ProcessAlive(pid))
	assert.NoFileExists(t, path)
	select {
	case <-reaped:
		assert.Fail(t, "mismatched v2 identity must not signal the process")
	default:
	}
}

func TestStopDaemonProcessUnknownV2DoesNotSignal(t *testing.T) {
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	pid, reaped := clitest.StartReapedSleepProcess(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	path, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:               pid,
		Network:           daemon.NetworkTCP,
		Address:           "127.0.0.1:1",
		ProcessIdentityV2: "future-v1:12345",
		Metadata: map[string]string{
			runtimestate.RuntimeCreateTime: strconv.FormatInt(createTime, 10),
		},
	})
	require.NoError(t, err)

	err = StopDaemonProcess(runtimetest.OnlyLiveRuntimeRecord(t, dir), 50*time.Millisecond)
	require.Error(t, err)
	require.ErrorContains(t, err, "identity")
	assert.True(t, daemon.ProcessAlive(pid))
	assert.FileExists(t, path)
	select {
	case <-reaped:
		assert.Fail(t, "unknown v2 identity must not signal the process")
	default:
	}
}

func TestStartupFallbackStopUsesDaemonIdentity(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	pid := clitest.StartSleepProcess(t)
	endpoint := runtimetest.NewPingDaemonWithPID(t, pid)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(
		t, dir, endpoint.Host, endpoint.Port, pid, strconv.FormatInt(createTime, 10),
	)

	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.Equal(t, pid, rt.Record.PID)
	assert.Empty(t, rt.Record.ProcessIdentity)
	assert.Empty(t, rt.Record.ProcessIdentityV2)
	assert.Equal(t, runtimestate.ProcessCreateTimeMatch, runtimestate.RuntimeRecordIdentityState(rt.Record))
}

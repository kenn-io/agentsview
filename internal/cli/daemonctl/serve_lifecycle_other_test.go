//go:build !linux

package daemonctl

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/kit/daemon"
)

func TestStopDaemonProcessHandlesUnknownIdentityAfterForceKill(
	t *testing.T,
) {
	clitest.RequirePOSIXSignals(t, "requires POSIX signals and signal-zero zombie liveness")
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	pid := startTERMIgnoringProcess(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	recorded := strconv.FormatInt(createTime, 10)
	path, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:      pid,
		Network:  daemon.NetworkTCP,
		Address:  "127.0.0.1:1",
		Metadata: map[string]string{runtimestate.RuntimeCreateTime: recorded},
	})
	require.NoError(t, err)
	rec := runtimetest.OnlyLiveRuntimeRecord(t, dir)

	identityCalls := 0
	identityState := func(got daemon.RuntimeRecord) runtimestate.ProcessCreateTimeState {
		assert.Equal(t, pid, got.PID)
		assert.Equal(t, recorded, got.Metadata[runtimestate.RuntimeCreateTime])
		identityCalls++
		if identityCalls <= 2 {
			return runtimestate.ProcessCreateTimeMatch
		}
		return runtimestate.ProcessCreateTimeUnknown
	}

	err = stopDaemonProcessWithIdentity(
		rec, 50*time.Millisecond, identityState,
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "identity")
	require.ErrorContains(t, err, "after force kill")
	assert.Equal(t, 3, identityCalls)
	assert.FileExists(t, path,
		"unknown post-kill identity must preserve the runtime record")
}

func TestStopDaemonProcessHandlesMatchedIdentityAfterForceKill(
	t *testing.T,
) {
	clitest.RequirePOSIXSignals(t, "requires POSIX signals and signal-zero zombie liveness")
	runtimetest.SetStartProbeTick(t, 10*time.Millisecond)
	dir := runtimetest.RuntimeTestDir(t)
	pid := startTERMIgnoringProcess(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok)
	recorded := strconv.FormatInt(createTime, 10)
	path, err := runtimetest.WriteRuntimeRecord(dir, daemon.RuntimeRecord{
		PID:      pid,
		Network:  daemon.NetworkTCP,
		Address:  "127.0.0.1:1",
		Metadata: map[string]string{runtimestate.RuntimeCreateTime: recorded},
	})
	require.NoError(t, err)
	rec := runtimetest.OnlyLiveRuntimeRecord(t, dir)

	identityCalls := 0
	identityState := func(got daemon.RuntimeRecord) runtimestate.ProcessCreateTimeState {
		assert.Equal(t, pid, got.PID)
		assert.Equal(t, recorded, got.Metadata[runtimestate.RuntimeCreateTime])
		identityCalls++
		return runtimestate.ProcessCreateTimeMatch
	}

	err = stopDaemonProcessWithIdentity(
		rec, 50*time.Millisecond, identityState,
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "still running after force kill")
	assert.Equal(t, 3, identityCalls,
		"identity must be confirmed before SIGTERM, before SIGKILL, and after SIGKILL")
	assert.FileExists(t, path,
		"surviving matched process must retain its ownership record")
}

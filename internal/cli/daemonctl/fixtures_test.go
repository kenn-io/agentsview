package daemonctl

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/kit/daemon"
)

func assertOpenWriteDBRefused(
	t *testing.T,
	cfg config.Config,
	wantSubstrings ...string,
) error {
	t.Helper()

	database, lock, err := OpenWriteDB(t.Context(), cfg)
	require.Error(t, err)
	require.Nil(t, database)
	require.Nil(t, lock)
	clitest.AssertErrorContainsAll(t, err, wantSubstrings...)
	return err
}

func daemonCommandTestDeps(t *testing.T) (*DaemonCommandDeps, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	out := new(bytes.Buffer)
	deps := DefaultDaemonCommandDeps()
	deps.PersistRuntime = func(context.Context, config.Config, *runtimestate.DaemonRuntime) error { return nil }
	deps.ResolveDataDir = func() (string, error) { return dir, nil }
	deps.MkdirAll = func(path string, mode os.FileMode) error {
		assert.Equal(t, dir, path)
		return nil
	}
	deps.LoadConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}, nil
	}
	deps.LoadReadOnlyConfig = deps.LoadConfig
	deps.AcquireLaunchLockWithError = func(string) (DaemonLaunchLock, bool, error) {
		return &clitest.DaemonLaunchLock{}, true, nil
	}
	deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return nil, nil }
	deps.StatusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return nil, nil }
	deps.IsStarting = func(context.Context, string) bool { return false }
	deps.ReadStartupState = func(string) *runtimestate.StartupState { return nil }
	deps.StartBackground = func(ctx context.Context,
		cfg config.Config, args []string, opts ServeReplacementOptions,
		policy BackgroundLaunchPolicy,
	) (BackgroundLaunchResult, error) {
		return BackgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 314},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true, LogPath: filepath.Join(dir, "serve.log"), ChildPID: 314,
		}, nil
	}
	deps.WaitContendedLaunch = func(context.Context, string) DaemonLaunchObservation {
		return DaemonLaunchObservation{LockHeld: true}
	}
	deps.StopTargetConfirmed = func(daemon.RuntimeRecord, string) bool { return true }
	deps.StopProcess = func(daemon.RuntimeRecord, time.Duration) error { return nil }
	deps.StopCaddy = func(io.Writer, daemon.RuntimeRecord) error { return nil }
	deps.ValidateConfig = func(config.Config) error { return nil }
	deps.CheckDataVersion = func(context.Context, string) error { return nil }
	deps.ProbeRecord = func(rec daemon.RuntimeRecord, _ string) (daemon.PingInfo, bool) {
		return daemon.PingInfo{PID: rec.PID}, true
	}
	deps.Now = func() time.Time { return time.Unix(200, 0) }
	return &deps, out
}

func executeDaemonCommand(
	t *testing.T, deps DaemonCommandDeps, out io.Writer, args ...string,
) error {
	t.Helper()
	cmd := NewDaemonCommandWithDeps(deps)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)
	return cmd.Execute()
}

// forbidStartBackgroundServeForTransport fails the test if the
// background-serve hook is invoked, with msg describing the violation.
func forbidStartBackgroundServeForTransport(t *testing.T, msg string) {
	t.Helper()
	stubStartBackgroundServeForTransport(t, func(
		context.Context, *config.Config, time.Duration, bool,
	) (*runtimestate.DaemonRuntime, error) {
		t.Helper()
		return nil, errors.New(msg)
	})
}

func requireOpenWriteDBForTest(
	t *testing.T,
	cfg config.Config,
) (*archivedb.DB, *runtimestate.WriteOwnerLock) {
	t.Helper()

	database, lock, err := OpenWriteDB(t.Context(), cfg)
	require.NoError(t, err)
	require.NotNil(t, database)
	require.NotNil(t, lock)
	return database, lock
}

// stubStartBackgroundServeForTransport swaps the background-serve hook
// for the test and restores the original on cleanup.
func stubStartBackgroundServeForTransport(
	t *testing.T,
	fn func(context.Context, *config.Config, time.Duration, bool) (*runtimestate.DaemonRuntime, error),
) {
	t.Helper()
	old := StartBackgroundServeForTransport
	StartBackgroundServeForTransport = fn
	t.Cleanup(func() { StartBackgroundServeForTransport = old })
}

// stubStopDaemonRuntimeForUpgrade swaps the upgrade-stop hook for the
// test and restores the original on cleanup.
func stubStopDaemonRuntimeForUpgrade(
	t *testing.T,
	fn func(context.Context, config.Config, *runtimestate.DaemonRuntime) error,
) {
	t.Helper()
	old := StopDaemonRuntimeForUpgrade
	StopDaemonRuntimeForUpgrade = fn
	t.Cleanup(func() { StopDaemonRuntimeForUpgrade = old })
}

// Package daemontest holds fixtures that need the daemon control package: seeded
// archives behind a running daemon, and stubs for starting and stopping one.
package daemontest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/daemon"
)

func DaemonCommandTestDeps(t *testing.T) (*daemonctl.DaemonCommandDeps, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	out := new(bytes.Buffer)
	deps := daemonctl.DefaultDaemonCommandDeps()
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
	deps.AcquireLaunchLockWithError = func(string) (daemonctl.DaemonLaunchLock, bool, error) {
		return &clitest.DaemonLaunchLock{}, true, nil
	}
	deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return nil, nil }
	deps.StatusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return nil, nil }
	deps.IsStarting = func(context.Context, string) bool { return false }
	deps.ReadStartupState = func(string) *runtimestate.StartupState { return nil }
	deps.StartBackground = func(ctx context.Context,
		cfg config.Config, args []string, opts daemonctl.ServeReplacementOptions,
		policy daemonctl.BackgroundLaunchPolicy,
	) (daemonctl.BackgroundLaunchResult, error) {
		return daemonctl.BackgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 314},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true, LogPath: filepath.Join(dir, "serve.log"), ChildPID: 314,
		}, nil
	}
	deps.WaitContendedLaunch = func(context.Context, string) daemonctl.DaemonLaunchObservation {
		return daemonctl.DaemonLaunchObservation{LockHeld: true}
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

func ExecuteDaemonCommand(
	t *testing.T, deps daemonctl.DaemonCommandDeps, out io.Writer, args ...string,
) error {
	t.Helper()
	cmd := daemonctl.NewDaemonCommandWithDeps(deps)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)
	return cmd.Execute()
}

// SeedSession opens the SQLite DB at dataDir/sessions.db, inserts
// one session with the given id+project (plus sane defaults), and
// closes the DB. Each subtest gets its own dataDir so parallel
// runs don't step on each other.
func SeedSession(t *testing.T, dataDir, id, project string) {
	t.Helper()
	SeedSessionWithOpts(t, dataDir, id, project, nil)
}

// SeedSessionWithOpts is like SeedSession but allows mutation of
// the db.Session before insert via the optional mut callback.
// Use this when a test needs to set signal counts or other
// non-default fields (e.g. ToolFailureSignalCount = 0 to
// exercise the --min-tool-failures flag's *int handling).
func SeedSessionWithOpts(
	t *testing.T, dataDir, id, project string,
	mut func(*db.Session),
) {
	t.Helper()
	SeedSessionsWithOpts(t, dataDir, clitest.SessionSeed{
		ID:      id,
		Project: project,
		Mut:     mut,
	})
}

func SeedSessionsWithOpts(t *testing.T, dataDir string, seeds ...clitest.SessionSeed) string {
	t.Helper()
	clitest.SeedSessionArchiveRows(t, dataDir, seeds...)
	return RegisterSQLiteDaemonRuntime(t, dataDir)
}

func RegisterSQLiteDaemonRuntime(t *testing.T, dataDir string) string {
	t.Helper()
	return RegisterSQLiteDaemonRuntimeWithEngine(t, dataDir, false)
}

func RegisterSQLiteDaemonRuntimeWithEngine(
	t *testing.T, dataDir string, writable bool,
) string {
	t.Helper()

	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	if cfg.DataDir != dataDir {
		cfg.DataDir = dataDir
		cfg.DBPath = clitest.SessionsDBPath(dataDir)
	}
	fixture, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	clitest.RecordFixtureInstallation(t, fixture)
	require.NoError(t, fixture.Close())
	database, err := daemonctl.OpenDB(t.Context(), cfg)
	require.NoError(t, err)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	cfg.Host = "127.0.0.1"
	cfg.Port = port
	cfg.WriteTimeout = 30 * time.Second
	var engine *agentsync.Engine
	if writable {
		engine = agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
			Ephemeral: true,
		})
	}
	srv := server.New(cfg, database, engine)
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Listener = ln
	ts.Start()
	t.Cleanup(func() {
		ts.Close()
		database.Close()
		runtimestate.RemoveDaemonRuntime(dataDir)
	})
	runtimetest.RegisterSyncRouteTestRuntime(t, dataDir, ts.URL)
	return ts.URL
}

// StubStartBackgroundServeForTransport swaps the background-serve hook
// for the test and restores the original on cleanup.
func StubStartBackgroundServeForTransport(
	t *testing.T,
	fn func(context.Context, *config.Config, time.Duration, bool) (*runtimestate.DaemonRuntime, error),
) {
	t.Helper()
	old := daemonctl.StartBackgroundServeForTransport
	daemonctl.StartBackgroundServeForTransport = fn
	t.Cleanup(func() { daemonctl.StartBackgroundServeForTransport = old })
}

// ForbidStartBackgroundServeForTransport fails the test if the
// background-serve hook is invoked, with msg describing the violation.
func ForbidStartBackgroundServeForTransport(t *testing.T, msg string) {
	t.Helper()
	StubStartBackgroundServeForTransport(t, func(
		context.Context, *config.Config, time.Duration, bool,
	) (*runtimestate.DaemonRuntime, error) {
		t.Helper()
		return nil, errors.New(msg)
	})
}

// StubStopDaemonRuntimeForUpgrade swaps the upgrade-stop hook for the
// test and restores the original on cleanup.
func StubStopDaemonRuntimeForUpgrade(
	t *testing.T,
	fn func(context.Context, config.Config, *runtimestate.DaemonRuntime) error,
) {
	t.Helper()
	old := daemonctl.StopDaemonRuntimeForUpgrade
	daemonctl.StopDaemonRuntimeForUpgrade = fn
	t.Cleanup(func() { daemonctl.StopDaemonRuntimeForUpgrade = old })
}

func AssertOpenWriteDBRefused(
	t *testing.T,
	cfg config.Config,
	wantSubstrings ...string,
) error {
	t.Helper()

	database, lock, err := daemonctl.OpenWriteDB(t.Context(), cfg)
	require.Error(t, err)
	require.Nil(t, database)
	require.Nil(t, lock)
	clitest.AssertErrorContainsAll(t, err, wantSubstrings...)
	return err
}

func RequireOpenWriteDB(
	t *testing.T,
	cfg config.Config,
) (*archivedb.DB, *runtimestate.WriteOwnerLock) {
	t.Helper()

	database, lock, err := daemonctl.OpenWriteDB(t.Context(), cfg)
	require.NoError(t, err)
	require.NotNil(t, database)
	require.NotNil(t, lock)
	return database, lock
}

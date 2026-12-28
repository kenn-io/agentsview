package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/daemon"
)

func TestServeDaemonReplacementDecisionAutoReplacesOlderRelease(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")

	decision := decideServeDaemonReplacement(t.Context(),
		config.Config{DataDir: dir}, serveReplacementOptions{},
	)

	require.NotNil(t, decision.Runtime)
	assert.Equal(t, serveReplacementAuto, decision.Action)
	assert.Contains(t, decision.Reason, "differs")
}

func TestPrepareForegroundServeDaemonAutoReplacesOlderDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"), runtimetest.WithRuntimeNoSync(true),
	))
	clitest.SetTestVersion(t, "v1.1.0-3-gabcdef")

	var stoppedPID int
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		assert.True(t, rt.NoSync)
		stoppedPID = rt.Record.PID
		runtimestate.RemoveDaemonRuntime(dir)
		return nil
	})

	cfg := config.Config{DataDir: dir}
	out := clitest.CaptureStdout(t, func() {
		cont, release, err := prepareForegroundServeDaemon(t.Context(),
			&cfg, serveReplacementOptions{},
		)
		t.Cleanup(release)
		require.NoError(t, err)
		assert.True(t, cont)
	})

	assert.False(t, cfg.NoSync)
	assert.Equal(t, os.Getpid(), stoppedPID)
	assert.Contains(t, out, "Replacing agentsview daemon")
	assert.Contains(t, out, "version 1.0.0")
	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
}

func TestPrepareForegroundServeDaemonMarksStartingBeforeStopping(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")

	var sawStarting bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		sawStarting = runtimestate.IsDaemonStarting(t.Context(), dir)
		runtimestate.RemoveDaemonRuntime(dir)
		return nil
	})

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	t.Cleanup(release)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })

	require.NoError(t, err)
	assert.True(t, cont)
	assert.True(t, sawStarting,
		"start marker must be visible before stopping old daemon")
	assert.True(t, runtimestate.IsDaemonStarting(t.Context(), dir),
		"replacement leaves marker held for runServe startup")
}

func TestPrepareForegroundServeDaemonRefusesReplacementWhenStartLockHeld(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimetest.HoldExternalDaemonStartLock(t, dir)

	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")
	forbidStopDaemonRuntimeForUpgrade(t,
		"foreground replacement must not stop without owning start lock")

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	t.Cleanup(release)

	assert.False(t, cont)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "startup")
	assert.NotNil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
}

func TestPrepareForegroundServeDaemonRefusesReplacementWhenBackgroundLaunchHeld(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, launchLock.Unlock()) })

	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")
	forbidStopDaemonRuntimeForUpgrade(t,
		"foreground replacement must not stop during background launch")

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	t.Cleanup(release)

	assert.False(t, cont)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "background")
	assert.NotNil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
}

func TestPrepareForegroundServeDaemonRefusesFreshStartWhenBackgroundLaunchHeld(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, launchLock.Unlock()) })

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	t.Cleanup(release)

	assert.False(t, cont)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "background")
	assert.False(t, runtimestate.IsDaemonStarting(t.Context(), dir))
}

func TestPrepareForegroundServeDaemonKeepsLaunchLockForStartAndRestart(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	t.Cleanup(release)

	require.NoError(t, err)
	assert.True(t, cont)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	if ok {
		require.NoError(t, launchLock.Unlock())
	}
	assert.False(t, ok,
		"foreground startup must hold launch lock until startup handoff")

	cont, adopted, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	require.NoError(t, err)
	require.True(t, cont)
	adopted()
	launchLock, ok = acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	require.NoError(t, launchLock.Unlock())
	release()
}

func TestRestartReleasesLaunchLockWhenNextCommandFails(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	release, err := acquireForegroundServeLaunchLock(config.Config{DataDir: dir})
	require.NoError(t, err)
	t.Cleanup(release)
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	calls := 0
	err = runServeLoop(t.Context(), config.Config{}, serveOptions{}, 0, func(context.Context, config.Config, serveOptions, int) error {
		calls++
		if calls == 1 {
			return &foregroundRestartError{args: []string{"serve"}, release: release}
		}
		return errors.New("replacement failed")
	})
	require.Error(t, err)
	lock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok, "failed replacement must release launch ownership")
	require.NoError(t, lock.Unlock())
}

// The replacement is rebuilt once the old server stops, so it starts with
// settings saved after the restart was accepted. If that rebuild fails, the
// plan checked at acceptance still starts the replacement.
func TestRestartStartsReplacementFromSettingsAtHandoff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replan   func(context.Context) (*foregroundRestartError, error)
		wantHost string
		wantArgs []string
	}{
		{
			name: "rebuilt settings",
			replan: func(context.Context) (*foregroundRestartError, error) {
				return &foregroundRestartError{args: []string{"serve", "--require-auth=true"}, cfg: config.Config{Host: "saved-after-accept"}}, nil
			},
			wantHost: "saved-after-accept",
			wantArgs: []string{"serve", "--require-auth=true"},
		},
		{
			name: "rebuild fails",
			replan: func(context.Context) (*foregroundRestartError, error) {
				return nil, errors.New("config became unreadable")
			},
			wantHost: "checked-at-accept",
			wantArgs: []string{"serve"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := os.Args
			t.Cleanup(func() { os.Args = args })
			released := 0
			var started config.Config
			calls := 0
			err := runServeLoop(t.Context(), config.Config{}, serveOptions{}, 0, func(_ context.Context, cfg config.Config, _ serveOptions, _ int) error {
				calls++
				if calls == 1 {
					return &foregroundRestartError{
						args: []string{"serve"}, release: func() { released++ },
						cfg: config.Config{Host: "checked-at-accept"}, replan: tc.replan,
					}
				}
				started = cfg
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantHost, started.Host)
			assert.Equal(t, tc.wantArgs, os.Args[1:])
			assert.Equal(t, 1, released, "launch ownership must be released once the replacement exits")
		})
	}
}

func TestRestartReleasesLaunchLockWhenCallerStops(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	release, err := acquireForegroundServeLaunchLock(config.Config{DataDir: dir})
	require.NoError(t, err)
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	err = runServeLoop(ctx, config.Config{}, serveOptions{}, 0, func(context.Context, config.Config, serveOptions, int) error {
		calls++
		if calls > 1 {
			return errors.New("replacement started after termination")
		}
		cancel()
		return &foregroundRestartError{args: []string{"serve"}, release: release}
	})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	lock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok, "termination must release restart ownership")
	require.NoError(t, lock.Unlock())
}

func TestPrepareForegroundServeDaemonBackgroundChildUsesParentLaunchLock(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, launchLock.Unlock()) })
	t.Setenv(runtimestate.BackgroundChildEnvVar, "1")

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	t.Cleanup(release)

	require.NoError(t, err)
	assert.True(t, cont)
}

func TestPrepareForegroundServeDaemonStopsUnderBackgroundLaunchLock(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")

	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		launchLock, ok := acquireBackgroundLaunchLock(dir)
		if ok {
			_ = launchLock.Unlock()
		}
		assert.False(t, ok,
			"foreground replacement stop must hold background launch lock")
		runtimestate.RemoveDaemonRuntime(dir)
		return nil
	})

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir}, serveReplacementOptions{},
	)
	t.Cleanup(release)

	require.NoError(t, err)
	assert.True(t, cont)
}

func TestPrepareForegroundServeDaemonKeepsLaunchLockThroughDBOpen(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	dbPath := filepath.Join(dir, "sessions.db")
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")

	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		runtimestate.RemoveDaemonRuntime(dir)
		return nil
	})

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir, DBPath: dbPath},
		serveReplacementOptions{},
	)
	t.Cleanup(release)

	require.NoError(t, err)
	assert.True(t, cont)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	if ok {
		require.NoError(t, launchLock.Unlock())
	}
	assert.False(t, ok,
		"foreground replacement must keep launch lock until startup handoff")

	database, writeLock, err := openWriteDB(
		t.Context(),
		config.Config{DataDir: dir, DBPath: dbPath},
	)
	require.NoError(t, err)
	require.NoError(t, writeLock.Close())
	require.NoError(t, database.Close())

	release()
	launchLock, ok = acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	require.NoError(t, launchLock.Unlock())
}

func TestPrepareForegroundServeDaemonTakesOverBackgroundDaemon(t *testing.T) {
	for _, idle := range []string{"5m", "0s"} {
		t.Run(idle, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
			host, port := runtimetest.PingServer(t)
			runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(host, port,
				clitest.WithRuntimeVersion("1.1.0"), clitest.WithRuntimeMetadata(runtimestate.RuntimePersistent, "false"),
				clitest.WithRuntimeMetadata(runtimestate.RuntimeIdleTimeout, idle),
			))
			clitest.SetTestVersion(t, "1.1.0")
			var stoppedPID int
			stubStopDaemonRuntimeForUpgrade(t, func(_ context.Context, _ config.Config, rt *runtimestate.DaemonRuntime) error {
				stoppedPID = rt.Record.PID
				runtimestate.RemoveDaemonRuntime(dir)
				return nil
			})
			cfg := config.Config{DataDir: dir}
			cont, release, err := prepareForegroundServeDaemon(t.Context(), &cfg, serveReplacementOptions{TakeOverBackground: true})
			t.Cleanup(release)
			require.NoError(t, err)
			assert.True(t, cont)
			assert.Equal(t, os.Getpid(), stoppedPID)
		})
	}
}

func TestPrepareForegroundServeDaemonRefusesDaemonPromotedDuringTakeover(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(host, port,
		clitest.WithRuntimeVersion("1.1.0"), clitest.WithRuntimeMetadata(runtimestate.RuntimePersistent, "false"),
		clitest.WithRuntimeMetadata(runtimestate.RuntimeIdleTimeout, "5m"),
	))
	clitest.SetTestVersion(t, "1.1.0")
	oldList := runtimestate.ListDaemonRuntimeRecords
	t.Cleanup(func() { runtimestate.ListDaemonRuntimeRecords = oldList })
	promoted := false
	runtimestate.ListDaemonRuntimeRecords = func(store runtimestate.DaemonRuntimeStore) ([]daemon.RuntimeRecord, error) {
		records, err := oldList(store)
		if !promoted && err == nil {
			promoted = true
			lock, ok := acquireBackgroundLaunchLock(dir)
			require.True(t, ok)
			require.NoError(t, runtimestate.PublishPersistentDaemon(dir))
			require.NoError(t, lock.Unlock())
		}
		return records, err
	}
	forbidStopDaemonRuntimeForUpgrade(t, "promoted daemon must remain running")

	cont, release, err := prepareForegroundServeDaemon(t.Context(), &config.Config{DataDir: dir}, serveReplacementOptions{TakeOverBackground: true})
	t.Cleanup(release)
	assert.True(t, promoted)
	assert.False(t, cont)
	require.ErrorContains(t, err, "agentsview already running at")
}

func TestPrepareForegroundServeDaemonRefusesCompatibleDaemon(t *testing.T) {
	for _, tc := range []struct {
		name, version, persistent, idle string
		takeOverBackground              bool
	}{
		{name: "persistent", persistent: "true", idle: "0s", takeOverBackground: true},
		{name: "newer background", version: "1.2.0", persistent: "false", idle: "5m", takeOverBackground: true},
		{name: "unknown lifetime", takeOverBackground: true},
		{name: "takeover not requested", persistent: "false", idle: "5m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			host, port := runtimetest.PingServer(t)
			v := tc.version
			if v == "" {
				v = "1.1.0"
			}
			record := runtimetest.DaemonRuntimeRecord(host, port, clitest.WithRuntimeVersion(v))
			if tc.persistent != "" {
				record.Metadata[runtimestate.RuntimePersistent] = tc.persistent
				record.Metadata[runtimestate.RuntimeIdleTimeout] = tc.idle
			}
			runtimetest.WriteRuntimeRecordFixture(t, dir, record)
			clitest.SetTestVersion(t, "1.1.0")
			forbidStopDaemonRuntimeForUpgrade(t, "daemon must be left running")
			cont, release, err := prepareForegroundServeDaemon(t.Context(), &config.Config{DataDir: dir}, serveReplacementOptions{TakeOverBackground: tc.takeOverBackground})
			t.Cleanup(release)
			assert.False(t, cont)
			require.ErrorContains(t, err, "agentsview already running at")
			assert.Contains(t, err.Error(), fmt.Sprintf("http://%s:%d", host, port))
		})
	}
}

func TestServeDaemonReplacementDecisionReplacesDifferentVersions(t *testing.T) {
	for _, tt := range []struct{ name, client, daemon string }{
		{"git describe", "v1.1.0-3-gabcdef", "v1.1.0-2-g123456"},
		{"non semver daemon", "1.1.0", "local-build"},
		{"development CLI", "dev", "1.0.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			host, port := runtimetest.PingServer(t)
			runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
				host, port, clitest.WithRuntimeVersion(tt.daemon),
			))
			clitest.SetTestVersion(t, tt.client)
			decision := decideServeDaemonReplacement(t.Context(),
				config.Config{DataDir: dir}, serveReplacementOptions{},
			)
			require.NotNil(t, decision.Runtime)
			assert.Equal(t, serveReplacementAuto, decision.Action)
			assert.Contains(t, decision.Reason, "differs")
		})
	}
}

func TestServeDaemonReplacementDoesNotDowngradeRelease(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.1.0"),
	))
	clitest.SetTestVersion(t, "1.0.0")
	decision := decideServeDaemonReplacement(t.Context(), config.Config{DataDir: dir}, serveReplacementOptions{})
	assert.Equal(t, serveReplacementUseExisting, decision.Action)
	decision = decideServeDaemonReplacement(t.Context(), config.Config{DataDir: dir}, serveReplacementOptions{Replace: true})
	assert.Equal(t, serveReplacementExplicit, decision.Action)
}

func TestPrepareForegroundServeDaemonReplaceStopsWritableDevConflict(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "dev")

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		stopped = true
		runtimestate.RemoveDaemonRuntime(dir)
		return nil
	})

	out := clitest.CaptureStdout(t, func() {
		cont, release, err := prepareForegroundServeDaemon(t.Context(),
			&config.Config{DataDir: dir},
			serveReplacementOptions{Replace: true},
		)
		t.Cleanup(release)
		require.NoError(t, err)
		assert.True(t, cont)
	})

	assert.True(t, stopped)
	assert.Contains(t, out, "Replacing agentsview daemon")
	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
}

func TestPrepareForegroundServeDaemonReplaceStopsConfirmedUnreachableDaemon(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	ln, port := clitest.FreeTCPListener(t)
	require.NoError(t, ln.Close())
	_, err := runtimestate.WriteDaemonRuntime(dir, "127.0.0.1", port, "1.0.0", false)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dir) })
	require.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir),
		"precondition: runtime record must be live but unprobeable")

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, port, rt.Port)
		assert.True(t, stopTargetConfirmed(rt.Record, ""))
		runtimestate.RemoveDaemonRuntime(dir)
		return nil
	})

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir},
		serveReplacementOptions{Replace: true},
	)
	t.Cleanup(release)

	require.NoError(t, err)
	assert.True(t, cont)
	assert.True(t, stopped)
}

func TestPrepareForegroundServeDaemonBackstopRefusesSecondWritableDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	dbPath := filepath.Join(dir, "sessions.db")
	firstHost, firstPort := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		firstHost, firstPort, clitest.WithRuntimeVersion("1.0.0"),
	))

	secondPID := clitest.StartSleepProcess(t)
	secondHost, secondPort := runtimetest.PingServer(t)
	_, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
		secondHost, secondPort,
		clitest.WithRuntimePID(secondPID),
		clitest.WithRuntimeVersion("1.0.0"),
	))
	require.NoError(t, err)
	clitest.SetTestVersion(t, "1.1.0")

	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		assert.Equal(t, os.Getpid(), rt.Record.PID)
		if rt.Record.SourcePath != "" {
			require.NoError(t, os.Remove(rt.Record.SourcePath))
		}
		return nil
	})

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir, DBPath: dbPath},
		serveReplacementOptions{},
	)
	t.Cleanup(release)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })

	require.NoError(t, err)
	assert.True(t, cont)
	database, lock, err := openWriteDB(
		t.Context(),
		config.Config{DataDir: dir, DBPath: dbPath},
	)
	require.Error(t, err)
	assert.Nil(t, database)
	assert.Nil(t, lock)
	assert.Contains(t, err.Error(), "owns the SQLite archive")
}

func TestPrepareForegroundServeDaemonReplaceChecksTooNewDatabaseBeforeStop(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	dbPath := filepath.Join(dir, "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, database.Close())

	futureVersion := db.CurrentDataVersion() + 10
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", futureVersion))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port,
		clitest.WithRuntimeVersion("9.9.9"),
		clitest.WithRuntimeMetadata(runtimestate.RuntimeDataVersion, strconv.Itoa(futureVersion)),
	))
	clitest.SetTestVersion(t, "dev")
	forbidStopDaemonRuntimeForUpgrade(t,
		"too-new database must be rejected before stop")

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir, DBPath: dbPath},
		serveReplacementOptions{Replace: true},
	)
	t.Cleanup(release)

	assert.False(t, cont)
	require.Error(t, err)
	assert.True(t, db.IsDataVersionTooNew(err))
	rt, compatErr := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	require.Error(t, compatErr)
	assert.False(t, runtimestate.IsDaemonStarting(t.Context(), dir),
		"failed precheck must not leave start marker held")
}

func TestPrepareForegroundServeDaemonReplaceChecksDatabaseEvenWithCurrentRuntimeData(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	dbPath := filepath.Join(dir, "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, database.Close())

	futureVersion := db.CurrentDataVersion() + 10
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", futureVersion))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port,
		clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "dev")
	forbidStopDaemonRuntimeForUpgrade(t,
		"too-new database must be rejected before stop")

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir, DBPath: dbPath},
		serveReplacementOptions{Replace: true},
	)
	t.Cleanup(release)

	assert.False(t, cont)
	require.Error(t, err)
	assert.True(t, db.IsDataVersionTooNew(err))
	assert.NotNil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
	assert.False(t, runtimestate.IsDaemonStarting(t.Context(), dir))
}

func TestPrepareForegroundServeDaemonRejectsArchiveUpgradedBeforeReplacement(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	dbPath := filepath.Join(dir, "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, database.Close())
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(host, port, clitest.WithRuntimeVersion("1.0.0")))
	clitest.SetTestVersion(t, "1.1.0")
	oldList := runtimestate.ListDaemonRuntimeRecords
	t.Cleanup(func() { runtimestate.ListDaemonRuntimeRecords = oldList })
	reads := 0
	runtimestate.ListDaemonRuntimeRecords = func(store runtimestate.DaemonRuntimeStore) ([]daemon.RuntimeRecord, error) {
		reads++
		if reads == 2 {
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", db.CurrentDataVersion()+10))
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			_, err = runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(host, port,
				clitest.WithRuntimeVersion("9.9.9"), clitest.WithRuntimeMetadata(runtimestate.RuntimeDataVersion, strconv.Itoa(db.CurrentDataVersion()+10)),
			))
			require.NoError(t, err)
		}
		return oldList(store)
	}
	forbidStopDaemonRuntimeForUpgrade(t, "newer archive must be rejected before stop")

	cont, release, err := prepareForegroundServeDaemon(t.Context(), &config.Config{DataDir: dir, DBPath: dbPath}, serveReplacementOptions{Replace: true})
	t.Cleanup(release)
	assert.False(t, cont)
	require.Error(t, err)
	assert.True(t, db.IsDataVersionTooNew(err))
	lock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok, "rejection must release launch lock")
	require.NoError(t, lock.Unlock())
}

func TestPrepareForegroundServeDaemonAutoReplaceChecksTooNewDatabaseBeforeStop(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	dbPath := filepath.Join(dir, "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, database.Close())

	futureVersion := db.CurrentDataVersion() + 10
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", futureVersion))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port,
		clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")
	forbidStopDaemonRuntimeForUpgrade(t,
		"too-new database must be rejected before auto replacement stop")

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir, DBPath: dbPath},
		serveReplacementOptions{},
	)
	t.Cleanup(release)

	assert.False(t, cont)
	require.Error(t, err)
	assert.True(t, db.IsDataVersionTooNew(err))
	assert.NotNil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
	assert.False(t, runtimestate.IsDaemonStarting(t.Context(), dir))
}

func TestPrepareForegroundServeDaemonReplaceLeavesReadOnlyDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port,
		runtimetest.WithRuntimeReadOnly(true),
		runtimetest.WithRuntimeAPIVersion(0),
	))
	forbidStopDaemonRuntimeForUpgrade(t, "read-only daemon must not be stopped")

	cont, release, err := prepareForegroundServeDaemon(t.Context(),
		&config.Config{DataDir: dir},
		serveReplacementOptions{Replace: true},
	)
	t.Cleanup(release)

	require.NoError(t, err)
	assert.True(t, cont)
	rt, compatErr := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	require.Error(t, compatErr)
}

func TestServeDaemonReplacementDecisionReplaceOverridesForwardData(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port,
		clitest.WithRuntimeVersion("9.9.9"),
		clitest.WithRuntimeMetadata(runtimestate.RuntimeDataVersion,
			strconv.Itoa(db.CurrentDataVersion()+1)),
	))
	clitest.SetTestVersion(t, "dev")

	decision := decideServeDaemonReplacement(t.Context(),
		config.Config{DataDir: dir},
		serveReplacementOptions{Replace: true},
	)

	assert.Equal(t, serveReplacementExplicit, decision.Action)
	require.Error(t, decision.CompatibilityErr)
}

func TestServeDaemonReplacementDecisionIgnoresReadOnlyDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port,
		runtimetest.WithRuntimeReadOnly(true),
		runtimetest.WithRuntimeAPIVersion(0),
	))

	decision := decideServeDaemonReplacement(t.Context(),
		config.Config{DataDir: dir},
		serveReplacementOptions{Replace: true},
	)

	assert.Equal(t, serveReplacementNone, decision.Action)
	assert.Nil(t, decision.Runtime)
}

func TestServeDaemonReplacementLinesIncludeRuntimeDetails(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		host, port, clitest.WithRuntimeVersion("1.0.0"),
	))
	clitest.SetTestVersion(t, "1.1.0")

	decision := decideServeDaemonReplacement(t.Context(),
		config.Config{DataDir: dir},
		serveReplacementOptions{Replace: true},
	)
	lines := strings.Join(serveDaemonReplacementLines(decision), "\n")

	assert.Contains(t, lines, "will replace")
	assert.Contains(t, lines, "http://")
	assert.Contains(t, lines, "pid")
	assert.Contains(t, lines, "daemon version")
	assert.Contains(t, lines, "binary version")
	assert.Contains(t, lines, "API version")
	assert.Contains(t, lines, "data version")
	assert.Contains(t, lines, "agentsview daemon stop")
}

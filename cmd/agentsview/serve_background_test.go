package main

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/daemon"
)

func TestServeBackgroundChildArgsRemovesBackgroundFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "bare flag",
			args: []string{"serve", "--background", "--port", "0"},
			want: []string{"serve", "--port", "0"},
		},
		{
			name: "explicit port equals form",
			args: []string{"serve", "--background", "--replace", "--port=9000"},
			want: []string{"serve", "--port=9000"},
		},
		{
			name: "explicit port separate value",
			args: []string{"serve", "--background", "--port", "9000"},
			want: []string{"serve", "--port", "9000"},
		},
		{
			name: "omitted port stays omitted",
			args: []string{"serve", "--background", "--replace"},
			want: []string{"serve"},
		},
		{
			name: "equals form",
			args: []string{"serve", "--background=true", "--host", "0.0.0.0"},
			want: []string{"serve", "--host", "0.0.0.0"},
		},
		{
			// The legacy normalizer rewrites -background to --background
			// before Cobra parses, so the raw child args still carry the
			// single-dash form. It must be stripped too, or the child
			// re-backgrounds itself in an unbounded loop.
			name: "legacy single-dash flag",
			args: []string{"serve", "-background", "--port", "0"},
			want: []string{"serve", "--port", "0"},
		},
		{
			name: "legacy single-dash equals form",
			args: []string{"serve", "-background=true", "--port", "0"},
			want: []string{"serve", "--port", "0"},
		},
		{
			name: "keeps similarly named flags",
			args: []string{
				"serve",
				"--public-url",
				"https://viewer.example.test/background",
			},
			want: []string{
				"serve",
				"--public-url",
				"https://viewer.example.test/background",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, serveBackgroundChildArgs(tt.args))
		})
	}
}

func TestServeBackgroundChildArgsRemovesReplaceFlag(t *testing.T) {
	t.Parallel()
	got := serveBackgroundChildArgs([]string{
		"serve", "--background", "--replace", "--port", "0",
	})
	assert.Equal(t, []string{"serve", "--port", "0"}, got)

	got = serveBackgroundChildArgs([]string{
		"serve", "-background=true", "-replace=true", "--host", "127.0.0.1",
	})
	assert.Equal(t, []string{"serve", "--host", "127.0.0.1"}, got)
}

func TestRunServeBackgroundReplaceOverridesDevRefusal(t *testing.T) {
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		host, port, withRuntimeVersion("1.0.0"),
	))
	setTestVersion(t, "dev")

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, "1.0.0", rt.Record.Version)
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		assert.NotContains(t, arguments, "--replace")
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "dev", false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background", "--replace"},
		serveReplacementOptions{Replace: true},
	)

	assert.True(t, stopped)
}

func TestRunServeBackgroundGeneratesAuthTokenForRemoteSync(t *testing.T) {
	dir := testDataDir(t)
	host, port := testPingServer(t)
	var gotCfg config.Config

	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(ctx context.Context,
		cfg config.Config, _ []string,
	) (*exec.Cmd, string, error) {
		gotCfg = cfg
		_, err := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background"},
		serveReplacementOptions{},
	)

	require.NotEmpty(t, gotCfg.AuthToken)
	assert.False(t, gotCfg.RequireAuth)
	data, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `auth_token = "`)
}

func TestRunServeBackgroundStreamsStartupProgressUntilReady(t *testing.T) {
	oldStart := startServeBackgroundForRun
	startServeBackgroundForRun = func(_ context.Context,
		_ config.Config, _ []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		assert.False(t, policy.Attached,
			"serve --background must retain its inactivity timeout")
		require.NotNil(t, policy.OnProgress)
		policy.OnProgress(&startupState{Phase: "opening database"}, 2*time.Second)
		policy.OnProgress(&startupState{
			Phase: "initial sync", Detail: "local: 120/450 sessions (27%)",
		}, 6*time.Second)
		return backgroundLaunchResult{
			Runtime: &DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 92},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true, childPID: 92, LogPath: "/data/serve.log",
		}, nil
	}
	t.Cleanup(func() { startServeBackgroundForRun = oldStart })

	out := captureStdout(t, func() {
		runServeBackground(t.Context(),
			config.Config{DataDir: t.TempDir()},
			[]string{"serve", "--background"},
			serveReplacementOptions{},
		)
	})

	assert.Equal(t,
		"  opening database (2s)\n"+
			"  initial sync: local: 120/450 sessions (27%) (6s)\n"+
			"agentsview running at http://127.0.0.1:8080 (pid 92)\n"+
			"Logs: /data/serve.log\n",
		out,
	)
}

func TestRunServeBackgroundReplaceWaitsForExternalStartLock(t *testing.T) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	oldEndpoint, oldProbed := newPingDaemonWithProbeSignal(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		oldEndpoint.Host, oldEndpoint.Port, withRuntimeVersion("1.0.0"),
	))
	setTestVersion(t, "dev")
	unlockStart := holdExternalDaemonStartLock(t, dir)

	forbidStopDaemonRuntimeForUpgrade(t,
		"background replacement must not stop while foreground owns start lock")
	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("background replacement must not spawn while waiting on foreground")
	}
	t.Cleanup(func() { startServeBackgroundProcessForRun = oldStart })

	newHost, newPort := testPingServer(t)
	published := make(chan error, 1)
	go func() {
		select {
		case <-oldProbed:
		case <-time.After(2 * time.Second):
			published <- errors.New("old daemon was not probed")
			return
		}
		published <- publishDaemonRuntimeAndUnlockWhenVisible(
			t, dir, newHost, newPort, "dev", unlockStart,
		)
	}()

	out := captureStdout(t, func() {
		runServeBackground(t.Context(),
			config.Config{DataDir: dir},
			[]string{"serve", "--background", "--replace"},
			serveReplacementOptions{Replace: true},
		)
	})

	require.NoError(t, <-published)
	assert.Contains(t, out, "agentsview already running at")
	assert.Contains(t, out, fmt.Sprintf(":%d", newPort))
}

func publishDaemonRuntimeAndUnlockWhenVisible(
	t *testing.T, dataDir, host string, port int, version string, unlock func(),
) error {
	t.Helper()
	err := publishDaemonRuntimeWhenVisible(t, dataDir, host, port, version)
	unlock()
	return err
}

func unlockAfterBackgroundProbe(t *testing.T, unlock func()) {
	t.Helper()
	runAfterBackgroundProbe(t, unlock)
}

func runAfterBackgroundProbe(t *testing.T, action func()) {
	t.Helper()
	probed := make(chan struct{})
	var once sync.Once
	old := backgroundServeProbeHook
	backgroundServeProbeHook = func() { once.Do(func() { close(probed) }) }
	t.Cleanup(func() { backgroundServeProbeHook = old })
	go func() {
		<-probed
		action()
	}()
}

func publishDaemonRuntimeWhenVisible(
	t *testing.T, dataDir, host string, port int, version string,
) error {
	t.Helper()
	RemoveDaemonRuntime(dataDir)
	_, err := WriteDaemonRuntime(dataDir, host, port, version, false)
	if err != nil {
		return err
	}
	if assert.Eventually(t, func() bool {
		rt := FindDaemonRuntime(t.Context(), dataDir)
		return rt != nil && !rt.ReadOnly && rt.Port == port
	}, 2*time.Second, 10*time.Millisecond) {
		return nil
	}
	return fmt.Errorf(
		"published daemon runtime %s:%d was not visible",
		host, port,
	)
}

func TestRunServeBackgroundReplaceContinuesAfterExternalStartupAbort(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	oldHost, oldPort := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		oldHost, oldPort, withRuntimeVersion("1.0.0"),
	))
	setTestVersion(t, "dev")
	unlockStart := holdExternalDaemonStartLock(t, dir)

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, "1.0.0", rt.Record.Version)
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		assert.NotContains(t, arguments, "--replace")
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "dev", false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	released := make(chan struct{})
	unlockAfterBackgroundProbe(t, func() {
		unlockStart()
		close(released)
	})

	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background", "--replace"},
		serveReplacementOptions{Replace: true},
	)

	<-released
	assert.True(t, stopped)
}

func TestRunServeBackgroundReplaceKeepsSameVersionTargetAfterStartupAbort(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	oldHost, oldPort := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		oldHost, oldPort, withRuntimeVersion("1.0.0"),
	))
	setTestVersion(t, "1.0.0")
	unlockStart := holdExternalDaemonStartLock(t, dir)

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, oldPort, rt.Port)
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		assert.NotContains(t, arguments, "--replace")
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "1.0.0", false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	released := make(chan struct{})
	unlockAfterBackgroundProbe(t, func() {
		unlockStart()
		close(released)
	})

	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background", "--replace"},
		serveReplacementOptions{Replace: true},
	)

	<-released
	assert.True(t, stopped)
}

func TestRunServeBackgroundReplaceKeepsUnresponsiveTargetAfterStartupAbort(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	ln, oldPort := freeTCPListener(t)
	require.NoError(t, ln.Close())
	_, err := WriteDaemonRuntime(dir, "127.0.0.1", oldPort, "1.0.0", false)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })
	require.Nil(t, FindDaemonRuntime(t.Context(), dir),
		"precondition: runtime record must be live but unprobeable")
	setTestVersion(t, "1.0.0")
	unlockStart := holdExternalDaemonStartLock(t, dir)

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, oldPort, rt.Port)
		assert.True(t, stopTargetConfirmed(rt.Record, ""))
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		assert.NotContains(t, arguments, "--replace")
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "1.0.0", false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	released := make(chan struct{})
	unlockAfterBackgroundProbe(t, func() {
		unlockStart()
		close(released)
	})

	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background", "--replace"},
		serveReplacementOptions{Replace: true},
	)

	<-released
	assert.True(t, stopped)
}

func TestRunServeBackgroundRejectsTooNewDatabaseBeforeStop(t *testing.T) {
	dir := runtimeTestDir(t)
	dbPath := writeTooNewSQLiteDB(t, dir)

	stopMarker := filepath.Join(dir, "stop-called")
	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=TestRunServeBackgroundRejectsTooNewDatabaseBeforeStopHelper",
		"--",
	)
	cmd.Env = append(
		os.Environ(),
		"AGENTSVIEW_BACKGROUND_TOO_NEW_HELPER=1",
		"AGENTSVIEW_BACKGROUND_TOO_NEW_DIR="+dir,
		"AGENTSVIEW_BACKGROUND_TOO_NEW_DB="+dbPath,
		"AGENTSVIEW_BACKGROUND_TOO_NEW_MARKER="+stopMarker,
	)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "helper should fatal on too-new database\n%s", out)
	assert.Contains(t, string(out), "database data version")
	assert.NoFileExists(t, stopMarker,
		"too-new database must be rejected before stop")
	runtimeFiles, err := filepath.Glob(filepath.Join(config.RuntimeDir(dir), "daemon.*.json"))
	require.NoError(t, err)
	assert.Len(t, runtimeFiles, 1,
		"old daemon runtime should remain when preflight fails")
}

func TestStartServeBackgroundRejectsMultipleWritableDaemons(t *testing.T) {
	requirePOSIXSignals(t, "requires long-lived child processes")
	dir := runtimeTestDir(t)
	setTestVersion(t, "1.0.0")
	host, port := testPingServer(t)
	pids := []int{os.Getpid(), startSleepProcess(t)}
	_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
		host, port, withRuntimePID(pids[0]), withRuntimeVersion("1.0.0"),
	))
	require.NoError(t, err)
	_, err = writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
		"127.0.0.1", 9101, withRuntimePID(pids[1]),
	))
	require.NoError(t, err)

	result, err := startServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background"},
		serveReplacementOptions{},
		backgroundLaunchPolicy{ConfigOnly: true, Operation: "daemon start"},
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "multiple writable agentsview daemons")
	require.ErrorContains(t, err, strconv.Itoa(pids[0]))
	require.ErrorContains(t, err, strconv.Itoa(pids[1]))
	assert.False(t, result.Started)
	assert.Nil(t, result.Runtime)
}

func TestStartServeBackgroundCountsAuthenticatedLegacyWriterForUniqueness(
	t *testing.T,
) {
	requirePOSIXSignals(t, "requires a long-lived child process")
	dir := runtimeTestDir(t)
	setTestVersion(t, "1.0.0")
	const token = "uniqueness-secret"
	_, legacyPath := writeAuthenticatedProbeableLegacyRuntime(
		t, dir, token, legacyStateFile{Version: "1.0.0"},
	)
	secondPID := startSleepProcess(t)
	_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
		"127.0.0.1", 9102, withRuntimePID(secondPID),
	))
	require.NoError(t, err)

	result, err := startServeBackground(t.Context(),
		config.Config{DataDir: dir, AuthToken: token},
		[]string{"serve", "--background"},
		serveReplacementOptions{},
		backgroundLaunchPolicy{ConfigOnly: true, Operation: "daemon start"},
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "multiple writable agentsview daemons")
	require.ErrorContains(t, err, strconv.Itoa(os.Getpid()))
	require.ErrorContains(t, err, strconv.Itoa(secondPID))
	assert.False(t, result.Started)
	assert.Nil(t, result.Runtime)
	assertPathRemoved(t, legacyPath, "authenticated legacy state should migrate")
}

func TestStartServeBackgroundValidatesConfigBeforeReplacementStop(t *testing.T) {
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)
	setTestVersion(t, "1.1.0")

	stopCalls := 0
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, _ *DaemonRuntime,
	) error {
		stopCalls++
		RemoveDaemonRuntime(dir)
		return nil
	})
	startCalls := 0
	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		startCalls++
		return nil, "test.log", errors.New("replacement child started")
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	result, err := startServeBackground(t.Context(),
		config.Config{DataDir: dir, Host: "0.0.0.0"},
		[]string{"serve", "--background"},
		serveReplacementOptions{},
		backgroundLaunchPolicy{ConfigOnly: true, Operation: "daemon start"},
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "require_auth")
	assert.Zero(t, stopCalls, "invalid config must preserve the incumbent")
	assert.Zero(t, startCalls, "invalid config must not launch a child")
	assert.False(t, result.Started)
	require.NotNil(t, FindDaemonRuntime(t.Context(), dir),
		"incumbent runtime must remain discoverable")
}

func TestRunServeBackgroundRejectsTooNewDatabaseBeforeStopHelper(t *testing.T) {
	if os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_HELPER") != "1" {
		return
	}

	dir := os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_DIR")
	dbPath := os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_DB")
	stopMarker := os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_MARKER")
	require.NotEmpty(t, dir)
	require.NotEmpty(t, dbPath)
	require.NotEmpty(t, stopMarker)

	host, port := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)

	stopDaemonRuntimeForUpgrade = func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		require.NotNil(t, rt)
		require.NoError(t, os.WriteFile(stopMarker, []byte("stop"), 0o600))
		if rt.Record.SourcePath != "" {
			_ = os.Remove(rt.Record.SourcePath)
		}
		return nil
	}
	startServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("start should not run")
	}

	runServeBackground(t.Context(),
		config.Config{DataDir: dir, DBPath: dbPath},
		[]string{"serve", "--background", "--replace"},
		serveReplacementOptions{Replace: true},
	)
}

func TestServeBackgroundReplaceCommandUsesParentReplacementUnderLaunchLock(
	t *testing.T,
) {
	dir := testDataDir(t)
	host, port := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)
	setTestVersion(t, "1.0.0")

	oldArgs := os.Args
	os.Args = []string{
		"agentsview", "serve", "--background", "--replace", "--port", "0",
		"--base-path", "/av",
	}
	t.Cleanup(func() { os.Args = oldArgs })

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		require.NotNil(t, rt)
		lock, ok := acquireBackgroundLaunchLock(dir)
		if ok {
			_ = lock.Unlock()
		}
		assert.False(t, ok,
			"background replacement stop must run under launch lock")
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForRun
	var gotArgs []string
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		gotArgs = append([]string(nil), arguments...)
		assert.NotContains(t, arguments, "--replace")
		assert.NotContains(t, arguments, "--background")
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "1.0.0", false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	_, err = executeCommand(
		newRootCommand(), "serve", "--background", "--replace", "--port", "0",
		"--base-path", "/av",
	)

	require.NoError(t, err)
	assert.True(t, stopped)
	assert.Equal(t, []string{"serve", "--port", "0", "--base-path", "/av"}, gotArgs)
}

func TestServeCommandParsesBackgroundFlag(t *testing.T) {
	dataDir := testDataDir(t)

	cmd := newServeCommand()
	require.NoError(t, cmd.Flags().Parse([]string{"--background", "--port", "9090"}))
	got, err := cmd.Flags().GetBool("background")
	require.NoError(t, err)
	assert.True(t, got)

	cfg := cli.MustLoadConfig(cmd)
	assert.Equal(t, 9090, cfg.Port)
	assert.Equal(t, filepath.Join(dataDir, "sessions.db"), cfg.DBPath)
}

func TestServeBackgroundArgsWithNoSyncKeepsExplicitFalse(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{
			name: "long false",
			args: []string{"serve", "--no-sync=false"},
		},
		{
			name: "legacy false",
			args: []string{"serve", "-no-sync=false"},
		},
		{
			name: "numeric false",
			args: []string{"serve", "--no-sync=0"},
		},
		{
			name: "short false",
			args: []string{"serve", "--no-sync=f"},
		},
		{
			name: "upper short false",
			args: []string{"serve", "--no-sync=F"},
		},
		{
			name: "upper false",
			args: []string{"serve", "--no-sync=FALSE"},
		},
		{
			name: "title false",
			args: []string{"serve", "--no-sync=False"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.args, serveBackgroundArgsWithNoSync(tt.args, true))
		})
	}
}

func TestEnsureBackgroundServeExistingDaemon(t *testing.T) {
	t.Parallel()
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, host, port, "test", false)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(
		t.Context(), &cfg, time.Second, true,
	)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, host, rt.Host)
	assert.Equal(t, port, rt.Port)
}

func TestEnsureBackgroundServeCancellationLeavesChildRunning(t *testing.T) {
	dir := testDataDir(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	oldStart := startServeBackgroundProcessForEnsure
	var child *exec.Cmd
	startServeBackgroundProcessForEnsure = func(context.Context, config.Config, []string) (*exec.Cmd, string, error) {
		child = exec.CommandContext(t.Context(), "sleep", "60")
		configureServeBackgroundCommand(child)
		require.NoError(t, child.Start())
		cancel()
		return child, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStart
		if child != nil && child.Process != nil {
			_ = child.Process.Kill()
		}
	})
	_, err := ensureBackgroundServe(ctx, &config.Config{DataDir: dir}, time.Second, true)
	require.ErrorContains(t, err, "wait canceled")
	assert.Contains(t, err.Error(), "child continues running")
	assert.True(t, daemon.ProcessAlive(child.Process.Pid))
}

func TestEnsureBackgroundServeRefusesWhenWriteLockHeldWithoutDaemon(t *testing.T) {
	dir := testDataDir(t)
	holdWriteOwnerLockForTest(t, dir)
	oldStart := startServeBackgroundProcessForEnsure
	started := false
	startServeBackgroundProcessForEnsure = func(context.Context, config.Config, []string) (*exec.Cmd, string, error) {
		started = true
		return nil, "", errors.New("unexpected spawn")
	}
	t.Cleanup(func() { startServeBackgroundProcessForEnsure = oldStart })

	rt, err := ensureBackgroundServe(
		t.Context(), &config.Config{DataDir: dir}, time.Second, false,
	)

	require.Error(t, err)
	assert.Nil(t, rt)
	assert.False(t, started, "must not spawn a server that cannot open the archive")
	var held writeOwnerLockHeldError
	require.ErrorAs(t, err, &held)
	assert.ErrorContains(t, err, "cannot auto-start")
}

func TestExternalServeStartupWaitReportsContinuingWork(t *testing.T) {
	dir := runtimeTestDir(t)
	holdExternalDaemonStartLock(t, dir)
	setStartProbeTickForTest(t, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// Each snapshot gets a strictly later UpdatedAt regardless of the
	// platform's wall-clock resolution.
	base := time.Now()
	var ticks time.Duration
	writer := newStartupStateWriter(dir, func() time.Time {
		ticks += time.Millisecond
		return base.Add(ticks)
	})
	writer.SetPhase("initial sync")
	// The starting daemon publishes progress before every probe. Writing from
	// the probe hook keeps the writer and the wait in lockstep: a goroutine
	// writing on its own ticker shares this process's scheduler, so a stall
	// longer than the inactivity limit would freeze both and end the wait
	// even though progress never stopped.
	var probes int
	old := backgroundServeProbeHook
	backgroundServeProbeHook = func() {
		probes++
		writer.SetPhase("initial sync " + strconv.Itoa(probes))
	}
	t.Cleanup(func() { backgroundServeProbeHook = old })
	output := captureStderr(t, func() {
		_, waited, err := waitForExternalServeStartup(ctx, dir, "", 500*time.Millisecond) //nolint:kennlint // deadlinetest: absence check; continuing startup progress must keep the inactivity deadline from ending the wait
		assert.True(t, waited)
		assert.ErrorIs(t, err, context.DeadlineExceeded, "active work must outlive the inactivity limit")
	})
	assert.Contains(t, output, "initial sync")
}

func TestEnsureBackgroundServeGeneratesAuthTokenForRemoteSync(t *testing.T) {
	dir := testDataDir(t)
	host, port := testPingServer(t)
	var gotCfg config.Config

	oldStartProcess := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(ctx context.Context,
		cfg config.Config, _ []string,
	) (*exec.Cmd, string, error) {
		gotCfg = cfg
		requireWriteOwnerLockReleased(t, dir,
			"the probe must release the write lock before spawning")
		_, err := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
		if err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStartProcess
		RemoveDaemonRuntime(dir)
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)

	require.NoError(t, err)
	require.NotNil(t, rt)
	require.NotEmpty(t, gotCfg.AuthToken)
	assert.Equal(t, gotCfg.AuthToken, cfg.AuthToken)
	assert.False(t, gotCfg.RequireAuth)
	data, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `auth_token = "`)
}

func TestEnsureBackgroundServeChecksTooNewDatabaseBeforeReplacingCompatibleDaemon(
	t *testing.T,
) {
	dir := runtimeTestDir(t)
	dbPath := writeTooNewSQLiteDB(t, dir)
	host, port := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)
	setTestVersion(t, "1.1.0")

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(context.Context,
		config.Config, *DaemonRuntime,
	) error {
		stopped = true
		RemoveDaemonRuntime(dir)
		return nil
	})
	oldStartProcess := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("start should not run")
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStartProcess
		RemoveDaemonRuntime(dir)
	})

	cfg := config.Config{DataDir: dir, DBPath: dbPath}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)

	require.Error(t, err)
	assert.True(t, db.IsDataVersionTooNew(err))
	assert.Nil(t, rt)
	assert.False(t, stopped)
	assert.NotNil(t, FindDaemonRuntime(t.Context(), dir))
}

func TestEnsureBackgroundServeChecksTooNewDatabaseBeforeReplacingIncompatibleDaemon(
	t *testing.T,
) {
	dir := runtimeTestDir(t)
	dbPath := writeTooNewSQLiteDB(t, dir)
	host, port := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		host, port,
		withRuntimeVersion("1.0.0"),
		withRuntimeAPIVersion(0),
	))
	setTestVersion(t, "1.1.0")

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(context.Context,
		config.Config, *DaemonRuntime,
	) error {
		stopped = true
		RemoveDaemonRuntime(dir)
		return nil
	})
	oldStartProcess := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("start should not run")
	}
	t.Cleanup(func() { startServeBackgroundProcessForEnsure = oldStartProcess })

	cfg := config.Config{DataDir: dir, DBPath: dbPath}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)

	require.Error(t, err)
	assert.True(t, db.IsDataVersionTooNew(err))
	assert.Nil(t, rt)
	assert.False(t, stopped)
	found, compatErr := FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, found)
	require.Error(t, compatErr)
}

func TestEnsureBackgroundServeReplacementWaitsForExternalStartLock(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	tests := []struct {
		name         string
		writeRuntime func(t *testing.T, dir, host string, port int)
	}{
		{
			name: "compatible older daemon",
			writeRuntime: func(t *testing.T, dir, host string, port int) {
				t.Helper()
				_, err := WriteDaemonRuntime(dir, host, port, "1.0.0", false)
				require.NoError(t, err)
				t.Cleanup(func() { RemoveDaemonRuntime(dir) })
			},
		},
		{
			name: "incompatible older daemon",
			writeRuntime: func(t *testing.T, dir, host string, port int) {
				t.Helper()
				writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
					host, port,
					withRuntimeVersion("1.0.0"),
					withRuntimeAPIVersion(0),
				))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimeTestDir(t)
			oldHost, oldPort := testPingServer(t)
			tt.writeRuntime(t, dir, oldHost, oldPort)
			setTestVersion(t, "1.1.0")
			unlockStart := holdExternalDaemonStartLock(t, dir)

			forbidStopDaemonRuntimeForUpgrade(t,
				"auto-start replacement must not stop while foreground owns start lock")
			oldStart := startServeBackgroundProcessForEnsure
			startServeBackgroundProcessForEnsure = func(context.Context,
				config.Config, []string,
			) (*exec.Cmd, string, error) {
				return nil, "", errors.New("auto-start must not spawn while waiting on foreground")
			}
			t.Cleanup(func() {
				startServeBackgroundProcessForEnsure = oldStart
			})

			newHost, newPort := testPingServer(t)
			published := make(chan error, 1)
			runAfterBackgroundProbe(t, func() {
				published <- publishDaemonRuntimeAndUnlockWhenVisible(
					t, dir, newHost, newPort, "1.1.0", unlockStart,
				)
			})

			cfg := config.Config{DataDir: dir}
			rt, err := ensureBackgroundServe(
				t.Context(), &cfg, time.Second, true,
			)

			require.NoError(t, <-published)
			require.NoError(t, err)
			require.NotNil(t, rt)
			assert.Equal(t, newPort, rt.Port)
		})
	}
}

func TestEnsureBackgroundServeReprobesWhenExternalStartupFinishesBeforeWait(
	t *testing.T,
) {
	dir := runtimeTestDir(t)
	setTestVersion(t, "1.1.0")
	unlockStart := holdExternalDaemonStartLock(t, dir)

	newDaemon := newPingDaemon(t)
	published := make(chan error, 1)
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "test",
	})
	var publishOnce sync.Once
	oldServer := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		publishOnce.Do(func() {
			RemoveDaemonRuntime(dir)
			_, err := WriteDaemonRuntime(
				dir, newDaemon.Host, newDaemon.Port, "1.1.0", false,
			)
			unlockStart()
			published <- err
		})
		ping.ServeHTTP(w, r)
	}))
	t.Cleanup(oldServer.Close)
	oldDaemon := serverEndpoint(t, oldServer)
	_, err := WriteDaemonRuntime(
		dir, oldDaemon.Host, oldDaemon.Port, "1.0.0", false,
	)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })

	forbidStopDaemonRuntimeForUpgrade(t,
		"auto-start replacement must re-probe after foreground startup wins")
	oldStart := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("auto-start must not spawn after foreground startup wins")
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStart
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(
		t.Context(), &cfg, time.Second, true,
	)

	select {
	case publishErr := <-published:
		require.NoError(t, publishErr)
	case <-time.After(time.Second):
		require.FailNow(t, "old daemon probe did not publish replacement runtime")
	}
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, newDaemon.Port, rt.Port)
}

func TestWaitForBackgroundServeReady_UsesStartupStateFallbackWithoutRuntimeRecord(t *testing.T) {
	t.Parallel()
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	createTime, ok := processCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	writeStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))

	waitCh := make(chan error)
	rt, err := waitForBackgroundServeReady(
		t.Context(), dir, "", waitCh, time.Second,
	)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, port, rt.Port)
}

func TestWaitForBackgroundServeReadyAttachedObservesProgressWithoutTimeout(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 10*time.Millisecond)
	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	startedAt := time.Now().Add(-2 * time.Second)
	data, err := json.Marshal(startupState{
		PID: 321, StartedAt: startedAt, Phase: "initial sync", Detail: "12/40 sessions",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(startupStatePath(dir), data, 0o600))
	MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { UnmarkDaemonStarting(dir) })

	observed := make(chan *startupState, 1)
	waitCh := make(chan error)
	resultCh := make(chan *DaemonRuntime, 1)
	errCh := make(chan error, 1)
	go func() {
		rt, waitErr := waitForBackgroundServeReadyWithPolicy(
			t.Context(), dir, "", waitCh, 20*time.Millisecond, //nolint:kennlint // deadlinetest: absence check; attached startup must outlast the legacy deadline while the runtime record is missing
			backgroundServeReadyWaitPolicy{
				Attached: true,
				Observe: func(st *startupState, _ time.Duration) {
					if st != nil {
						select {
						case observed <- st:
						default:
						}
					}
				},
			},
		)
		resultCh <- rt
		errCh <- waitErr
	}()

	select {
	case st := <-observed:
		assert.Equal(t, "initial sync", st.Phase)
		assert.Equal(t, "12/40 sessions", st.Detail)
	case <-time.After(time.Second):
		require.FailNow(t, "attached readiness wait did not observe startup progress")
	}
	select {
	case err := <-errCh:
		require.FailNowf(t, "attached readiness wait returned at legacy timeout", "%v", err)
	case <-time.After(40 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the attached wait must outlast its 20ms legacy timeout while no runtime file exists
	}

	host, port := testPingServer(t)
	_, err = WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })
	UnmarkDaemonStarting(dir)

	select {
	case err := <-errCh:
		require.NoError(t, err)
		rt := <-resultCh
		require.NotNil(t, rt)
		assert.Equal(t, port, rt.Port)
	case <-time.After(time.Second):
		require.FailNow(t, "attached readiness wait did not return authoritative runtime")
	}
}

func TestWaitForBackgroundServeReadyRenewsTimeoutOnStartupProgress(t *testing.T) {
	host, port := testPingServer(t)
	synctest.Test(t, func(t *testing.T) {
		setStartProbeTickForTest(t, 300*time.Millisecond)
		dir := runtimeTestDir(t)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		startedAt := time.Now()
		writeState := func(detail string) {
			data, err := json.Marshal(startupState{
				PID:       321,
				StartedAt: startedAt,
				Phase:     "initial sync",
				Detail:    detail,
				UpdatedAt: time.Now(),
			})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(startupStatePath(dir), data, 0o600))
		}
		writeState("1/2 sessions")
		MarkDaemonStarting(t.Context(), dir)
		t.Cleanup(func() { UnmarkDaemonStarting(dir) })

		rt, err := waitForBackgroundServeReadyWithPolicy(
			t.Context(), dir, "", make(chan error), 500*time.Millisecond,
			backgroundServeReadyWaitPolicy{
				Observe: func(st *startupState, elapsed time.Duration) {
					require.NotNil(t, st)
					if elapsed == 300*time.Millisecond {
						// Publish after the last poll so the timeout must discover new progress.
						assert.Equal(t, "1/2 sessions", st.Detail)
						writeState("2/2 sessions")
					}
					if elapsed == 500*time.Millisecond {
						assert.Equal(t, "2/2 sessions", st.Detail)
						_, err := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
						require.NoError(t, err)
						t.Cleanup(func() { RemoveDaemonRuntime(dir) })
						UnmarkDaemonStarting(dir)
					}
				},
			},
		)
		require.NoError(t, err)
		require.NotNil(t, rt)
		assert.Equal(t, port, rt.Port)
		assert.Equal(t, 600*time.Millisecond, time.Since(startedAt))
	})
}

func TestWaitForBackgroundServeReadyTimesOutWithoutNewStartupProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setStartProbeTickForTest(t, 5*time.Millisecond)
		dir := runtimeTestDir(t)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		data, err := json.Marshal(startupState{
			PID:       321,
			StartedAt: time.Now(),
			Phase:     "initial sync",
			Detail:    "1/2 sessions",
			UpdatedAt: time.Now(),
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(startupStatePath(dir), data, 0o600))
		MarkDaemonStarting(t.Context(), dir)
		t.Cleanup(func() { UnmarkDaemonStarting(dir) })

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		startedAt := time.Now()
		rt, err := waitForBackgroundServeReady(
			ctx, dir, "", make(chan error), 40*time.Millisecond,
		)
		require.NoError(t, err)
		assert.Nil(t, rt)
		assert.Equal(t, 40*time.Millisecond, time.Since(startedAt))
	})
}

func TestWaitForBackgroundServeReadyReprobesRuntimeAtTimeout(t *testing.T) {
	setStartProbeTickForTest(t, time.Second)
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	rt, err := waitForBackgroundServeReadyWithPolicy(
		t.Context(), dir, "", make(chan error), 20*time.Millisecond, //nolint:kennlint // deadlinetest: the deadline triggers the final runtime probe after the observer publishes the record
		backgroundServeReadyWaitPolicy{
			Observe: func(*startupState, time.Duration) {
				_, writeErr := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
				require.NoError(t, writeErr)
			},
		},
	)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, port, rt.Port)
}

func TestWaitForBackgroundServeReadyWaitsForStartLockRelease(t *testing.T) {
	for _, attached := range []bool{false, true} {
		t.Run(fmt.Sprintf("attached-%t", attached), func(t *testing.T) {
			setStartProbeTickForTest(t, 10*time.Millisecond)
			dir := runtimeTestDir(t)
			host, port := testPingServer(t)
			MarkDaemonStarting(t.Context(), dir)
			t.Cleanup(func() { UnmarkDaemonStarting(dir) })
			_, err := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
			require.NoError(t, err)
			t.Cleanup(func() { RemoveDaemonRuntime(dir) })

			type waitResult struct {
				rt  *DaemonRuntime
				err error
			}
			polled := make(chan struct{}, 1)
			done := make(chan waitResult, 1)
			go func() {
				rt, waitErr := waitForBackgroundServeReadyWithPolicy(
					t.Context(), dir, "", make(chan error), 5*time.Second,
					backgroundServeReadyWaitPolicy{
						Attached: attached,
						Observe: func(*startupState, time.Duration) {
							select {
							case polled <- struct{}{}:
							default:
							}
						},
					},
				)
				done <- waitResult{rt: rt, err: waitErr}
			}()

			select {
			case res := <-done:
				require.FailNowf(
					t,
					"readiness wait returned while start lock was still held",
					"rt=%v err=%v", res.rt, res.err,
				)
			case <-polled:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "readiness wait did not poll while start lock was held")
			}

			UnmarkDaemonStarting(dir)

			select {
			case res := <-done:
				require.NoError(t, res.err)
				require.NotNil(t, res.rt)
				assert.Equal(t, port, res.rt.Port)
				assert.False(t, IsDaemonStarting(t.Context(), dir))
			case <-time.After(5 * time.Second):
				require.FailNow(t, "readiness wait did not return after start lock released")
			}
		})
	}

	t.Run("timeout reprobe respects held start lock", func(t *testing.T) {
		host, port := testPingServer(t)
		synctest.Test(t, func(t *testing.T) {
			setStartProbeTickForTest(t, time.Second)
			dir := runtimeTestDir(t)
			MarkDaemonStarting(t.Context(), dir)
			t.Cleanup(func() { UnmarkDaemonStarting(dir) })

			rt, err := waitForBackgroundServeReadyWithPolicy(
				t.Context(), dir, "", make(chan error), 20*time.Millisecond,
				backgroundServeReadyWaitPolicy{
					Observe: func(*startupState, time.Duration) {
						_, writeErr := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
						require.NoError(t, writeErr)
					},
				},
			)
			t.Cleanup(func() { RemoveDaemonRuntime(dir) })
			require.NoError(t, err)
			assert.Nil(t, rt)
		})
	})
}

func TestWaitForBackgroundServeReadyAttachedChildExitAndCancellation(t *testing.T) {
	setStartProbeTickForTest(t, 10*time.Millisecond)

	t.Run("child exit", func(t *testing.T) {
		waitCh := make(chan error, 1)
		waitCh <- errors.New("exit status 7")
		rt, err := waitForBackgroundServeReadyWithPolicy(
			t.Context(), runtimeTestDir(t), "", waitCh,
			time.Second, backgroundServeReadyWaitPolicy{Attached: true},
		)
		require.Error(t, err)
		require.ErrorContains(t, err, "exit status 7")
		assert.Nil(t, rt)
	})

	t.Run("context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		rt, err := waitForBackgroundServeReadyWithPolicy(
			ctx, runtimeTestDir(t), "", make(chan error),
			time.Second, backgroundServeReadyWaitPolicy{Attached: true},
		)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, rt)
	})
}

func TestEnsureBackgroundServeLaunchLoserReplacesStaleDaemonAfterStartup(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	oldHost, oldPort := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, oldHost, oldPort, "1.0.0", false)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })
	setTestVersion(t, "1.1.0")

	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() { _ = launchLock.Unlock() })
	unlockStart := holdExternalDaemonStartLock(t, dir)

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, "1.0.0", rt.Record.Version)
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "1.1.0", false)
		if err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() { startServeBackgroundProcessForEnsure = oldStart })

	released := make(chan struct{})
	runAfterBackgroundProbe(t, func() {
		// The parent launch lock clears before the child finishes startup.
		// Preserve that lifecycle ordering now that unlockStart waits until
		// the child lock is observably released.
		_ = launchLock.Unlock()
		unlockStart()
		close(released)
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)

	<-released
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.True(t, stopped)
	assert.Equal(t, newPort, rt.Port)
}

func TestEnsureBackgroundServeReplacesStaleDaemonAfterExternalStartupAbort(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	oldHost, oldPort := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, oldHost, oldPort, "1.0.0", false)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })
	setTestVersion(t, "1.1.0")
	unlockStart := holdExternalDaemonStartLock(t, dir)

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, "1.0.0", rt.Record.Version)
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "1.1.0", false)
		if err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() { startServeBackgroundProcessForEnsure = oldStart })

	released := make(chan struct{})
	runAfterBackgroundProbe(t, func() {
		unlockStart()
		close(released)
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)

	<-released
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.True(t, stopped)
	assert.Equal(t, newPort, rt.Port)
}

func TestEnsureBackgroundServeSameVersionIncompatibleDaemonReturnsError(t *testing.T) {
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		host, port,
		withRuntimeVersion("test"),
		withRuntimeAPIVersion(0),
	))

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(
		t.Context(), &cfg, time.Second, true,
	)
	require.Error(t, err)
	assert.Nil(t, rt)
	assert.Contains(t, err.Error(), "incompatible daemon")
	assert.Contains(t, err.Error(), "agentsview daemon stop")
}

func TestEnsureBackgroundServeIgnoresIncompatibleReadOnlyDaemon(t *testing.T) {
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		host, port,
		withRuntimeReadOnly(true),
		withRuntimeAPIVersion(0),
	))

	newHost, newPort := testPingServer(t)
	oldStartProcess := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(ctx context.Context,
		_ config.Config, _ []string,
	) (*exec.Cmd, string, error) {
		if _, err := WriteDaemonRuntime(
			dir, newHost, newPort, "test", false,
		); err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStartProcess
		RemoveDaemonRuntime(dir)
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.False(t, rt.ReadOnly)
	assert.Equal(t, newHost, rt.Host)
	assert.Equal(t, newPort, rt.Port)
}

func TestEnsureBackgroundServeLaunchLoserReportsIncompatibleDaemon(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() { _ = launchLock.Unlock() })

	host, port := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		host, port,
		withRuntimeVersion("old"),
		withRuntimeAPIVersion(0),
	))

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(
		t.Context(), &cfg, 50*time.Millisecond, true, //nolint:kennlint // deadlinetest: startup deadline expiry must report the incompatible daemon
	)
	require.Error(t, err)
	assert.Nil(t, rt)
	assert.Contains(t, err.Error(), "incompatible daemon")
	assert.Contains(t, err.Error(), "agentsview daemon stop")
}

func TestEnsureBackgroundServeLaunchLoserWaitsThroughReplacementGap(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() { _ = launchLock.Unlock() })

	oldHost, oldPort := testPingServer(t)
	writeRuntimeRecordFixture(t, dir, daemonRuntimeRecord(
		oldHost, oldPort,
		withRuntimeVersion("old"),
		withRuntimeAPIVersion(0),
	))

	newHost, newPort := testPingServer(t)
	published := make(chan error, 1)
	go func() {
		if !assert.Eventually(t, func() bool {
			return FindDaemonRuntime(t.Context(), dir) == nil
		}, 2*time.Second, 10*time.Millisecond) {
			published <- errors.New("replacement gap was not observed")
			return
		}
		published <- publishDaemonRuntimeWhenVisible(
			t, dir, newHost, newPort, buildinfo.Version,
		)
	}()

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(
		t.Context(), &cfg, 2*time.Second, true,
	)
	require.NoError(t, err)
	require.NoError(t, <-published)
	require.NotNil(t, rt)
	assert.Equal(t, newHost, rt.Host)
	assert.Equal(t, newPort, rt.Port)
}

func TestEnsureBackgroundServeWaitsForLaunchOwnerAfterTransientStartupLock(t *testing.T) {
	for _, oldVersion := range []string{"", "1.0.0"} {
		t.Run("incumbent="+oldVersion, func(t *testing.T) {
			setTestVersion(t, "1.1.0")
			dir := runtimeTestDir(t)
			launchLock, ok := acquireBackgroundLaunchLock(dir)
			require.True(t, ok)
			t.Cleanup(func() { _ = launchLock.Unlock() })
			unlockStart := holdExternalDaemonStartLock(t, dir)
			if oldVersion != "" {
				host, port := testPingServer(t)
				writeDaemonRuntimeForTest(t, dir, host, port, oldVersion, false)
			}
			host, port := testPingServer(t)

			probes := 0
			oldProbe := backgroundServeProbeHook
			backgroundServeProbeHook = func() {
				probes++
				switch probes {
				case 2:
					// The start lock clears before the launch owner publishes its daemon.
					unlockStart()
				case 3:
					writeDaemonRuntimeForTest(t, dir, host, port, buildinfo.Version, false)
					require.NoError(t, launchLock.Unlock())
				}
			}
			t.Cleanup(func() { backgroundServeProbeHook = oldProbe })

			rt, err := ensureBackgroundServe(t.Context(), &config.Config{DataDir: dir}, time.Second, true)
			require.NoError(t, err)
			require.NotNil(t, rt)
			assert.Equal(t, port, rt.Port)
		})
	}
}

func TestEnsureBackgroundServeWaitsForLaunchOwnerToRestartIncumbent(t *testing.T) {
	setTestVersion(t, "1.1.0")
	setStartProbeTickForTest(t, 25*time.Millisecond)
	dir := runtimeTestDir(t)
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() { _ = launchLock.Unlock() })
	oldHost, oldPort := testPingServer(t)
	writeDaemonRuntimeForTest(t, dir, oldHost, oldPort, buildinfo.Version, false)
	host, port := testPingServer(t)

	probes := 0
	oldProbe := backgroundServeProbeHook
	backgroundServeProbeHook = func() {
		probes++
		if probes == 2 {
			// A same-version restart replaces the incumbent while holding the launch lock.
			writeDaemonRuntimeForTest(t, dir, host, port, buildinfo.Version, false)
		}
	}
	t.Cleanup(func() { backgroundServeProbeHook = oldProbe })

	rt, err := ensureBackgroundServe(t.Context(), &config.Config{DataDir: dir}, time.Second, true)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, port, rt.Port)
}

func TestWaitForBackgroundLaunchOwnerKeepsStartupWaitWithinDeadline(t *testing.T) {
	setStartProbeTickForTest(t, 10*time.Millisecond)
	oldTryLock := tryAcquireStartLock
	tryAcquireStartLock = func(daemon.RuntimeStore, context.Context) (func(), bool, error) {
		return nil, false, nil
	}
	t.Cleanup(func() { tryAcquireStartLock = oldTryLock })

	synctest.Test(t, func(t *testing.T) {
		dir := runtimeTestDir(t)
		launchLock, ok := acquireBackgroundLaunchLock(dir)
		require.True(t, ok)
		t.Cleanup(func() { _ = launchLock.Unlock() })

		const waitTimeout = 50 * time.Millisecond
		slowed := false
		oldProbe := backgroundServeProbeHook
		backgroundServeProbeHook = func() {
			if !slowed {
				slowed = true
				// The deadline passes before the waiter observes the external startup.
				time.Sleep(2 * waitTimeout)
			}
		}
		t.Cleanup(func() { backgroundServeProbeHook = oldProbe })

		started := time.Now()
		waitForBackgroundLaunchOwner(t.Context(), dir, "", waitTimeout)
		assert.Less(t, time.Since(started), backgroundServeReadyTimeout)
	})
}

func TestEnsureBackgroundServeChecksTooNewDatabaseAfterStartupWait(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	dbPath := writeTooNewSQLiteDB(t, dir)
	setTestVersion(t, "1.1.0")

	var stopped bool
	stubStopDaemonRuntimeForUpgrade(t, func(context.Context,
		config.Config, *DaemonRuntime,
	) error {
		stopped = true
		RemoveDaemonRuntime(dir)
		return nil
	})
	oldStartProcess := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("start should not run")
	}
	t.Cleanup(func() { startServeBackgroundProcessForEnsure = oldStartProcess })

	unlockStart := holdExternalDaemonStartLock(t, dir)
	oldHost, oldPort := testPingServer(t)
	waitStarted := make(chan struct{})
	oldWaitForDaemonStartup := waitForDaemonStartupForEnsure
	waitForDaemonStartupForEnsure = func(
		ctx context.Context,
		dataDir string,
		timeout time.Duration,
		authToken ...string,
	) bool {
		close(waitStarted)
		return oldWaitForDaemonStartup(
			ctx, dataDir, timeout, authToken...,
		)
	}
	t.Cleanup(func() {
		waitForDaemonStartupForEnsure = oldWaitForDaemonStartup
	})

	errCh := make(chan error, 1)
	go func() {
		<-waitStarted
		_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
			oldHost, oldPort,
			withRuntimeVersion("1.0.0"),
			withRuntimeAPIVersion(0),
		))
		unlockStart()
		errCh <- err
	}()

	cfg := config.Config{DataDir: dir, DBPath: dbPath}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)

	require.NoError(t, <-errCh)
	require.Error(t, err)
	assert.True(t,
		db.IsDataVersionTooNew(err),
		"expected data-version-too-new error, got %v",
		err,
	)
	assert.Nil(t, rt)
	assert.False(t, stopped)
	found, compatErr := FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, found)
	require.Error(t, compatErr)
}

func TestEnsureBackgroundServeLaunchLoserIgnoresReadOnlyRuntimeDuringReplacement(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	releaseLaunchLock := holdExternalBackgroundLaunchLock(t, dir)
	MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { UnmarkDaemonStarting(dir) })
	oldStartProcess := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("start should not run")
	}
	t.Cleanup(func() { startServeBackgroundProcessForEnsure = oldStartProcess })

	readOnlyHost, readOnlyPort := testPingServer(t)
	_, err := WriteDaemonRuntime(
		dir, readOnlyHost, readOnlyPort, buildinfo.Version, true,
	)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dir) })

	writableHost, writablePort := testPingServer(t)
	published := make(chan error, 1)
	runAfterBackgroundProbe(t, func() {
		err := publishDaemonRuntimeWhenVisible(
			t, dir, writableHost, writablePort, buildinfo.Version,
		)
		UnmarkDaemonStarting(dir)
		releaseLaunchLock()
		published <- err
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(
		t.Context(), &cfg, 2*time.Second, true,
	)
	require.NoError(t, err)
	require.NoError(t, <-published)
	require.NotNil(t, rt)
	assert.False(t, rt.ReadOnly)
	assert.Equal(t, writableHost, rt.Host)
	assert.Equal(t, writablePort, rt.Port)
}

func TestEnsureBackgroundServeReplacesIncompatibleDaemonAfterStartupWait(
	t *testing.T,
) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	oldVersion := buildinfo.Version
	buildinfo.Version = "1.1.0"
	t.Cleanup(func() { buildinfo.Version = oldVersion })

	oldStop := stopDaemonRuntimeForUpgrade
	var stopped bool
	stopDaemonRuntimeForUpgrade = func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		stopped = true
		assert.Equal(t, "1.0.0", rt.Record.Version)
		RemoveDaemonRuntime(dir)
		return nil
	}
	t.Cleanup(func() { stopDaemonRuntimeForUpgrade = oldStop })

	newHost, newPort := testPingServer(t)
	oldStartProcess := startServeBackgroundProcessForEnsure
	var started bool
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		started = true
		if _, err := WriteDaemonRuntime(
			dir, newHost, newPort, "1.1.0", false,
		); err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStartProcess
		RemoveDaemonRuntime(dir)
	})

	unlockStart := holdExternalDaemonStartLock(t, dir)
	oldHost, oldPort := testPingServer(t)
	waitStarted := make(chan struct{})
	oldWaitForDaemonStartup := waitForDaemonStartupForEnsure
	waitForDaemonStartupForEnsure = func(
		ctx context.Context,
		dataDir string,
		timeout time.Duration,
		authToken ...string,
	) bool {
		close(waitStarted)
		return oldWaitForDaemonStartup(
			ctx, dataDir, timeout, authToken...,
		)
	}
	t.Cleanup(func() {
		waitForDaemonStartupForEnsure = oldWaitForDaemonStartup
	})

	errCh := make(chan error, 1)
	go func() {
		<-waitStarted
		_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
			oldHost, oldPort,
			withRuntimeVersion("1.0.0"),
			withRuntimeAPIVersion(0),
		))
		unlockStart()
		errCh <- err
	}()

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
	require.NoError(t, <-errCh)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.True(t, stopped)
	assert.True(t, started)
	assert.Equal(t, newPort, rt.Port)
}

func TestEnsureBackgroundServeRejectsMultipleWritableDaemons(t *testing.T) {
	requirePOSIXSignals(t, "requires long-lived child processes")
	dir := runtimeTestDir(t)
	setTestVersion(t, "1.0.0")
	host, port := testPingServer(t)
	pids := []int{os.Getpid(), startSleepProcess(t)}
	_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
		host, port, withRuntimePID(pids[0]), withRuntimeVersion("1.0.0"),
	))
	require.NoError(t, err)
	_, err = writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
		"127.0.0.1", 9201, withRuntimePID(pids[1]),
	))
	require.NoError(t, err)

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(
		t.Context(), &cfg, time.Second, true,
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "multiple writable agentsview daemons")
	require.ErrorContains(t, err, strconv.Itoa(pids[0]))
	require.ErrorContains(t, err, strconv.Itoa(pids[1]))
	assert.Nil(t, rt)
}

func TestEnsureBackgroundServeValidatesConfigBeforeReplacementStop(t *testing.T) {
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	_, err := WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)
	writeTestConfig(t, dir, "host='0.0.0.0'\n")
	setTestVersion(t, "1.1.0")

	stopCalls := 0
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, _ *DaemonRuntime,
	) error {
		stopCalls++
		RemoveDaemonRuntime(dir)
		return nil
	})
	startCalls := 0
	oldStart := startServeBackgroundProcessForEnsure
	startServeBackgroundProcessForEnsure = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		startCalls++
		return nil, "test.log", errors.New("replacement child started")
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStart
		RemoveDaemonRuntime(dir)
	})

	cfg := config.Config{DataDir: dir, Host: "0.0.0.0"}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)

	require.Error(t, err)
	require.ErrorContains(t, err, "require_auth")
	assert.Zero(t, stopCalls, "invalid config must preserve the incumbent")
	assert.Zero(t, startCalls, "invalid config must not launch a child")
	assert.Nil(t, rt)
	require.NotNil(t, FindDaemonRuntime(t.Context(), dir),
		"incumbent runtime must remain discoverable")
}

func TestEnsureBackgroundServePassesNoSyncToChild(t *testing.T) {
	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	host, port := testPingServer(t)

	oldStartProcess := startServeBackgroundProcessForEnsure
	var gotArgs []string
	startServeBackgroundProcessForEnsure = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		gotArgs = append([]string(nil), arguments...)
		if _, err := WriteDaemonRuntime(
			dir, host, port, "test", false,
		); err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStartProcess
		RemoveDaemonRuntime(dir)
	})

	cfg := config.Config{DataDir: dir, NoSync: true}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, []string{"serve", "--no-sync"}, gotArgs)
}

func TestEnsureBackgroundServePassesSkipInitialSyncToChild(t *testing.T) {
	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	host, port := testPingServer(t)

	oldStartProcess := startServeBackgroundProcessForEnsure
	var gotArgs []string
	startServeBackgroundProcessForEnsure = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		gotArgs = append([]string(nil), arguments...)
		if _, err := WriteDaemonRuntime(
			dir, host, port, "test", false,
		); err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStartProcess
		RemoveDaemonRuntime(dir)
	})

	cfg := config.Config{DataDir: dir, SkipInitialSync: true}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, []string{"serve", "--skip-initial-sync"}, gotArgs)
}

func TestEnsureBackgroundServePreservesLaunchOptionsWhenReplacingOlderDaemon(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(strconv.FormatBool(persistent), func(t *testing.T) { testEnsureBackgroundServePreservesLaunchOptions(t, persistent) })
	}
}

func testEnsureBackgroundServePreservesLaunchOptions(t *testing.T, persistent bool) {
	t.Helper()
	dir := runtimeTestDir(t)
	host, port := testPingServer(t)
	idleTimeout := time.Minute
	if persistent {
		idleTimeout = 0
	}
	_, err := WriteDaemonRuntimeWithAuthAndNoSync(&daemonLifetime{Persistent: persistent, IdleTimeout: idleTimeout},
		dir, host, port, "1.0.0", "", false, false, true, nil,
	)
	require.NoError(t, err)

	oldVersion := buildinfo.Version
	buildinfo.Version = "1.1.0"
	t.Cleanup(func() { buildinfo.Version = oldVersion })

	oldStop := stopDaemonRuntimeForUpgrade
	stopDaemonRuntimeForUpgrade = func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		assert.True(t, rt.NoSync)
		RemoveDaemonRuntime(dir)
		return nil
	}
	t.Cleanup(func() { stopDaemonRuntimeForUpgrade = oldStop })

	newHost, newPort := testPingServer(t)
	oldStartProcess := startServeBackgroundProcessForEnsure
	var gotArgs []string
	startServeBackgroundProcessForEnsure = func(ctx context.Context,
		cfg config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		assert.Equal(t, persistent, cfg.PersistentDaemon)
		gotArgs = append([]string(nil), arguments...)
		if _, err := WriteDaemonRuntime(
			dir, newHost, newPort, "1.1.0", false,
		); err != nil {
			return nil, "", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForEnsure = oldStartProcess
		RemoveDaemonRuntime(dir)
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, newPort, rt.Port)
	if persistent {
		assert.Equal(t, []string{"serve", "--no-sync"}, gotArgs)
	} else {
		assert.Equal(t, []string{"serve"}, gotArgs)
	}
}

func TestEnsureBackgroundServeKeepsRequireAuthWhenReplacingOlderDaemon(t *testing.T) {
	const token = "test-token"
	for _, tt := range []struct {
		name       string
		liveAuth   bool   // what the running daemon asks for
		recorded   string // require_auth in its runtime record; empty means not recorded
		configFile string
		want       []string
	}{
		{"launch flag", true, "true", "", []string{"serve", "--require-auth"}},
		{"version that did not record it", true, "", "", []string{"serve", "--require-auth"}},
		{"config file", true, "true", "require_auth = true\n", []string{"serve"}},
		{"turned on in Settings, off in the environment", true, "false", "", []string{"serve", "--require-auth"}},
		{"turned off in Settings", false, "true", "", []string{"serve"}},
		{"never on", false, "false", "", []string{"serve"}},
		{"never on and not recorded", false, "", "", []string{"serve"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimeTestDir(t)
			writeTestConfig(t, dir, "auth_token = \""+token+"\"\n"+tt.configFile)
			endpoint := newPingDaemon(t)
			if tt.liveAuth {
				endpoint = newAuthenticatedPingDaemon(t, token)
			}
			writeRuntimeRecordFixture(t, dir, runtimeRecordForEndpoint(endpoint, func(rec *daemon.RuntimeRecord) {
				rec.Version = "1.0.0"
				delete(rec.Metadata, runtimeRequireAuth)
				if tt.recorded != "" {
					rec.Metadata[runtimeRequireAuth] = tt.recorded
				}
			}))
			setTestVersion(t, "1.1.0")
			stubStopDaemonRuntimeForUpgrade(t, func(context.Context, config.Config, *DaemonRuntime) error {
				RemoveDaemonRuntime(dir)
				return nil
			})

			errStarted := errors.New("replacement child started")
			oldStart := startServeBackgroundProcessForEnsure
			var gotArgs []string
			startServeBackgroundProcessForEnsure = func(_ context.Context, _ config.Config, args []string) (*exec.Cmd, string, error) {
				gotArgs = append([]string(nil), args...)
				return nil, "test.log", errStarted
			}
			t.Cleanup(func() { startServeBackgroundProcessForEnsure = oldStart })

			cfg := config.Config{DataDir: dir, AuthToken: token}
			_, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
			require.ErrorIs(t, err, errStarted)
			assert.Equal(t, tt.want, gotArgs)
		})
	}
}

func TestRunServeBackgroundAdoptsPersistenceWithoutNoSyncWhenReplacingOlderDaemon(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(strconv.FormatBool(persistent), func(t *testing.T) { testRunServeBackgroundAdoptsPersistenceWithoutNoSync(t, persistent) })
	}
}

func testRunServeBackgroundAdoptsPersistenceWithoutNoSync(t *testing.T, persistent bool) {
	t.Helper()
	tests := []struct {
		name         string
		writeRuntime func(t *testing.T, dir, host string, port int)
	}{
		{
			name: "compatible",
			writeRuntime: func(t *testing.T, dir, host string, port int) {
				t.Helper()
				_, err := WriteDaemonRuntimeWithAuthAndNoSync(nil,
					dir, host, port, "1.0.0", "", false, false, true, nil,
				)
				require.NoError(t, err)
			},
		},
		{
			name: "incompatible older API",
			writeRuntime: func(t *testing.T, dir, host string, port int) {
				t.Helper()
				_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
					host, port,
					withRuntimeVersion("1.0.0"),
					withRuntimeRequireAuth(false),
					withRuntimeNoSync(true),
					withRuntimeAPIVersion(0),
				))
				require.NoError(t, err)
			},
		},
	}

	if persistent {
		tests = tests[:1] // The incompatible API predates persistent lifetime metadata.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimeTestDir(t)
			oldHost, oldPort := testPingServer(t)
			tt.writeRuntime(t, dir, oldHost, oldPort)
			rec := readRuntimeRecord(t, runtimePathForTest(dir, os.Getpid()))
			rec.Metadata[runtimePersistent] = strconv.FormatBool(persistent)
			rec.Metadata[runtimeIdleTimeout] = "0s"
			_, err := runtimeStore(dir).Write(rec)
			require.NoError(t, err)

			oldVersion := buildinfo.Version
			buildinfo.Version = "1.1.0"
			t.Cleanup(func() { buildinfo.Version = oldVersion })

			oldStop := stopDaemonRuntimeForUpgrade
			stopDaemonRuntimeForUpgrade = func(ctx context.Context,
				_ config.Config, rt *DaemonRuntime,
			) error {
				assert.True(t, rt.NoSync)
				RemoveDaemonRuntime(dir)
				return nil
			}
			t.Cleanup(func() { stopDaemonRuntimeForUpgrade = oldStop })

			newHost, newPort := testPingServer(t)
			oldStart := startServeBackgroundProcessForRun
			var gotArgs []string
			startServeBackgroundProcessForRun = func(ctx context.Context,
				cfg config.Config, arguments []string,
			) (*exec.Cmd, string, error) {
				assert.Equal(t, persistent, cfg.PersistentDaemon)
				gotArgs = serveBackgroundChildArgs(arguments)
				if _, err := WriteDaemonRuntime(
					dir, newHost, newPort, "1.1.0", false,
				); err != nil {
					return nil, "", err
				}
				cmd := exec.CommandContext(t.Context(), "sleep", "2")
				if err := cmd.Start(); err != nil {
					return nil, "", err
				}
				t.Cleanup(func() { _ = cmd.Process.Kill() })
				return cmd, "test.log", nil
			}
			t.Cleanup(func() {
				startServeBackgroundProcessForRun = oldStart
				RemoveDaemonRuntime(dir)
			})

			runServeBackground(t.Context(),
				config.Config{DataDir: dir},
				[]string{"serve", "--background"},
				serveReplacementOptions{},
			)

			assert.Equal(t, []string{"serve"}, gotArgs)
		})
	}
}

func TestRunServeBackgroundConfigOnlyIgnoresNoSync(t *testing.T) {
	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	oldHost, oldPort := testPingServer(t)
	_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
		oldHost, oldPort, withRuntimeVersion("1.0.0"),
		withRuntimeNoSync(true), withRuntimeAPIVersion(0),
	))
	require.NoError(t, err)
	setTestVersion(t, "1.1.0")
	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		assert.True(t, rt.NoSync)
		RemoveDaemonRuntime(dir)
		return nil
	})
	host, port := testPingServer(t)

	oldStart := startServeBackgroundProcessForRun
	var gotArgs []string
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		gotArgs = append([]string(nil), arguments...)
		_, err := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
		if err != nil {
			return nil, "test.log", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "test.log", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	result, err := startServeBackground(t.Context(),
		config.Config{DataDir: dir, NoSync: true},
		[]string{"serve", "--background", "--no-sync"},
		serveReplacementOptions{},
		backgroundLaunchPolicy{ConfigOnly: true, Operation: "daemon start"},
	)

	require.NoError(t, err)
	assert.True(t, result.Started)
	assert.Equal(t, []string{"serve"}, gotArgs)
}

func TestRunServeBackgroundConfigOnlyReadOnlyRuntimeStartsWritableChild(
	t *testing.T,
) {
	dir := runtimeTestDir(t)
	readOnlyHost, readOnlyPort := testPingServer(t)
	readOnlyPath, err := WriteDaemonRuntime(
		dir, readOnlyHost, readOnlyPort, buildinfo.Version, true,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(readOnlyPath) })

	writablePID := startSleepProcess(t)
	writableEndpoint := newPingDaemonWithPID(t, writablePID)
	oldStart := startServeBackgroundProcessForRun
	var gotArgs []string
	var writablePath string
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		gotArgs = append([]string(nil), arguments...)
		var err error
		writablePath, err = writeRuntimeRecordForTest(
			dir,
			daemonRuntimeRecord(
				writableEndpoint.Host,
				writableEndpoint.Port,
				withRuntimePID(writablePID),
				withRuntimeVersion(buildinfo.Version),
			),
		)
		if err != nil {
			return nil, "test.log", err
		}
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		if err := cmd.Start(); err != nil {
			return nil, "test.log", err
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		if writablePath != "" {
			_ = os.Remove(writablePath)
		}
	})

	result, err := startServeBackground(t.Context(),
		config.Config{DataDir: dir},
		nil,
		serveReplacementOptions{},
		backgroundLaunchPolicy{ConfigOnly: true, Operation: "daemon start"},
	)

	require.NoError(t, err)
	assert.True(t, result.Started)
	require.NotNil(t, result.Runtime)
	assert.False(t, result.Runtime.ReadOnly)
	assert.Equal(t, writableEndpoint.Host, result.Runtime.Host)
	assert.Equal(t, writableEndpoint.Port, result.Runtime.Port)
	assert.Equal(t, []string{"serve"}, gotArgs)

	records := liveDaemonRecords(t.Context(), dir)
	require.Len(t, records, 2)
	readOnlyModes := make([]bool, 0, len(records))
	pids := make([]int, 0, len(records))
	for _, rec := range records {
		readOnlyModes = append(readOnlyModes, daemonRuntimeFromRecord(rec).ReadOnly)
		pids = append(pids, rec.PID)
	}
	assert.ElementsMatch(t, []bool{true, false}, readOnlyModes)
	assert.ElementsMatch(t, []int{os.Getpid(), writablePID}, pids)
}

func TestBackgroundStartResultDistinguishesExistingDaemonAndStartedChild(
	t *testing.T,
) {
	t.Run("existing daemon", func(t *testing.T) {
		dir := runtimeTestDir(t)
		host, port := testPingServer(t)
		_, err := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
		require.NoError(t, err)
		t.Cleanup(func() { RemoveDaemonRuntime(dir) })

		oldStart := startServeBackgroundProcessForRun
		startServeBackgroundProcessForRun = func(context.Context,
			config.Config, []string,
		) (*exec.Cmd, string, error) {
			return nil, "", errors.New("existing writable daemon must be reused")
		}
		t.Cleanup(func() { startServeBackgroundProcessForRun = oldStart })

		result, err := startServeBackground(t.Context(),
			config.Config{DataDir: dir},
			[]string{"serve", "--background"},
			serveReplacementOptions{},
			backgroundLaunchPolicy{},
		)

		require.NoError(t, err)
		assert.False(t, result.Started)
		assert.Empty(t, result.LogPath)
		require.NotNil(t, result.Runtime)
		assert.Equal(t, host, result.Runtime.Host)
		assert.Equal(t, port, result.Runtime.Port)
	})

	t.Run("started child", func(t *testing.T) {
		dir := runtimeTestDir(t)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		host, port := testPingServer(t)

		oldStart := startServeBackgroundProcessForRun
		startServeBackgroundProcessForRun = func(ctx context.Context,
			_ config.Config, arguments []string,
		) (*exec.Cmd, string, error) {
			assert.Equal(t, []string{"serve"}, arguments)
			_, err := WriteDaemonRuntime(dir, host, port, buildinfo.Version, false)
			if err != nil {
				return nil, "test.log", err
			}
			cmd := exec.CommandContext(t.Context(), "sleep", "2")
			if err := cmd.Start(); err != nil {
				return nil, "test.log", err
			}
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			return cmd, "test.log", nil
		}
		t.Cleanup(func() {
			startServeBackgroundProcessForRun = oldStart
			RemoveDaemonRuntime(dir)
		})

		result, err := startServeBackground(t.Context(),
			config.Config{DataDir: dir},
			[]string{"serve", "--background"},
			serveReplacementOptions{},
			backgroundLaunchPolicy{},
		)

		require.NoError(t, err)
		assert.True(t, result.Started)
		assert.Equal(t, "test.log", result.LogPath)
		require.NotNil(t, result.Runtime)
		assert.Equal(t, host, result.Runtime.Host)
		assert.Equal(t, port, result.Runtime.Port)
	})
}

func TestStartServeBackgroundReturnsStartupErrorWithLogPath(t *testing.T) {
	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	startErr := errors.New("fork failed")
	logPath := filepath.Join(dir, "serve.log")
	launched := false

	oldStart := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		assert.Equal(t, []string{"serve"}, arguments)
		return nil, logPath, startErr
	}
	t.Cleanup(func() { startServeBackgroundProcessForRun = oldStart })

	result, err := startServeBackground(t.Context(),
		config.Config{DataDir: dir},
		nil,
		serveReplacementOptions{},
		backgroundLaunchPolicy{
			ConfigOnly: true,
			Operation:  "daemon start",
			OnLaunch: func(int, string) {
				launched = true
			},
		},
	)

	require.Error(t, err)
	require.ErrorIs(t, err, startErr)
	assert.Equal(t, "daemon start: fork failed", err.Error())
	assert.False(t, result.Started)
	assert.Equal(t, logPath, result.LogPath)
	assert.Nil(t, result.Runtime)
	assert.False(t, launched, "process-creation failure must not report a launch")
}

func TestRunServeBackgroundLaunchErrorIncludesServeHelpHint(t *testing.T) {
	t.Parallel()
	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	logPath := filepath.Join(dir, "serve.log")

	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestRunServeBackgroundLaunchErrorHelper$",
	)
	cmd.Env = append(
		os.Environ(),
		"AGENTSVIEW_BACKGROUND_LAUNCH_ERROR_HELPER=1",
		"AGENTSVIEW_BACKGROUND_LAUNCH_ERROR_DIR="+dir,
		"AGENTSVIEW_BACKGROUND_LAUNCH_ERROR_LOG="+logPath,
	)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out), "fatal: serve background: starting server: fork failed\n")
	assert.Contains(t, string(out), "\nhint: run `agentsview serve --help` for flags and examples\n")
}

func TestRunServeBackgroundLaunchErrorHelper(t *testing.T) {
	if os.Getenv("AGENTSVIEW_BACKGROUND_LAUNCH_ERROR_HELPER") != "1" {
		return
	}
	os.Args = append([]string{os.Args[0]}, "serve", "--background")
	dir := os.Getenv("AGENTSVIEW_BACKGROUND_LAUNCH_ERROR_DIR")
	logPath := os.Getenv("AGENTSVIEW_BACKGROUND_LAUNCH_ERROR_LOG")
	require.NotEmpty(t, dir)
	require.NotEmpty(t, logPath)

	startServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, logPath, errors.New("starting server: fork failed")
	}
	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background"},
		serveReplacementOptions{},
	)
}

func TestRunServeBackgroundReadinessErrorIncludesServeHelpHint(t *testing.T) {
	t.Parallel()
	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	logPath := filepath.Join(dir, "serve.log")

	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestRunServeBackgroundReadinessErrorHelper$",
	)
	cmd.Env = append(
		os.Environ(),
		"AGENTSVIEW_BACKGROUND_READINESS_ERROR_HELPER=1",
		"AGENTSVIEW_BACKGROUND_READINESS_ERROR_DIR="+dir,
		"AGENTSVIEW_BACKGROUND_READINESS_ERROR_LOG="+logPath,
	)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out), "fatal: serve background: server exited before becoming ready: server process exited\n")
	assert.Contains(t, string(out), "fatal: serve background: server exited before becoming ready: server process exited\nLogs: "+logPath+"\nhint: run `agentsview serve --help` for flags and examples\n")
}

func TestRunServeBackgroundReadinessErrorHelper(t *testing.T) {
	if os.Getenv("AGENTSVIEW_BACKGROUND_READINESS_ERROR_HELPER") != "1" {
		return
	}
	os.Args = append([]string{os.Args[0]}, "serve", "--background")
	dir := os.Getenv("AGENTSVIEW_BACKGROUND_READINESS_ERROR_DIR")
	logPath := os.Getenv("AGENTSVIEW_BACKGROUND_READINESS_ERROR_LOG")
	require.NotEmpty(t, dir)
	require.NotEmpty(t, logPath)

	startServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
		if err := child.Start(); err != nil {
			return nil, logPath, err
		}
		return child, logPath, nil
	}
	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background"},
		serveReplacementOptions{},
	)
}

func TestStartServeBackgroundProcessOpenErrorReturnsLogPath(t *testing.T) {
	dir := t.TempDir()
	notDirectory := filepath.Join(dir, "not-a-directory")
	require.NoError(t, os.WriteFile(notDirectory, []byte("file"), 0o600))

	child, logPath, err := startServeBackgroundProcess(t.Context(),
		config.Config{DataDir: notDirectory}, []string{"serve"},
	)

	require.Error(t, err)
	assert.Nil(t, child)
	assert.Equal(t, filepath.Join(notDirectory, "serve.log"), logPath)
}

func TestRunServeBackgroundKeepsInvocationNoSyncWhenReplacingSyncingDaemon(
	t *testing.T,
) {
	dir := runtimeTestDir(t)
	oldHost, oldPort := testPingServer(t)
	_, err := WriteDaemonRuntimeWithAuthAndNoSync(nil,
		dir, oldHost, oldPort, "1.0.0", "", false, false, false, nil,
	)
	require.NoError(t, err)
	setTestVersion(t, "1.1.0")

	stubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *DaemonRuntime,
	) error {
		assert.False(t, rt.NoSync)
		RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := testPingServer(t)
	oldStart := startServeBackgroundProcessForRun
	var gotArgs []string
	startServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		gotArgs = append([]string(nil), arguments...)
		_, err := WriteDaemonRuntime(dir, newHost, newPort, "1.1.0", false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		startServeBackgroundProcessForRun = oldStart
		RemoveDaemonRuntime(dir)
	})

	runServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background", "--no-sync"},
		serveReplacementOptions{},
	)

	assert.Equal(t, []string{"serve", "--no-sync"}, gotArgs)
}

func TestRefreshServeDaemonReplacementDecisionKeepsStopConfirmedOriginal(
	t *testing.T,
) {
	dir := runtimeTestDir(t)
	ln, oldPort := freeTCPListener(t)
	require.NoError(t, ln.Close())
	liveCreateTime, ok := processCreateTimeMillis(os.Getpid())
	if !ok {
		t.Skip("process create time is unavailable on this platform")
	}
	rec := daemonRuntimeRecord(
		"127.0.0.1", oldPort,
		withRuntimeVersion("1.0.0"),
		withRuntimeMetadata(
			runtimeCreateTime, strconv.FormatInt(liveCreateTime, 10),
		),
	)
	writeRuntimeRecordFixture(t, dir, rec)
	require.Nil(t, FindDaemonRuntime(t.Context(), dir),
		"precondition: runtime record must be live but unprobeable")
	original := daemonRuntimeFromRecord(rec)
	require.True(t, stopTargetConfirmed(original.Record, ""))

	got := refreshServeDaemonReplacementDecision(t.Context(),
		config.Config{DataDir: dir},
		serveReplacementOptions{},
		serveReplacementDecision{
			Action:  serveReplacementAuto,
			Runtime: original,
		},
		false,
		time.Time{},
	)

	assert.Equal(t, serveReplacementAuto, got.Action)
	require.NotNil(t, got.Runtime)
	assert.Equal(t, oldPort, got.Runtime.Port)
}

func TestRefreshServeDaemonReplacementDecisionKeepsStartupPublishedRuntime(
	t *testing.T,
) {
	dir := runtimeTestDir(t)
	setTestVersion(t, "dev")

	host, port := testPingServer(t)
	replacementCheckStarted := time.Date(
		2026, time.January, 1, 0, 0, 0, 0, time.UTC,
	)
	rec := daemonRuntimeRecord(
		host, port,
		withRuntimeVersion("dev"),
		withRuntimeStartedAt(replacementCheckStarted.Add(time.Minute)),
	)
	writeRuntimeRecordFixture(t, dir, rec)

	got := refreshServeDaemonReplacementDecision(t.Context(),
		config.Config{DataDir: dir},
		serveReplacementOptions{Replace: true},
		serveReplacementDecision{
			Action:  serveReplacementExplicit,
			Runtime: daemonRuntimeFromRecord(rec),
		},
		true,
		replacementCheckStarted,
	)

	assert.Equal(t, serveReplacementUseExisting, got.Action)
	require.NotNil(t, got.Runtime)
	assert.Equal(t, port, got.Runtime.Port)
}

func TestEnsureBackgroundServeConcurrentLaunchConvergesOnDaemon(t *testing.T) {
	setStartProbeTickForTest(t, 25*time.Millisecond)

	dir := runtimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	launchLock, ok := acquireBackgroundLaunchLock(dir)
	require.True(t, ok)
	t.Cleanup(func() {
		UnmarkDaemonStarting(dir)
		_ = launchLock.Unlock()
		RemoveDaemonRuntime(dir)
	})

	host, port := testPingServer(t)
	errCh := make(chan error, 1)
	runAfterBackgroundProbe(t, func() {
		MarkDaemonStarting(t.Context(), dir)
		_, err := WriteDaemonRuntime(dir, host, port, "test", false)
		if err == nil {
			UnmarkDaemonStarting(dir)
			err = launchLock.Unlock()
		}
		errCh <- err
	})

	cfg := config.Config{DataDir: dir}
	rt, err := ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
	require.NoError(t, err)
	require.NotNil(t, rt)
	assert.Equal(t, port, rt.Port)
	require.NoError(t, <-errCh)
}

func TestEnsureBackgroundServeDoesNotReplaceConcurrentDaemon(t *testing.T) {
	for _, tt := range []struct {
		name, client, daemon string
		allowReplacement     bool
	}{
		{"older release", "1.0.0", "1.1.0", true},
		{"long-lived development client", "v1.1.0-2-g123456", "v1.1.0-3-gabcdef", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setStartProbeTickForTest(t, 25*time.Millisecond)
			setTestVersion(t, tt.client)
			dir := runtimeTestDir(t)
			lock, ok := acquireBackgroundLaunchLock(dir)
			require.True(t, ok)
			t.Cleanup(func() { _ = lock.Unlock() })
			host, port := testPingServer(t)
			forbidStopDaemonRuntimeForUpgrade(t, "concurrent daemon must stay running")
			runAfterBackgroundProbe(t, func() {
				writeDaemonRuntimeForTest(t, dir, host, port, tt.daemon, false)
				require.NoError(t, lock.Unlock())
			})
			rt, err := ensureBackgroundServe(t.Context(), &config.Config{DataDir: dir}, time.Second, tt.allowReplacement)
			require.NoError(t, err)
			require.NotNil(t, rt)
			assert.Equal(t, port, rt.Port)
			assert.Equal(t, tt.daemon, rt.Record.Version)
		})
	}
}

func TestEnsureTransportArchiveWriteRecoversStaleBackgroundRuntime(t *testing.T) {
	dir := runtimeTestDir(t)
	const deadPID = 99999999
	require.False(t, daemon.ProcessAlive(deadPID))
	_, err := writeRuntimeRecordForTest(dir, daemonRuntimeRecord(
		"127.0.0.1", 9,
		withRuntimePID(deadPID),
		withRuntimeVersion("stale"),
	))
	require.NoError(t, err)

	oldStart := startBackgroundServeForTransport
	var started bool
	startBackgroundServeForTransport = func(
		context.Context, *config.Config, time.Duration, bool,
	) (*DaemonRuntime, error) {
		started = true
		return &DaemonRuntime{Host: "127.0.0.1", Port: 12345}, nil
	}
	t.Cleanup(func() { startBackgroundServeForTransport = oldStart })

	cfg := config.Config{DataDir: dir}
	tr, err := ensureTransportContext(t.Context(), &cfg, transportIntentArchiveWrite, time.Second)
	require.NoError(t, err)
	assert.True(t, started)
	assert.Equal(t, transportHTTP, tr.Mode)
	assert.Equal(t, "http://127.0.0.1:12345", tr.URL)
}

func TestConfigureServeBackgroundCommandSetsProcessAttributes(t *testing.T) {
	t.Parallel()
	requireConfiguredServeBackgroundSysProcAttr(t)
}

func writeTooNewSQLiteDB(t *testing.T, dir string) string {
	t.Helper()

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
	return dbPath
}

func TestStartServeBackgroundProcessRejectsNewerArchiveBeforeLaunch(t *testing.T) {
	dir := runtimeTestDir(t)
	dbPath := writeTooNewSQLiteDB(t, dir)
	child, _, err := startServeBackgroundProcess(t.Context(), config.Config{
		DataDir: dir, DBPath: dbPath,
	}, []string{"-test.run=^$"})
	if child != nil {
		t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	}
	require.Error(t, err)
	assert.True(t, db.IsDataVersionTooNew(err))
	assert.Contains(t, err.Error(), "Use an AgentsView build")
	assert.Nil(t, child)
	assert.NoFileExists(t, serveLogPath(dir))
}

func TestBackgroundServeFailureIncludesCurrentLaunchOutput(t *testing.T) {
	const childEnv = "AGENTSVIEW_BACKGROUND_FAILURE_OUTPUT_HELPER"
	if os.Getenv(childEnv) == "1" {
		fmt.Fprintln(os.Stderr, "opening database: permission denied")
		os.Exit(1)
	}
	for _, autostart := range []bool{false, true} {
		t.Run(fmt.Sprintf("autostart=%t", autostart), func(t *testing.T) {
			dir := runtimeTestDir(t)
			logPath := serveLogPath(dir)
			require.NoError(t, os.WriteFile(logPath, []byte("old unrelated failure\n"), 0o600))
			start := func(ctx context.Context, cfg config.Config, args []string) (*exec.Cmd, string, error) {
				logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
				require.NoError(t, err)
				defer logFile.Close()
				child := exec.CommandContext(t.Context(), os.Args[0],
					"-test.run=^TestBackgroundServeFailureIncludesCurrentLaunchOutput$")
				child.Env = append(os.Environ(), childEnv+"=1")
				child.Stderr = logFile
				stdout, err := child.StdoutPipe()
				require.NoError(t, err)
				require.NoError(t, child.Start())
				// EOF means the helper has exited and written its error. Wait here
				// so process startup cannot race the caller's readiness timeout.
				// The caller still owns child.Wait and collects the exit error.
				_, err = io.Copy(io.Discard, stdout)
				require.NoError(t, err)
				return child, logPath, nil
			}
			oldEnsure, oldRun := startServeBackgroundProcessForEnsure, startServeBackgroundProcessForRun
			startServeBackgroundProcessForEnsure, startServeBackgroundProcessForRun = start, start
			t.Cleanup(func() {
				startServeBackgroundProcessForEnsure, startServeBackgroundProcessForRun = oldEnsure, oldRun
			})
			cfg := config.Config{DataDir: dir}
			var err error
			if autostart {
				_, err = ensureBackgroundServe(t.Context(), &cfg, time.Second, true)
			} else {
				_, err = startServeBackground(t.Context(), cfg, []string{"serve"}, serveReplacementOptions{}, backgroundLaunchPolicy{})
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "opening database: permission denied")
			assert.NotContains(t, err.Error(), "old unrelated failure")
			assert.Contains(t, err.Error(), logPath)
		})
	}
}

// requireConfiguredServeBackgroundSysProcAttr builds the background serve
// command, applies configureServeBackgroundCommand, and returns the resulting
// non-nil SysProcAttr for platform-specific assertions.
func requireConfiguredServeBackgroundSysProcAttr(t *testing.T) *syscall.SysProcAttr {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "agentsview")
	configureServeBackgroundCommand(cmd)
	require.NotNil(t, cmd.SysProcAttr)
	return cmd.SysProcAttr
}

func TestStartServeBackgroundProcessPreservesLifetimeAfterLauncherCancellation(t *testing.T) {
	const childAddress = "AGENTSVIEW_TEST_BACKGROUND_ADDRESS"
	if address := os.Getenv(childAddress); address != "" {
		var dialer net.Dialer
		conn, err := dialer.DialContext(t.Context(), "tcp", address)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
		var message [1]byte
		_, err = conn.Read(message[:])
		require.NoError(t, err)
		require.Empty(t, os.Getenv(updateRestartPersistentEnvVar))
		_, err = conn.Write([]byte(os.Getenv(persistentDaemonEnvVar)))
		require.NoError(t, err)
		return
	}
	for _, tc := range []struct {
		parent     string
		persistent bool
		want       string
	}{
		{"false", true, "true"}, {"true", false, "false"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Setenv(persistentDaemonEnvVar, tc.parent)
			t.Setenv(updateRestartPersistentEnvVar, "true")
			listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer listener.Close()
			require.NoError(t, listener.SetDeadline(time.Now().Add(10*time.Second)))
			t.Setenv(childAddress, listener.Addr().String())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			child, _, err := startServeBackgroundProcess(ctx, config.Config{DataDir: t.TempDir(), PersistentDaemon: tc.persistent},
				[]string{"-test.run=^TestStartServeBackgroundProcessPreservesLifetimeAfterLauncherCancellation$"})
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = child.Process.Kill()
				_ = child.Wait()
			})
			cancel()
			conn, err := listener.AcceptTCP()
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
			_, err = conn.Write([]byte("x"))
			require.NoError(t, err)
			reply := make([]byte, len(tc.want))
			_, err = io.ReadFull(conn, reply)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(reply))
			require.NoError(t, child.Wait())
		})
	}
}

func TestReplacementDoesNotRepeatWaitForServingFallback(t *testing.T) {
	dir := runtimeTestDir(t)
	holdExternalDaemonStartLock(t, dir)
	host, port := testPingServer(t)
	createTime, ok := processCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	writeStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))
	waited, err := waitForExternalServeStartupBeforeReplacement(t.Context(), dir, "", time.Second)
	require.NoError(t, err)
	assert.False(t, waited, "a serving fallback must advance to replacement while retaining its start lock")
}

func TestBackgroundServeSelectsLaunchLifetime(t *testing.T) {
	for _, tc := range []struct {
		name         string
		updateIntent string
		persistent   bool
	}{{"fresh", "", false}, {"update", "true", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testDataDir(t)
			t.Setenv(persistentDaemonEnvVar, "true")
			t.Setenv(updateRestartPersistentEnvVar, tc.updateIntent)
			host, port := testPingServer(t)
			old := startServeBackgroundProcessForRun
			t.Cleanup(func() { startServeBackgroundProcessForRun = old })
			launched := false
			startServeBackgroundProcessForRun = func(ctx context.Context, cfg config.Config, args []string) (*exec.Cmd, string, error) {
				launched = true
				assert.Equal(t, tc.persistent, cfg.PersistentDaemon)
				_, err := WriteDaemonRuntimeWithAuthAndNoSync(nil, dir, host, port, buildinfo.Version, "", false, false, true, nil)
				require.NoError(t, err)
				child := exec.CommandContext(t.Context(), "sleep", "2")
				require.NoError(t, child.Start())
				t.Cleanup(func() { _ = child.Process.Kill() })
				return child, "", nil
			}
			runServeBackground(t.Context(), config.Config{DataDir: dir, Host: host, Port: port}, []string{"serve", "--background"}, serveReplacementOptions{})
			assert.True(t, launched)
		})
	}
}

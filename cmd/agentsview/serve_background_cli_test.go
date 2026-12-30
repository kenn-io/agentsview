package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
)

func TestServeBackgroundReplaceCommandUsesParentReplacementUnderLaunchLock(
	t *testing.T,
) {
	dir := clitest.DataDir(t)
	host, port := runtimetest.PingServer(t)
	_, err := runtimestate.WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)
	clitest.SetTestVersion(t, "1.0.0")

	oldArgs := os.Args
	os.Args = []string{
		"agentsview", "serve", "--background", "--replace", "--port", "0",
		"--base-path", "/av",
	}
	t.Cleanup(func() { os.Args = oldArgs })

	var stopped bool
	daemontest.StubStopDaemonRuntimeForUpgrade(t, func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		stopped = true
		require.NotNil(t, rt)
		lock, ok := daemonctl.AcquireBackgroundLaunchLock(dir)
		if ok {
			_ = lock.Unlock()
		}
		assert.False(t, ok,
			"background replacement stop must run under launch lock")
		runtimestate.RemoveDaemonRuntime(dir)
		return nil
	})

	newHost, newPort := runtimetest.PingServer(t)
	oldStart := daemonctl.StartServeBackgroundProcessForRun
	var gotArgs []string
	daemonctl.StartServeBackgroundProcessForRun = func(ctx context.Context,
		_ config.Config, arguments []string,
	) (*exec.Cmd, string, error) {
		gotArgs = append([]string(nil), arguments...)
		assert.NotContains(t, arguments, "--replace")
		assert.NotContains(t, arguments, "--background")
		_, err := runtimestate.WriteDaemonRuntime(dir, newHost, newPort, "1.0.0", false)
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "sleep", "2")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, "test.log", nil
	}
	t.Cleanup(func() {
		daemonctl.StartServeBackgroundProcessForRun = oldStart
		runtimestate.RemoveDaemonRuntime(dir)
	})

	_, err = clitest.ExecuteCommand(
		newRootCommand(), "serve", "--background", "--replace", "--port", "0",
		"--base-path", "/av",
	)

	require.NoError(t, err)
	assert.True(t, stopped)
	assert.Equal(t, []string{"serve", "--port", "0", "--base-path", "/av"}, gotArgs)
}

func TestServeCommandParsesBackgroundFlag(t *testing.T) {
	dataDir := clitest.DataDir(t)

	cmd := newServeCommand()
	require.NoError(t, cmd.Flags().Parse([]string{"--background", "--port", "9090"}))
	got, err := cmd.Flags().GetBool("background")
	require.NoError(t, err)
	assert.True(t, got)

	cfg := cli.MustLoadConfig(cmd)
	assert.Equal(t, 9090, cfg.Port)
	assert.Equal(t, filepath.Join(dataDir, "sessions.db"), cfg.DBPath)
}

func TestRunServeBackgroundLaunchErrorIncludesServeHelpHint(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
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

	daemonctl.StartServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, logPath, errors.New("starting server: fork failed")
	}
	daemonctl.RunServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background"},
		daemonctl.ServeReplacementOptions{},
	)
}

func TestRunServeBackgroundReadinessErrorIncludesServeHelpHint(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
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

	daemonctl.StartServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
		if err := child.Start(); err != nil {
			return nil, logPath, err
		}
		return child, logPath, nil
	}
	daemonctl.RunServeBackground(t.Context(),
		config.Config{DataDir: dir},
		[]string{"serve", "--background"},
		daemonctl.ServeReplacementOptions{},
	)
}

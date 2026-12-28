package main

import (
	"context"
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

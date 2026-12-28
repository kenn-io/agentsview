package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/kit/daemon"
)

func executeServeCommand(
	t *testing.T, deps daemonctl.DaemonCommandDeps, out io.Writer, args ...string,
) error {
	t.Helper()
	cmd := newServeCommandWithDaemonDeps(deps)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestDaemonCommandRegistrationAndSurface(t *testing.T) {
	root := newRootCommand()
	daemonCmd, _, err := root.Find([]string{"daemon"})
	require.NoError(t, err)
	require.Equal(t, "daemon", daemonCmd.Name())
	assert.Equal(t, cli.GroupCore, daemonCmd.GroupID)

	names := make(map[string]bool)
	for _, cmd := range daemonCmd.Commands() {
		names[cmd.Name()] = true
		assert.Nil(t, cmd.Flags().Lookup("host"))
		assert.Nil(t, cmd.Flags().Lookup("no-sync"))
	}
	assert.Equal(t, map[string]bool{
		"restart": true, "start": true, "status": true, "stop": true,
	}, names)

	help, err := clitest.ExecuteCommand(root, "--help")
	require.NoError(t, err)
	assert.Contains(t, help, "daemon")
}

func TestServeRestartDelegatesToCanonicalWriterOnlyRestart(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "requires POSIX sleep/process signals")
	deps, out := daemontest.DaemonCommandTestDeps(t)
	dir := runtimetest.RuntimeTestDir(t)
	pid, _ := clitest.StartReapedSleepProcess(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok, "read-only child create time must be available")
	rec := runtimetest.WritableRecord(pid, "")
	rec.Metadata[runtimestate.RuntimeReadOnly] = "true"
	rec.Metadata[runtimestate.RuntimeCreateTime] = strconv.FormatInt(createTime, 10)
	path, err := runtimetest.WriteRuntimeRecord(dir, rec)
	require.NoError(t, err)
	deps.ResolveDataDir = func() (string, error) { return dir, nil }
	deps.MkdirAll = func(path string, _ os.FileMode) error {
		assert.Equal(t, dir, path)
		return nil
	}
	deps.LoadConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}, nil
	}
	deps.WritableRecords = runtimestate.WritableDaemonRecords
	stopCalls := 0
	deps.StopProcess = func(daemon.RuntimeRecord, time.Duration) error {
		stopCalls++
		return nil
	}
	var gotPolicy daemonctl.BackgroundLaunchPolicy
	deps.StartBackground = func(ctx context.Context,
		_ config.Config, args []string, _ daemonctl.ServeReplacementOptions,
		policy daemonctl.BackgroundLaunchPolicy,
	) (daemonctl.BackgroundLaunchResult, error) {
		assert.Equal(t, []string{"serve"}, args)
		gotPolicy = policy
		return daemonctl.BackgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 315},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true,
		}, nil
	}

	require.NoError(t, executeServeCommand(t, *deps, out, "restart"))
	assert.Zero(t, stopCalls, "read-only servers must not be stopped")
	assert.True(t, daemon.ProcessAlive(pid), "read-only server must remain alive")
	assert.FileExists(t, path, "read-only runtime record must survive restart")
	assert.True(t, gotPolicy.ConfigOnly)
	assert.Equal(t, "daemon restart", gotPolicy.Operation)
	assert.False(t, gotPolicy.Attached)
	assert.Nil(t, gotPolicy.OnLaunch)
	assert.Nil(t, gotPolicy.OnProgress)
	assert.Contains(t, out.String(), "started (was not running)")
}

func TestServeRestartRejectsServeFlagsAndArguments(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "host", args: []string{"restart", "--host", "0.0.0.0"}},
		{name: "no sync", args: []string{"restart", "--no-sync"}},
		{name: "host before subcommand", args: []string{"--host", "0.0.0.0", "restart"}},
		{name: "no sync before subcommand", args: []string{"--no-sync", "restart"}},
		{name: "argument", args: []string{"restart", "extra"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, out := daemontest.DaemonCommandTestDeps(t)
			starts := 0
			deps.StartBackground = func(context.Context,
				config.Config, []string, daemonctl.ServeReplacementOptions,
				daemonctl.BackgroundLaunchPolicy,
			) (daemonctl.BackgroundLaunchResult, error) {
				starts++
				return daemonctl.BackgroundLaunchResult{}, nil
			}

			err := executeServeCommand(t, *deps, out, tt.args...)
			require.Error(t, err)
			assert.Zero(t, starts)
		})
	}
}

func TestRestartCommandSelectsLifetime(t *testing.T) {
	for _, tc := range []struct {
		command                    string
		persistent, wantPersistent bool
	}{
		{"serve", false, false}, {"serve", true, true}, {"daemon", false, true},
	} {
		t.Run(fmt.Sprintf("%s/persistent=%v", tc.command, tc.persistent), func(t *testing.T) {
			deps, out := daemontest.DaemonCommandTestDeps(t)
			rec := runtimetest.WritableRecord(79, "")
			rec.Metadata[runtimestate.RuntimePersistent] = strconv.FormatBool(tc.persistent)
			deps.WritableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{rec}, nil
			}
			deps.StartBackground = func(_ context.Context, _ config.Config, _ []string, _ daemonctl.ServeReplacementOptions, policy daemonctl.BackgroundLaunchPolicy) (daemonctl.BackgroundLaunchResult, error) {
				assert.Equal(t, tc.wantPersistent, policy.Persistent)
				return daemonctl.BackgroundLaunchResult{Started: true, Runtime: &runtimestate.DaemonRuntime{Record: runtimetest.WritableRecord(80, "")}}, nil
			}
			if tc.command == "serve" {
				require.NoError(t, executeServeCommand(t, *deps, out, "restart"))
			} else {
				require.NoError(t, daemontest.ExecuteDaemonCommand(t, *deps, out, "restart"))
			}
		})
	}
}

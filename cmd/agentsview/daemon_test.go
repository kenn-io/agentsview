package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/kit/daemon"
)

func daemonCommandTestDeps(t *testing.T) (*daemonCommandDeps, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	out := new(bytes.Buffer)
	deps := defaultDaemonCommandDeps()
	deps.persistRuntime = func(context.Context, config.Config, *runtimestate.DaemonRuntime) error { return nil }
	deps.resolveDataDir = func() (string, error) { return dir, nil }
	deps.mkdirAll = func(path string, mode os.FileMode) error {
		assert.Equal(t, dir, path)
		return nil
	}
	deps.loadConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}, nil
	}
	deps.loadReadOnlyConfig = deps.loadConfig
	deps.acquireLaunchLockWithError = func(string) (daemonLaunchLock, bool, error) {
		return &clitest.DaemonLaunchLock{}, true, nil
	}
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return nil, nil }
	deps.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return nil, nil }
	deps.isStarting = func(context.Context, string) bool { return false }
	deps.readStartupState = func(string) *runtimestate.StartupState { return nil }
	deps.startBackground = func(ctx context.Context,
		cfg config.Config, args []string, opts serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		return backgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 314},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true, LogPath: filepath.Join(dir, "serve.log"), childPID: 314,
		}, nil
	}
	deps.waitContendedLaunch = func(context.Context, string) daemonLaunchObservation {
		return daemonLaunchObservation{LockHeld: true}
	}
	deps.stopTargetConfirmed = func(daemon.RuntimeRecord, string) bool { return true }
	deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error { return nil }
	deps.stopCaddy = func(io.Writer, daemon.RuntimeRecord) error { return nil }
	deps.validateConfig = func(config.Config) error { return nil }
	deps.checkDataVersion = func(context.Context, string) error { return nil }
	deps.probeRecord = func(rec daemon.RuntimeRecord, _ string) (daemon.PingInfo, bool) {
		return daemon.PingInfo{PID: rec.PID}, true
	}
	deps.now = func() time.Time { return time.Unix(200, 0) }
	return &deps, out
}

func executeDaemonCommand(
	t *testing.T, deps daemonCommandDeps, out io.Writer, args ...string,
) error {
	t.Helper()
	cmd := newDaemonCommandWithDeps(deps)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func executeServeCommand(
	t *testing.T, deps daemonCommandDeps, out io.Writer, args ...string,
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

func TestDaemonCommandRejectsArgumentsAndServeFlags(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	for _, subcommand := range []string{"start", "status", "stop", "restart"} {
		t.Run(subcommand+" arg", func(t *testing.T) {
			out.Reset()
			err := executeDaemonCommand(t, *deps, out, subcommand, "extra")
			require.Error(t, err)
			assert.ErrorContains(t, err, "unknown command")
		})
		for _, flag := range []string{"--host", "--no-sync"} {
			t.Run(subcommand+" "+flag, func(t *testing.T) {
				out.Reset()
				err := executeDaemonCommand(t, *deps, out, subcommand, flag)
				require.Error(t, err)
				assert.ErrorContains(t, err, "unknown flag")
			})
		}
	}
}

func TestDaemonStartUsesConfigOnlyPolicyAndIsIdempotent(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	var gotArgs []string
	var gotPolicy backgroundLaunchPolicy
	deps.startBackground = func(ctx context.Context,
		cfg config.Config, args []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		gotArgs = append([]string(nil), args...)
		gotPolicy = policy
		return backgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{Record: daemon.RuntimeRecord{PID: 41}, Host: "127.0.0.1", Port: 9090},
		}, nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "start"))
	assert.Equal(t, []string{"serve"}, gotArgs)
	assert.True(t, gotPolicy.ConfigOnly)
	assert.True(t, gotPolicy.Persistent)
	assert.Equal(t, "daemon start", gotPolicy.Operation)
	assert.True(t, gotPolicy.Attached)
	assert.NotNil(t, gotPolicy.OnLaunch)
	assert.NotNil(t, gotPolicy.OnProgress)
	assert.Contains(t, out.String(), "already running")
	assert.Contains(t, out.String(), "pid 41")
}

func TestDaemonStartStreamsProgressUntilReady(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.startBackground = func(ctx context.Context,
		_ config.Config, _ []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		assert.True(t, policy.Attached)
		require.NotNil(t, policy.OnLaunch)
		require.NotNil(t, policy.OnProgress)

		policy.OnLaunch(92, "/data/serve.log")
		policy.OnProgress(&runtimestate.StartupState{Phase: "opening database"}, 2*time.Second)
		policy.OnProgress(&runtimestate.StartupState{
			Phase: "initial sync", Detail: "claude: 120/450 sessions (27%)",
		}, 6*time.Second)
		policy.OnProgress(&runtimestate.StartupState{Phase: "starting HTTP server"}, 18*time.Second)
		return backgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 92},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true, childPID: 92, LogPath: "/data/serve.log",
		}, nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "start"))
	assert.Equal(t, "Starting agentsview (pid 92)...\n"+
		"  log: /data/serve.log\n"+
		"  opening database (2s)\n"+
		"  initial sync: claude: 120/450 sessions (27%) (6s)\n"+
		"  starting HTTP server (18s)\n"+
		"agentsview running at http://127.0.0.1:8080 (pid 92)\n", out.String())
}

func TestDaemonStartCancellationLeavesChildRunning(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	ctx, cancel := context.WithCancel(t.Context())
	deps.startBackground = func(ctx context.Context,
		_ config.Config, _ []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		policy.OnLaunch(93, "/data/serve.log")
		cancel()
		return backgroundLaunchResult{
			Started: true, childPID: 93, LogPath: "/data/serve.log",
		}, context.Canceled
	}

	cmd := newDaemonCommandWithDeps(*deps)
	cmd.SetContext(ctx)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"start"})
	err := cmd.Execute()

	require.Error(t, err)
	require.ErrorContains(t, err, "pid 93")
	require.ErrorContains(t, err, "/data/serve.log")
	require.ErrorContains(t, err, "child continues running")
	require.ErrorContains(t, err, "agentsview daemon status")
	assert.Contains(t, out.String(), "Starting agentsview (pid 93)...")
}

func TestDaemonStopUsesStartupStateFallbackWhileStarting(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.isStarting = func(context.Context, string) bool { return true }
	deps.readStartupState = func(string) *runtimestate.StartupState {
		return &runtimestate.StartupState{
			PID: 77, Version: "v1.2.3-test", CreateTime: "123456789",
			Phase: "starting HTTP server", CaddyPID: 88,
			CaddyCreateTime: "222222222",
		}
	}
	var stopped daemon.RuntimeRecord
	deps.stopTargetConfirmed = func(rec daemon.RuntimeRecord, _ string) bool {
		return rec.PID == 77 && rec.Metadata[runtimestate.RuntimeCreateTime] == "123456789"
	}
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		stopped = rec
		return nil
	}
	var cleaned daemon.RuntimeRecord
	deps.stopCaddy = func(_ io.Writer, rec daemon.RuntimeRecord) error {
		cleaned = rec
		return nil
	}

	err := executeDaemonCommand(t, *deps, out, "stop")
	require.NoError(t, err)
	assert.Equal(t, 77, stopped.PID)
	assert.Equal(t, "v1.2.3-test", stopped.Version)
	assert.Equal(t, "88", cleaned.Metadata[runtimestate.RuntimeCaddyPID])
	assert.Equal(t, "222222222", cleaned.Metadata[runtimestate.RuntimeCaddyCreateTime])
	assert.Contains(t, out.String(), "Stopped agentsview (pid 77).")
	assert.NotContains(t, out.String(), "starting up")
}

func TestDaemonStopUsesStartupStateFallbackWhenRuntimeStoreInspectionFails(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return nil, errors.New("store unavailable")
	}
	deps.writableRuntime = func(context.Context, string, string) *runtimestate.DaemonRuntime {
		return &runtimestate.DaemonRuntime{Record: runtimetest.WritableRecord(76, ""), RuntimeFallback: true}
	}
	var stopped daemon.RuntimeRecord
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		stopped = rec
		return nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "stop"))
	assert.Equal(t, 76, stopped.PID)
	assert.Contains(t, out.String(), "Stopped agentsview (pid 76).")
}

func TestDaemonStopRegisteredRuntimePreservesStartupGuard(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	deps.isStarting = func(context.Context, string) bool { return true }
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{runtimetest.WritableRecord(78, "runtime.json")}, nil
	}

	err := executeDaemonCommand(t, *deps, out, "stop")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "startup is still in progress")
}

func TestDaemonStartUsesStartupStateFallbackWhileStarting(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.isStarting = func(context.Context, string) bool { return true }
	deps.writableRuntime = func(context.Context, string, string) *runtimestate.DaemonRuntime {
		return &runtimestate.DaemonRuntime{
			Record:          runtimetest.WritableRecord(79, ""),
			Host:            "127.0.0.1",
			Port:            8079,
			RuntimeFallback: true,
		}
	}
	starts := 0
	deps.startBackground = func(context.Context,
		config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		starts++
		return backgroundLaunchResult{}, nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "start"))
	assert.Zero(t, starts)
	assert.Contains(t, out.String(), "already running")
	assert.Contains(t, out.String(), "8079")
}

func TestDaemonStartPersistentStartupNeverLaunches(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	deps.isStarting = func(context.Context, string) bool { return true }
	deps.readStartupState = func(string) *runtimestate.StartupState {
		return &runtimestate.StartupState{PID: 77, StartedAt: time.Unix(100, 0), LogPath: "/tmp/serve.log", Phase: "sync"}
	}
	started := 0
	deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
		started++
		return backgroundLaunchResult{}, nil
	}

	err := executeDaemonCommand(t, *deps, out, "start")
	require.Error(t, err)
	require.ErrorContains(t, err, "startup is still in progress")
	require.ErrorContains(t, err, "pid 77")
	require.ErrorContains(t, err, "/tmp/serve.log")
	require.ErrorContains(t, err, "verify")
	assert.Equal(t, 0, started)
}

func TestDaemonStartLateStartupLockDoesNotReportSuccess(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	starting := false
	deps.isStarting = func(context.Context, string) bool { return starting }
	deps.readStartupState = func(string) *runtimestate.StartupState {
		return &runtimestate.StartupState{PID: 78, LogPath: "/tmp/late-serve.log"}
	}
	deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
		starting = true
		return backgroundLaunchResult{}, nil
	}

	err := executeDaemonCommand(t, *deps, out, "start")
	require.Error(t, err)
	require.ErrorContains(t, err, "startup is still in progress")
	require.ErrorContains(t, err, "pid 78")
	assert.NotContains(t, out.String(), "pid 0")
}

func TestDaemonStartLaunchContentionTerminalStates(t *testing.T) {
	tests := []struct {
		name        string
		observation daemonLaunchObservation
		wantErr     string
	}{
		{
			name: "failed lock reacquire after writable publication",
			observation: daemonLaunchObservation{Records: []daemon.RuntimeRecord{
				runtimetest.WritableRecord(21, "/runtime/21.json"),
			}},
			wantErr: "launch is still in progress",
		},
		{
			name: "multiple published writables",
			observation: daemonLaunchObservation{Records: []daemon.RuntimeRecord{
				runtimetest.WritableRecord(31, "/runtime/31.json"),
				runtimetest.WritableRecord(32, "/runtime/32.json"),
			}},
			wantErr: "multiple writable agentsview daemons",
		},
		{
			name: "persistent startup snapshot",
			observation: daemonLaunchObservation{LockHeld: true, Starting: true, Snapshot: &runtimestate.StartupState{
				PID: 22, StartedAt: time.Unix(100, 0), LogPath: "/tmp/serve.log", Phase: "opening database",
			}},
			wantErr: "startup is still in progress",
		},
		{
			name:        "persistent launch lock without snapshot",
			observation: daemonLaunchObservation{LockHeld: true},
			wantErr:     "launch is still in progress",
		},
		{
			name:        "owner failed without publishing",
			observation: daemonLaunchObservation{},
			wantErr:     "startup failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, out := daemonCommandTestDeps(t)
			loadCalls, startCalls := 0, 0
			deps.acquireLaunchLockWithError = func(string) (daemonLaunchLock, bool, error) { return nil, false, nil }
			deps.waitContendedLaunch = func(context.Context, string) daemonLaunchObservation { return tt.observation }
			deps.loadConfig = func() (config.Config, error) { loadCalls++; return config.Config{}, nil }
			deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
				startCalls++
				return backgroundLaunchResult{}, nil
			}

			err := executeDaemonCommand(t, *deps, out, "start")
			require.ErrorContains(t, err, tt.wantErr)
			assert.Equal(t, 0, loadCalls, "contender must not read or write config")
			assert.Equal(t, 0, startCalls, "contender must never start a second writer")
		})
	}
}

func TestDaemonStatusRendersStoppedStartingReadOnlyAndIncompatible(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(*daemonCommandDeps)
		wanted   []string
		unwanted []string
	}{
		{name: "stopped", setup: func(*daemonCommandDeps) {}, wanted: []string{"No agentsview daemon is running"}},
		{name: "starting", setup: func(d *daemonCommandDeps) {
			d.isStarting = func(context.Context, string) bool { return true }
			d.readStartupState = func(string) *runtimestate.StartupState {
				return &runtimestate.StartupState{
					PID: 9, Version: "v1.2.3-starting", StartedAt: time.Unix(100, 0),
					Phase: "sync", LogPath: "/tmp/log",
				}
			}
		}, wanted: []string{"starting", "pid:     9", "version: v1.2.3-starting", "phase:   sync", "/tmp/log"}},
		{name: "read only", setup: func(d *daemonCommandDeps) {
			d.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				rec := runtimetest.WritableRecord(10, "/runtime/10.json")
				rec.Metadata[runtimestate.RuntimeReadOnly] = "true"
				return []daemon.RuntimeRecord{rec}, nil
			}
		}, wanted: []string{"No agentsview daemon is running."}, unwanted: []string{"running at", "mode:    read-only"}},
		{name: "incompatible", setup: func(d *daemonCommandDeps) {
			d.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				rec := runtimetest.WritableRecord(11, "/runtime/11.json")
				rec.Metadata[runtimestate.RuntimeAPIVersion] = "0"
				return []daemon.RuntimeRecord{rec}, nil
			}
			d.probeRecord = func(rec daemon.RuntimeRecord, _ string) (daemon.PingInfo, bool) {
				return daemon.PingInfo{PID: rec.PID}, true
			}
		}, wanted: []string{"incompatible", "pid:     11", "API version"}},
		{name: "running", setup: func(d *daemonCommandDeps) {
			d.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{runtimetest.WritableRecord(12, "/runtime/12.json")}, nil
			}
			d.probeRecord = func(rec daemon.RuntimeRecord, _ string) (daemon.PingInfo, bool) {
				return daemon.PingInfo{PID: rec.PID}, true
			}
		}, wanted: []string{"running at http://127.0.0.1:8012", "pid:     12", "version: 1.2.3", "uptime:"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, out := daemonCommandTestDeps(t)
			tt.setup(deps)
			require.NoError(t, executeDaemonCommand(t, *deps, out, "status"))
			for _, wanted := range tt.wanted {
				assert.Contains(t, out.String(), wanted)
			}
			for _, unwanted := range tt.unwanted {
				assert.NotContains(t, out.String(), unwanted)
			}
		})
	}
}

func TestDaemonStatusNamesServeLogWhenStopped(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	dataDir, err := deps.resolveDataDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(
		runtimestate.ServeLogPath(dataDir), []byte("fatal: boom\n"), 0o600,
	))

	require.NoError(t, executeDaemonCommand(t, *deps, out, "status"))

	assert.Equal(t,
		"No agentsview daemon is running.\nLogs: "+runtimestate.ServeLogPath(dataDir)+"\n",
		out.String())
}

func TestDaemonStartContentionStartLockWithoutSnapshotUsesRecoveryError(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	deps.acquireLaunchLockWithError = func(string) (daemonLaunchLock, bool, error) { return nil, false, nil }
	deps.waitContendedLaunch = func(context.Context, string) daemonLaunchObservation {
		return daemonLaunchObservation{LockHeld: true, Starting: true}
	}

	err := executeDaemonCommand(t, *deps, out, "start")
	require.Error(t, err)
	require.ErrorContains(t, err, "startup is still in progress")
	require.ErrorContains(t, err, "runtime publication may have failed")
	require.ErrorContains(t, err, runtimestate.StartupStateFileName)
	assert.NotContains(t, err.Error(), "launch is still in progress")
}

func TestDaemonStartContentionHeldStartLockWinsOverPreexistingRecord(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	deps.acquireLaunchLockWithError = func(string) (daemonLaunchLock, bool, error) { return nil, false, nil }
	deps.waitContendedLaunch = func(context.Context, string) daemonLaunchObservation {
		return daemonLaunchObservation{
			LockHeld: true,
			Starting: true,
			Snapshot: &runtimestate.StartupState{PID: 140, LogPath: "/tmp/serve.log"},
			Records: []daemon.RuntimeRecord{
				runtimetest.WritableRecord(141, "/runtime/141.json"),
			},
		}
	}
	configLoads, starts := 0, 0
	deps.loadConfig = func() (config.Config, error) {
		configLoads++
		return config.Config{}, nil
	}
	deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
		starts++
		return backgroundLaunchResult{}, nil
	}

	err := executeDaemonCommand(t, *deps, out, "start")
	require.Error(t, err)
	require.ErrorContains(t, err, "startup is still in progress")
	require.ErrorContains(t, err, "pid 140")
	assert.NotContains(t, out.String(), "already running")
	assert.Zero(t, configLoads)
	assert.Zero(t, starts)
}

func TestDaemonStatusListsEveryWriterAndSurfacesInspectionErrors(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	deps.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{
			runtimetest.WritableRecord(31, "/runtime/31.json"),
			runtimetest.WritableRecord(32, "/runtime/32.json"),
		}, nil
	}
	require.NoError(t, executeDaemonCommand(t, *deps, out, "status"))
	assert.Contains(t, out.String(), "single-writer invariant")
	assert.Contains(t, out.String(), "pid:     31")
	assert.Contains(t, out.String(), "pid:     32")

	out.Reset()
	deps.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return nil, errors.New("store unavailable")
	}
	err := executeDaemonCommand(t, *deps, out, "status")
	require.Error(t, err)
	require.ErrorContains(t, err, "store unavailable")

	deps.loadReadOnlyConfig = func() (config.Config, error) { return config.Config{}, errors.New("bad config") }
	err = executeDaemonCommand(t, *deps, out, "status")
	require.Error(t, err)
	assert.ErrorContains(t, err, "bad config")
}

func TestDaemonStatusUsesStartupStateFallbackWhenRuntimeStoreInspectionFails(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return nil, errors.New("store unavailable")
	}
	deps.writableRuntime = func(context.Context, string, string) *runtimestate.DaemonRuntime {
		return &runtimestate.DaemonRuntime{
			Record:          runtimetest.WritableRecord(54, ""),
			Host:            "127.0.0.1",
			Port:            8054,
			RuntimeFallback: true,
		}
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "status"))
	assert.Contains(t, out.String(), "pid:     54")
	assert.Contains(t, out.String(), "runtime record unwritten")
}

func TestDaemonStatusNotRespondingIsUseful(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{runtimetest.WritableRecord(55, "/runtime/55.json")}, nil
	}
	deps.probeRecord = func(daemon.RuntimeRecord, string) (daemon.PingInfo, bool) {
		return daemon.PingInfo{}, false
	}
	require.NoError(t, executeDaemonCommand(t, *deps, out, "status"))
	assert.Contains(t, out.String(), "not responding")
	assert.Contains(t, out.String(), "pid:     55")
	assert.Contains(t, out.String(), "/runtime/55.json")
}

func TestDaemonStatusUsesPingVersionAsAuthoritative(t *testing.T) {
	endpoint := runtimetest.NewPingDaemon(t)
	for _, tt := range []struct {
		name          string
		recordVersion string
	}{
		{name: "missing runtime version"},
		{name: "stale runtime version", recordVersion: "stale-record-version"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := runtimetest.WritableRecord(os.Getpid(), "")
			rec.Version = tt.recordVersion
			rec.Address = endpoint.Addr
			rec.Metadata[runtimestate.RuntimeHost] = endpoint.Host
			rec.Metadata[runtimestate.RuntimePort] = strconv.Itoa(endpoint.Port)

			deps, out := daemonCommandTestDeps(t)
			deps.statusRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{rec}, nil
			}
			deps.probeRecord = probeDaemonRecord

			require.NoError(t, executeDaemonCommand(t, *deps, out, "status"))
			assert.Contains(t, out.String(), "version: test")
			assert.NotContains(t, out.String(), "stale-record-version")
		})
	}
}

func TestDaemonStatusDiscoversAuthenticatedLegacyDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	const token = "status-secret"
	endpoint, legacyPath := writeAuthenticatedProbeableLegacyRuntime(
		t, dir, token, runtimestate.LegacyStateFile{Version: buildinfo.Version},
	)
	deps, out := daemonCommandTestDeps(t)
	deps.loadReadOnlyConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir, AuthToken: token}, nil
	}
	deps.statusRecords = daemonStatusRecords

	require.NoError(t, executeDaemonCommand(t, *deps, out, "status"))
	assert.Contains(t, out.String(), "running at")
	assert.Contains(t, out.String(), fmt.Sprintf("pid:     %d", os.Getpid()))
	assert.Contains(t, out.String(), fmt.Sprintf(":%d", endpoint.Port))
	clitest.AssertPathRemoved(t, legacyPath, "authenticated legacy state should migrate")
}

func TestDaemonStopDiscoversAuthenticatedLegacyDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	const token = "stop-secret"
	_, legacyPath := writeAuthenticatedProbeableLegacyRuntime(
		t, dir, token, runtimestate.LegacyStateFile{Version: buildinfo.Version},
	)
	deps, out := daemonCommandTestDeps(t)
	deps.resolveDataDir = func() (string, error) { return dir, nil }
	deps.mkdirAll = func(path string, _ os.FileMode) error {
		assert.Equal(t, dir, path)
		return nil
	}
	deps.loadConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir, AuthToken: token}, nil
	}
	deps.writableRecords = runtimestate.WritableDaemonRecords
	var stopped []int
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		stopped = append(stopped, rec.PID)
		return nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "stop"))
	assert.Equal(t, []int{os.Getpid()}, stopped)
	assert.Contains(t, out.String(), fmt.Sprintf("pid %d", os.Getpid()))
	clitest.AssertPathRemoved(t, legacyPath, "authenticated legacy state should migrate")
}

func TestDaemonStopPrevalidatesEveryWriterBeforeSignalling(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	records := []daemon.RuntimeRecord{
		runtimetest.WritableRecord(61, "/runtime/61.json"),
		runtimetest.WritableRecord(62, "/runtime/62.json"),
	}
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return records, nil }
	var prevalidated []int
	deps.stopTargetConfirmed = func(rec daemon.RuntimeRecord, _ string) bool {
		prevalidated = append(prevalidated, rec.PID)
		return rec.PID != 61
	}
	var signalled []int
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		signalled = append(signalled, rec.PID)
		return nil
	}

	err := executeDaemonCommand(t, *deps, out, "stop")
	require.Error(t, err)
	require.ErrorContains(t, err, "pid 61")
	require.ErrorContains(t, err, "/runtime/61.json")
	require.ErrorContains(t, err, "verify")
	assert.Equal(t, []int{61, 62}, prevalidated, "every target must be checked before stop can return")
	assert.Empty(t, signalled)
}

func TestDaemonStopStartingConfigFailureAndContentionSignalNobody(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*daemonCommandDeps)
		want  string
	}{
		{name: "launch contention", setup: func(d *daemonCommandDeps) {
			d.acquireLaunchLockWithError = func(string) (daemonLaunchLock, bool, error) { return nil, false, nil }
		}, want: "launch lock"},
		{name: "config failure", setup: func(d *daemonCommandDeps) {
			d.loadConfig = func() (config.Config, error) { return config.Config{}, errors.New("bad config") }
		}, want: "bad config"},
		{name: "start lock with confirmed record", setup: func(d *daemonCommandDeps) {
			d.isStarting = func(context.Context, string) bool { return true }
			d.readStartupState = func(string) *runtimestate.StartupState {
				return &runtimestate.StartupState{PID: 71, LogPath: "/tmp/serve.log"}
			}
			d.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{runtimetest.WritableRecord(72, "/runtime/72.json")}, nil
			}
		}, want: "startup is still in progress"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, out := daemonCommandTestDeps(t)
			tt.setup(deps)
			signals := 0
			deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error { signals++; return nil }
			err := executeDaemonCommand(t, *deps, out, "stop")
			require.Error(t, err)
			require.ErrorContains(t, err, tt.want)
			assert.Zero(t, signals)
		})
	}
}

func TestDaemonStopMultipleWritersAndRepeatIsIdempotent(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	records := []daemon.RuntimeRecord{
		runtimetest.WritableRecord(81, "/runtime/81.json"),
		runtimetest.WritableRecord(82, "/runtime/82.json"),
	}
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) { return records, nil }
	var stopped, caddy []int
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error { stopped = append(stopped, rec.PID); return nil }
	deps.stopCaddy = func(_ io.Writer, rec daemon.RuntimeRecord) error {
		caddy = append(caddy, rec.PID)
		return nil
	}
	require.NoError(t, executeDaemonCommand(t, *deps, out, "stop"))
	assert.Equal(t, []int{81, 82}, stopped)
	assert.Equal(t, []int{81, 82}, caddy)
	assert.Contains(t, out.String(), "pid 81")
	assert.Contains(t, out.String(), "pid 82")

	records = nil
	out.Reset()
	require.NoError(t, executeDaemonCommand(t, *deps, out, "stop"))
	assert.Contains(t, out.String(), "not running")
}

func TestDaemonRestartValidatesBeforeStoppingAndUsesFreshConfig(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	dataDir := t.TempDir()
	deps.resolveDataDir = func() (string, error) { return dataDir, nil }
	deps.mkdirAll = func(path string, _ os.FileMode) error {
		assert.Equal(t, dataDir, path)
		return nil
	}
	rec := runtimetest.WritableRecord(91, "/runtime/91.json")
	rec.Metadata[runtimestate.RuntimeNoSync] = "true"
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{rec}, nil
	}
	var order []string
	deps.loadConfig = func() (config.Config, error) {
		order = append(order, "config")
		return config.Config{DataDir: dataDir, DBPath: "/fresh/sessions.db", NoSync: true}, nil
	}
	deps.checkDataVersion = func(ctx context.Context, path string) error {
		order = append(order, "data")
		assert.Equal(t, "/fresh/sessions.db", path)
		return nil
	}
	deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error { order = append(order, "stop"); return nil }
	deps.startBackground = func(ctx context.Context, cfg config.Config, args []string, _ serveReplacementOptions, policy backgroundLaunchPolicy) (backgroundLaunchResult, error) {
		order = append(order, "start")
		assert.True(t, cfg.NoSync, "loader result reaches config-only lower layer, which clears runtime NoSync")
		assert.Equal(t, []string{"serve"}, args)
		assert.True(t, policy.ConfigOnly)
		assert.Equal(t, "daemon restart", policy.Operation)
		return backgroundLaunchResult{Runtime: &runtimestate.DaemonRuntime{Record: daemon.RuntimeRecord{PID: 92}, Host: "127.0.0.1", Port: 8080}, Started: true, LogPath: "/fresh/serve.log"}, nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "restart"))
	assert.Equal(t, []string{"config", "data", "stop", "start"}, order)
	assert.Contains(t, out.String(), "restarted")
}

func TestDaemonRestartStreamsProgressUntilReady(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{runtimetest.WritableRecord(91, "/runtime/91.json")}, nil
	}
	deps.startBackground = func(ctx context.Context,
		_ config.Config, _ []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		assert.True(t, policy.Attached)
		require.NotNil(t, policy.OnLaunch)
		require.NotNil(t, policy.OnProgress)

		policy.OnLaunch(92, "/data/serve.log")
		policy.OnProgress(&runtimestate.StartupState{Phase: "opening database"}, 2*time.Second)
		policy.OnProgress(&runtimestate.StartupState{Phase: "opening database"}, 4*time.Second)
		policy.OnProgress(&runtimestate.StartupState{
			Phase: "initial sync", Detail: "claude: 120/450 sessions (27%)",
		}, 6*time.Second)
		policy.OnProgress(&runtimestate.StartupState{
			Phase: "initial sync", Detail: "claude: 120/450 sessions (27%)",
		}, 8*time.Second)
		policy.OnProgress(&runtimestate.StartupState{
			Phase: "initial sync", Detail: "claude: 120/450 sessions (27%)",
		}, 11*time.Second)
		policy.OnProgress(nil, 12*time.Second)
		policy.OnProgress(&runtimestate.StartupState{Detail: "incomplete snapshot"}, 13*time.Second)
		policy.OnProgress(&runtimestate.StartupState{Phase: "starting HTTP server"}, 18*time.Second)
		return backgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 92},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true, childPID: 92, LogPath: "/data/serve.log",
		}, nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "restart"))
	assert.Equal(t, "Stopped agentsview (pid 91).\n"+
		"Starting agentsview (pid 92)...\n"+
		"  log: /data/serve.log\n"+
		"  opening database (2s)\n"+
		"  initial sync: claude: 120/450 sessions (27%) (6s)\n"+
		"  initial sync: claude: 120/450 sessions (27%) (11s)\n"+
		"  starting HTTP server (18s)\n"+
		"agentsview restarted at http://127.0.0.1:8080 (pid 92)\n", out.String())
}

func TestDaemonRestartProgressHeartbeatUsesUnroundedElapsed(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	progress := runtimestate.DaemonLaunchProgressWriter{W: &out}
	startedAt := time.Unix(100, 0)
	state := &runtimestate.StartupState{StartedAt: startedAt, Phase: "initial sync"}

	progress.Progress(state, runtimestate.StartupSnapshotElapsed(
		state, startedAt, startedAt.Add(1400*time.Millisecond),
	))
	progress.Progress(state, runtimestate.StartupSnapshotElapsed(
		state, startedAt, startedAt.Add(5600*time.Millisecond),
	))
	assert.Equal(t, "  initial sync (1s)\n", out.String(),
		"4.2 seconds of unchanged progress must not emit a heartbeat")
	progress.Progress(state, runtimestate.StartupSnapshotElapsed(
		state, startedAt, startedAt.Add(6400*time.Millisecond),
	))

	assert.Equal(t,
		"  initial sync (1s)\n"+
			"  initial sync (6s)\n",
		out.String(),
	)
}

func TestDaemonRestartCancellationLeavesReplacementRunning(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{runtimetest.WritableRecord(91, "/runtime/91.json")}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	var stopped []int
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		stopped = append(stopped, rec.PID)
		return nil
	}
	deps.startBackground = func(ctx context.Context,
		_ config.Config, _ []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		policy.OnLaunch(92, "/data/serve.log")
		cancel()
		return backgroundLaunchResult{
			Started: true, childPID: 92, LogPath: "/data/serve.log",
		}, context.Canceled
	}

	cmd := newDaemonCommandWithDeps(*deps)
	cmd.SetContext(ctx)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"restart"})
	err := cmd.Execute()

	require.Error(t, err)
	require.ErrorContains(t, err, "pid 92")
	require.ErrorContains(t, err, "/data/serve.log")
	require.ErrorContains(t, err, "child continues running")
	require.ErrorContains(t, err, "agentsview daemon status")
	assert.Equal(t, []int{91}, stopped,
		"cancellation must not stop the replacement child")
	assert.Contains(t, out.String(), "Starting agentsview (pid 92)...")
}

func TestDaemonRestartStoppedStartsAndReadOnlySurvives(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	dir := runtimetest.RuntimeTestDir(t)
	rec := runtimetest.WritableRecord(os.Getpid(), "")
	rec.Metadata[runtimestate.RuntimeReadOnly] = "true"
	path, err := runtimetest.WriteRuntimeRecord(dir, rec)
	require.NoError(t, err)
	deps.resolveDataDir = func() (string, error) { return dir, nil }
	deps.mkdirAll = func(path string, mode os.FileMode) error {
		assert.Equal(t, dir, path)
		return nil
	}
	deps.loadConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}, nil
	}
	deps.writableRecords = runtimestate.WritableDaemonRecords
	stopCalls := 0
	deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error { stopCalls++; return nil }
	require.NoError(t, executeDaemonCommand(t, *deps, out, "restart"))
	assert.Zero(t, stopCalls)
	assert.FileExists(t, path, "restart must preserve the read-only runtime")
	assert.Contains(t, out.String(), "started (was not running)")
}

func TestServeRestartDelegatesToCanonicalWriterOnlyRestart(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "requires POSIX sleep/process signals")
	deps, out := daemonCommandTestDeps(t)
	dir := runtimetest.RuntimeTestDir(t)
	pid, _ := clitest.StartReapedSleepProcess(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(pid)
	require.True(t, ok, "read-only child create time must be available")
	rec := runtimetest.WritableRecord(pid, "")
	rec.Metadata[runtimestate.RuntimeReadOnly] = "true"
	rec.Metadata[runtimestate.RuntimeCreateTime] = strconv.FormatInt(createTime, 10)
	path, err := runtimetest.WriteRuntimeRecord(dir, rec)
	require.NoError(t, err)
	deps.resolveDataDir = func() (string, error) { return dir, nil }
	deps.mkdirAll = func(path string, _ os.FileMode) error {
		assert.Equal(t, dir, path)
		return nil
	}
	deps.loadConfig = func() (config.Config, error) {
		return config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}, nil
	}
	deps.writableRecords = runtimestate.WritableDaemonRecords
	stopCalls := 0
	deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error {
		stopCalls++
		return nil
	}
	var gotPolicy backgroundLaunchPolicy
	deps.startBackground = func(ctx context.Context,
		_ config.Config, args []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		assert.Equal(t, []string{"serve"}, args)
		gotPolicy = policy
		return backgroundLaunchResult{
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
			deps, out := daemonCommandTestDeps(t)
			starts := 0
			deps.startBackground = func(context.Context,
				config.Config, []string, serveReplacementOptions,
				backgroundLaunchPolicy,
			) (backgroundLaunchResult, error) {
				starts++
				return backgroundLaunchResult{}, nil
			}

			err := executeServeCommand(t, *deps, out, tt.args...)
			require.Error(t, err)
			assert.Zero(t, starts)
		})
	}
}

func TestDaemonRestartFailurePathsSignalNobody(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*daemonCommandDeps)
		want  string
	}{
		{name: "data version", setup: func(d *daemonCommandDeps) {
			d.checkDataVersion = func(context.Context, string) error { return errors.New("data too new") }
		}, want: "data too new"},
		{name: "persistent start", setup: func(d *daemonCommandDeps) {
			d.isStarting = func(context.Context, string) bool { return true }
			d.readStartupState = func(string) *runtimestate.StartupState {
				return &runtimestate.StartupState{PID: 111, LogPath: "/tmp/log"}
			}
		}, want: "startup is still in progress"},
		{name: "unconfirmed", setup: func(d *daemonCommandDeps) {
			d.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{runtimetest.WritableRecord(112, "/runtime/112.json")}, nil
			}
			d.stopTargetConfirmed = func(daemon.RuntimeRecord, string) bool { return false }
		}, want: "pid 112"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, out := daemonCommandTestDeps(t)
			tt.setup(deps)
			signals := 0
			deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error { signals++; return nil }
			err := executeDaemonCommand(t, *deps, out, "restart")
			require.Error(t, err)
			require.ErrorContains(t, err, tt.want)
			assert.Zero(t, signals)
		})
	}
}

func TestDaemonRestartUsesStartupStateFallbackWhileStarting(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.isStarting = func(context.Context, string) bool { return true }
	deps.readStartupState = func(string) *runtimestate.StartupState {
		return &runtimestate.StartupState{
			PID: 113, Version: "v1.2.3-test", CreateTime: "987654321",
			Phase: "initial sync", Persistent: true,
		}
	}
	deps.stopTargetConfirmed = func(rec daemon.RuntimeRecord, _ string) bool {
		return rec.PID == 113 && rec.Metadata[runtimestate.RuntimeCreateTime] == "987654321"
	}
	var stopped daemon.RuntimeRecord
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		stopped = rec
		return nil
	}
	deps.startBackground = func(ctx context.Context,
		_ config.Config, args []string, _ serveReplacementOptions,
		policy backgroundLaunchPolicy,
	) (backgroundLaunchResult, error) {
		assert.Equal(t, []string{"serve"}, args)
		assert.Equal(t, "daemon restart", policy.Operation)
		assert.True(t, policy.Persistent)
		return backgroundLaunchResult{
			Runtime: &runtimestate.DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 315},
				Host:   "127.0.0.1", Port: 8080,
			},
			Started: true,
		}, nil
	}

	require.NoError(t, runDaemonRestart(t.Context(), out, *deps))
	assert.Equal(t, 113, stopped.PID)
	assert.Contains(t, out.String(), "restarted")
	assert.NotContains(t, out.String(), "startup is still in progress")
}

func TestDaemonRestartUsesStartupStateFallbackWhenRuntimeStoreInspectionFails(t *testing.T) {
	t.Parallel()
	deps, out := daemonCommandTestDeps(t)
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return nil, errors.New("store unavailable")
	}
	deps.writableRuntime = func(context.Context, string, string) *runtimestate.DaemonRuntime {
		return &runtimestate.DaemonRuntime{Record: runtimetest.WritableRecord(114, ""), RuntimeFallback: true}
	}
	var stopped daemon.RuntimeRecord
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		stopped = rec
		return nil
	}

	require.NoError(t, executeDaemonCommand(t, *deps, out, "restart"))
	assert.Equal(t, 114, stopped.PID)
	assert.Contains(t, out.String(), "restarted")
}

func TestDaemonMutationsPreserveRuntimeStoreInspectionErrorWithoutFallback(t *testing.T) {
	for _, command := range []string{"stop", "restart"} {
		t.Run(command, func(t *testing.T) {
			deps, out := daemonCommandTestDeps(t)
			deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return nil, errors.New("store unavailable")
			}

			err := executeDaemonCommand(t, *deps, out, command)
			require.Error(t, err)
			assert.ErrorContains(t, err, "store unavailable")
		})
	}
}

func TestDaemonRestartInvalidServeConfigDoesNotStopOrStart(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name:    "non-loopback host without auth",
			cfg:     config.Config{Host: "0.0.0.0", Port: 8080},
			wantErr: "require_auth",
		},
		{
			name:    "unsupported proxy",
			cfg:     config.Config{Host: "127.0.0.1", Port: 8080, Proxy: config.ProxyConfig{Mode: "nginx"}},
			wantErr: "unsupported proxy mode",
		},
		{
			name: "https proxy without TLS files",
			cfg: config.Config{
				Host: "127.0.0.1", Port: 8080,
				PublicURL: "https://viewer.example.test",
				Proxy:     config.ProxyConfig{Mode: "caddy", Bin: os.Args[0]},
			},
			wantErr: "requires both tls_cert and tls_key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, out := daemonCommandTestDeps(t)
			tt.cfg.DataDir = t.TempDir()
			tt.cfg.DBPath = filepath.Join(tt.cfg.DataDir, "sessions.db")
			deps.resolveDataDir = func() (string, error) { return tt.cfg.DataDir, nil }
			deps.mkdirAll = func(path string, _ os.FileMode) error {
				assert.Equal(t, tt.cfg.DataDir, path)
				return nil
			}
			deps.loadConfig = func() (config.Config, error) { return tt.cfg, nil }
			deps.validateConfig = managedcaddy.ValidateServeConfig
			deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{runtimetest.WritableRecord(121, "/runtime/121.json")}, nil
			}
			dataChecks, signals, starts := 0, 0, 0
			deps.checkDataVersion = func(context.Context, string) error { dataChecks++; return nil }
			deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error { signals++; return nil }
			deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
				starts++
				return backgroundLaunchResult{}, nil
			}

			err := executeDaemonCommand(t, *deps, out, "restart")
			require.Error(t, err)
			require.ErrorContains(t, err, "daemon restart: invalid config")
			require.ErrorContains(t, err, tt.wantErr)
			assert.Zero(t, dataChecks)
			assert.Zero(t, signals)
			assert.Zero(t, starts)
		})
	}
}

func TestDaemonRestartChildFailureIncludesLogAndHeldLock(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	lock := &clitest.DaemonLaunchLock{}
	lockAcquisitions := 0
	deps.acquireLaunchLockWithError = func(string) (daemonLaunchLock, bool, error) {
		lockAcquisitions++
		return lock, true, nil
	}
	deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
		return []daemon.RuntimeRecord{runtimetest.WritableRecord(131, "/runtime/131.json")}, nil
	}
	var order []string
	deps.stopProcess = func(rec daemon.RuntimeRecord, _ time.Duration) error {
		assert.Equal(t, 131, rec.PID)
		assert.False(t, lock.Unlocked, "restart must hold the launch lock while stopping")
		order = append(order, "stop")
		return nil
	}
	deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
		assert.False(t, lock.Unlocked, "restart must retain launch lock across stop/start gap")
		order = append(order, "start")
		return backgroundLaunchResult{LogPath: "/tmp/serve.log"}, errors.New("child exited")
	}
	err := executeDaemonCommand(t, *deps, out, "restart")
	require.Error(t, err)
	require.ErrorContains(t, err, "child exited")
	require.ErrorContains(t, err, "/tmp/serve.log")
	assert.Equal(t, []string{"stop", "start"}, order)
	assert.Equal(t, 1, lockAcquisitions)
	assert.True(t, lock.Unlocked)
}

func TestDaemonStartConfigFailureReturnsError(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	deps.loadConfig = func() (config.Config, error) { return config.Config{}, errors.New("config invalid") }
	err := executeDaemonCommand(t, *deps, out, "start")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config invalid")
}

func TestDaemonStartPromotesAutomaticDaemon(t *testing.T) {
	for _, tc := range []struct{ fallback, contended bool }{{false, false}, {false, true}, {true, false}} {
		t.Run(fmt.Sprintf("fallback=%v/contention=%v", tc.fallback, tc.contended), func(t *testing.T) {
			dir := clitest.DataDir(t)
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), Host: "127.0.0.1", PublicURL: "http://viewer.example.test"}
			database, err := db.Open(t.Context(), cfg.DBPath)
			require.NoError(t, err)
			defer database.Close()
			ts := httptest.NewUnstartedServer(nil)
			ep := clitest.DaemonEndpoint{Host: "127.0.0.1", Port: ts.Listener.Addr().(*net.TCPAddr).Port}
			cfg.Port = ep.Port
			ts.Config.Handler = server.New(cfg, database, nil, server.WithBasePath("/av"), server.WithVersion(server.VersionInfo{Version: buildinfo.Version}), server.WithDaemonPersistence(func() error { return runtimestate.PublishPersistentDaemon(cfg.DataDir) })).Handler()
			ts.Start()
			defer ts.Close()
			runtimestate.MarkDaemonStarting(t.Context(), dir)
			t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
			writer := runtimestate.NewStartupStateWriter(dir, time.Now)
			writer.State.IdleTimeout = "2s"
			writer.SetPhase("starting HTTP server")
			if tc.fallback {
				path, err := runtimestate.RuntimeStore(dir).Path(os.Getpid())
				require.NoError(t, err)
				require.NoError(t, os.Mkdir(path, 0o700))
			}
			_, err = runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(&runtimestate.DaemonLifetime{IdleTimeout: 2 * time.Second}, dir, ep.Host, ep.Port, buildinfo.Version, cfg.PublicURL+"/av", false, false, true, nil)
			if tc.fallback {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
			require.NotNil(t, rt)
			assert.Equal(t, tc.fallback, rt.RuntimeFallback)
			deps, out := daemonCommandTestDeps(t)
			deps.resolveDataDir = func() (string, error) { return dir, nil }
			deps.mkdirAll = os.MkdirAll
			deps.loadConfig = func() (config.Config, error) { return cfg, nil }
			deps.writableRuntime = func(_ context.Context, dataDir, token string) *runtimestate.DaemonRuntime {
				return runtimestate.FindWritableDaemonRuntime(t.Context(), dataDir, token)
			}
			deps.persistRuntime = persistDaemonRuntime
			if tc.contended {
				attempts := 0
				deps.acquireLaunchLockWithError = func(string) (daemonLaunchLock, bool, error) {
					attempts++
					return &clitest.DaemonLaunchLock{}, attempts > 1, nil
				}
				deps.waitContendedLaunch = func(context.Context, string) daemonLaunchObservation {
					return daemonLaunchObservation{Records: []daemon.RuntimeRecord{rt.Record}}
				}
			}
			deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
				require.FailNow(t, "promotion must keep the running daemon in place")
				return backgroundLaunchResult{}, nil
			}
			require.NoError(t, runDaemonStart(t.Context(), out, *deps))
			after := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
			require.NotNil(t, after)
			assert.True(t, after.Persistent)
			require.NotNil(t, after.IdleTimeout)
			assert.Zero(t, *after.IdleTimeout)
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
			deps, out := daemonCommandTestDeps(t)
			rec := runtimetest.WritableRecord(79, "")
			rec.Metadata[runtimestate.RuntimePersistent] = strconv.FormatBool(tc.persistent)
			deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{rec}, nil
			}
			deps.startBackground = func(_ context.Context, _ config.Config, _ []string, _ serveReplacementOptions, policy backgroundLaunchPolicy) (backgroundLaunchResult, error) {
				assert.Equal(t, tc.wantPersistent, policy.Persistent)
				return backgroundLaunchResult{Started: true, Runtime: &runtimestate.DaemonRuntime{Record: runtimetest.WritableRecord(80, "")}}, nil
			}
			if tc.command == "serve" {
				require.NoError(t, executeServeCommand(t, *deps, out, "restart"))
			} else {
				require.NoError(t, executeDaemonCommand(t, *deps, out, "restart"))
			}
		})
	}
}

func TestDaemonStartReplacesOlderAutomaticDaemon(t *testing.T) {
	deps, out := daemonCommandTestDeps(t)
	clitest.SetTestVersion(t, "1.1.0")
	rt := runtimestate.DaemonRuntimeFromRecord(runtimetest.WritableRecord(79, ""))
	rt.Record.Version = "1.0.0"
	deps.writableRuntime = func(context.Context, string, string) *runtimestate.DaemonRuntime { return rt }
	promoted, replaced := false, false
	deps.persistRuntime = func(context.Context, config.Config, *runtimestate.DaemonRuntime) error {
		promoted = true
		return errors.New("old daemon has no persistence endpoint")
	}
	deps.startBackground = func(_ context.Context, _ config.Config, _ []string, _ serveReplacementOptions, policy backgroundLaunchPolicy) (backgroundLaunchResult, error) {
		replaced = true
		return backgroundLaunchResult{Started: true, Runtime: &runtimestate.DaemonRuntime{Record: runtimetest.WritableRecord(80, ""), Persistent: true}}, nil
	}
	require.NoError(t, runDaemonStart(t.Context(), out, *deps))
	assert.True(t, replaced)
	assert.False(t, promoted)
}

func TestDaemonStartReturnsFallbackPromotionError(t *testing.T) {
	clitest.SetTestVersion(t, "1.1.0")
	deps, out := daemonCommandTestDeps(t)
	incumbent := &runtimestate.DaemonRuntime{Record: daemon.RuntimeRecord{Version: "1.0.0"}, RuntimeFallback: true}
	deps.writableRuntime = func(context.Context, string, string) *runtimestate.DaemonRuntime { return incumbent }
	rejected := errors.New("persistence operation unavailable")
	deps.persistRuntime = func(_ context.Context, _ config.Config, rt *runtimestate.DaemonRuntime) error {
		assert.Same(t, incumbent, rt)
		return rejected
	}
	deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
		require.FailNow(t, "eligible daemon should be promoted in place")
		return backgroundLaunchResult{}, nil
	}
	require.ErrorIs(t, runDaemonStart(t.Context(), out, *deps), rejected)
}

func TestDaemonStartRejectsMultipleWritersBeforeReuse(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "requires a long-lived child process")
	clitest.SetTestVersion(t, "1.0.0")
	for _, persistent := range []bool{false, true} {
		t.Run(strconv.FormatBool(persistent), func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			host, port := runtimetest.PingServer(t)
			first := runtimetest.DaemonRuntimeRecord(host, port, clitest.WithRuntimeVersion("1.0.0"))
			first.Metadata[runtimestate.RuntimePersistent] = strconv.FormatBool(persistent)
			_, err := runtimetest.WriteRuntimeRecord(dir, first)
			require.NoError(t, err)
			otherPID := clitest.StartSleepProcess(t)
			_, err = runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord("127.0.0.1", 9101, clitest.WithRuntimePID(otherPID)))
			require.NoError(t, err)
			require.NotNil(t, runtimestate.FindWritableDaemonRuntime(t.Context(), dir))
			deps, out := daemonCommandTestDeps(t)
			deps.resolveDataDir = func() (string, error) { return dir, nil }
			deps.mkdirAll = os.MkdirAll
			deps.loadConfig = func() (config.Config, error) { return config.Config{DataDir: dir}, nil }
			deps.writableRuntime = func(_ context.Context, dir, token string) *runtimestate.DaemonRuntime {
				return runtimestate.FindWritableDaemonRuntime(t.Context(), dir, token)
			}
			promoted := false
			deps.persistRuntime = func(context.Context, config.Config, *runtimestate.DaemonRuntime) error { promoted = true; return nil }
			deps.startBackground = func(context.Context, config.Config, []string, serveReplacementOptions, backgroundLaunchPolicy) (backgroundLaunchResult, error) {
				require.FailNow(t, "multiple writers must be rejected before launch")
				return backgroundLaunchResult{}, nil
			}
			err = runDaemonStart(t.Context(), out, *deps)
			require.ErrorContains(t, err, "multiple writable agentsview daemons")
			require.ErrorContains(t, err, strconv.Itoa(os.Getpid()))
			require.ErrorContains(t, err, strconv.Itoa(otherPID))
			assert.False(t, promoted)
		})
	}
}

func TestPersistDaemonRuntimeReportsRequestFailure(t *testing.T) {
	for _, tc := range []struct {
		status int
		cause  string
		want   string
	}{
		{http.StatusInternalServerError, "publishing lifetime: disk full", "HTTP 500 Internal Server Error"},
		{http.StatusNotFound, "404 page not found", "HTTP 404 Not Found"},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/daemon/persist", r.URL.Path)
				if tc.status == http.StatusNotFound {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"error":%q}`, tc.cause)
			}))
			defer ts.Close()
			endpoint, err := url.Parse(ts.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(endpoint.Port())
			require.NoError(t, err)
			err = persistDaemonRuntime(t.Context(), config.Config{}, &runtimestate.DaemonRuntime{Record: daemon.RuntimeRecord{Version: buildinfo.Version}, Host: endpoint.Hostname(), Port: port})
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, tc.cause)
			require.ErrorContains(t, err, "agentsview daemon restart")
		})
	}
}

// Windows can report process exit before releasing its file locks.
func TestDaemonRestartWaitsForStoppedWriter(t *testing.T) {
	for _, cancelWait := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel-%t", cancelWait), func(t *testing.T) {
			deps, out := daemonCommandTestDeps(t)
			cfg, err := deps.loadConfig()
			require.NoError(t, err)
			lock, err := runtimestate.TryAcquireWriteOwnerLock(cfg.DataDir)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, lock.Close()) })
			stopped := make(chan struct{})
			deps.writableRecords = func(context.Context, string, string) ([]daemon.RuntimeRecord, error) {
				return []daemon.RuntimeRecord{runtimetest.WritableRecord(91, "")}, nil
			}
			deps.stopProcess = func(daemon.RuntimeRecord, time.Duration) error {
				close(stopped)
				return nil
			}
			launched := make(chan struct{}, 1)
			deps.startBackground = func(ctx context.Context, cfg config.Config, _ []string, _ serveReplacementOptions, _ backgroundLaunchPolicy) (backgroundLaunchResult, error) {
				launched <- struct{}{}
				replacementLock, err := runtimestate.TryAcquireWriteOwnerLock(runtimestate.WriteLockDataDir(cfg))
				if err != nil {
					return backgroundLaunchResult{}, err
				}
				return backgroundLaunchResult{Started: true, Runtime: &runtimestate.DaemonRuntime{Record: daemon.RuntimeRecord{PID: 92}}}, replacementLock.Close()
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- runDaemonRestart(ctx, out, *deps) }()
			<-stopped
			// Hold the real file lock after the stop callback, as Windows may do.
			select {
			case <-launched:
				require.FailNow(t, "replacement launched before the stopped writer released its lock")
			case <-time.After(time.Second):
			}
			if cancelWait {
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
				assert.Empty(t, launched, "cancellation must prevent the replacement launch")
			} else {
				require.NoError(t, lock.Close())
				require.NoError(t, <-done)
				assert.Len(t, launched, 1)
			}
		})
	}
}

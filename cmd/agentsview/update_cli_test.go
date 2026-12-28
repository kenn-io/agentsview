package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/parser"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
)

func TestUpdateRestartPreservesPortChoice(t *testing.T) {
	for _, tt := range []struct {
		name      string
		ephemeral bool
		occupied  bool
	}{
		{name: "explicit port preserves forwarded URL"},
		{name: "explicit port rejects collision", occupied: true},
		{name: "explicit zero keeps automatic selection", ephemeral: true, occupied: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := clitest.DataDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(
				"port = 8080\npublic_url = \"http://viewer.example.test:8080\"\n"+
					"public_origins = [\"http://viewer.example.test:8080\"]\n",
			), 0o600))
			listener, port := clitest.HeldLoopbackPort(t)
			require.NoError(t, listener.Close())
			if tt.ephemeral {
				port = 0
			}
			cmd := newServeCommand()
			require.NoError(t, cmd.Flags().Parse([]string{"--port", strconv.Itoa(port)}))
			cfg, err := config.LoadPFlags(cmd.Flags())
			require.NoError(t, err)
			first, firstOpts, err := daemonctl.PrepareRunServeRuntimeConfig(cmd.Context(), cfg, 0, nil)
			require.NoError(t, err)
			// The first daemon stops before the update restarts it.
			require.NoError(t, firstOpts.Listener.Close())
			require.Equal(t, "http://viewer.example.test:8080", first.PublicURL)
			_, err = runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(nil,
				dir, first.Host, first.Port, "test", first.PublicURL, false, false, false, new(port),
			)
			require.NoError(t, err)
			oldStop := daemonctl.StopDaemonRuntimeForUpgrade
			daemonctl.StopDaemonRuntimeForUpgrade = func(ctx context.Context, _ config.Config, rt *runtimestate.DaemonRuntime) error {
				require.Equal(t, first.Port, rt.Port)
				return nil
			}
			t.Cleanup(func() { daemonctl.StopDaemonRuntimeForUpgrade = oldStop })
			stopped, err := daemonctl.StopWritableDaemonsForUpdate(cmd.Context(), config.Config{DataDir: dir})
			require.NoError(t, err)
			require.True(t, stopped.Stopped)
			if tt.occupied {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(first.Host, strconv.Itoa(first.Port)))
				require.NoError(t, err)
				t.Cleanup(func() { listener.Close() })
			}
			args := daemonctl.ServeBackgroundChildArgs(daemonctl.RestartDaemonAfterUpdateArgs(config.Config{}, stopped))
			cmd = newServeCommand()
			require.NoError(t, cmd.Flags().Parse(args[1:]))
			cfg, err = config.LoadPFlags(cmd.Flags())
			require.NoError(t, err)
			restartPort, err := cmd.Flags().GetInt("restart-port")
			require.NoError(t, err)
			restarted, restartedOpts, err := daemonctl.PrepareRunServeRuntimeConfig(cmd.Context(), cfg, restartPort, nil)
			if tt.occupied && !tt.ephemeral {
				require.ErrorContains(t, err, "requested port")
				return
			}
			require.NoError(t, err)
			require.NoError(t, restartedOpts.Listener.Close())
			assert.Equal(t, "http://viewer.example.test:8080", restarted.PublicURL)
			assert.Equal(t, []string{"http://viewer.example.test:8080"}, restarted.PublicOrigins)
			if tt.ephemeral {
				assert.Positive(t, restarted.Port)
				assert.NotEqual(t, first.Port, restarted.Port)
			} else {
				assert.Equal(t, first.Port, restarted.Port)
			}
		})
	}
}

func stubDistribution(t *testing.T, value string) {
	t.Helper()
	orig := buildinfo.Distribution
	buildinfo.Distribution = value
	t.Cleanup(func() { buildinfo.Distribution = orig })
}

func TestUpdateRefusesInstallForPackageManagedBuild(t *testing.T) {
	tests := []struct {
		name         string
		distribution string
		wantErr      string
	}{
		{
			name:         "homebrew",
			distribution: "homebrew",
			wantErr:      "Homebrew manages this installation; run `brew upgrade agentsview` instead",
		},
		{
			name:         "other package manager",
			distribution: "nix",
			wantErr:      "nix manages this installation; upgrade agentsview through it instead",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubDistribution(t, tt.distribution)
			dataDir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)

			_, err := clitest.ExecuteCommand(newRootCommand(), "update", "--yes")

			require.Error(t, err)
			assert.Equal(t, tt.wantErr, err.Error())
			// The refusal happens before any update check runs.
			assert.NoFileExists(t, filepath.Join(dataDir, "update_check.json"))
		})
	}
}

func TestUpdateInstallRunsForSelfUpdatingBuilds(t *testing.T) {
	tests := []struct {
		name         string
		distribution string
	}{
		{name: "source build", distribution: ""},
		{name: "official direct download", distribution: "kenn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubDistribution(t, tt.distribution)
			origVersion := buildinfo.Version
			buildinfo.Version = "1.0.0"
			t.Cleanup(func() { buildinfo.Version = origVersion })
			dataDir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
			// A fresh cached check for the running version lets the install
			// path finish without the network once it is past the refusal.
			cache := `{"checked_at":"` + time.Now().UTC().Format(time.RFC3339) +
				`","version":"v1.0.0"}`
			require.NoError(t, os.WriteFile(
				filepath.Join(dataDir, "update_check.json"), []byte(cache), 0o600,
			))

			out, err := clitest.ExecuteCommand(newRootCommand(), "update", "--yes")

			require.NoError(t, err)
			assert.Contains(t, out, "agentsview 1.0.0 is up to date.")
			assert.NotContains(t, out, "manages this installation")
		})
	}
}

func TestUpdateCheckGivesPackageManagerGuidance(t *testing.T) {
	tests := []struct {
		name         string
		distribution string
		wantGuidance bool
	}{
		{name: "homebrew", distribution: "homebrew", wantGuidance: true},
		{name: "source build", distribution: "", wantGuidance: false},
		{name: "official direct download", distribution: "kenn", wantGuidance: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubDistribution(t, tt.distribution)
			origVersion := buildinfo.Version
			buildinfo.Version = "dev"
			t.Cleanup(func() { buildinfo.Version = origVersion })
			dataDir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
			// A fresh cached check lets --check answer without the network.
			cache := `{"checked_at":"` + time.Now().UTC().Format(time.RFC3339) +
				`","version":"v9.9.9"}`
			require.NoError(t, os.WriteFile(
				filepath.Join(dataDir, "update_check.json"), []byte(cache), 0o600,
			))

			out, err := clitest.ExecuteCommand(newRootCommand(), "update", "--check")

			require.NoError(t, err)
			assert.Contains(t, out, "Latest release: v9.9.9")
			if tt.wantGuidance {
				assert.Contains(t, out, "run `brew upgrade agentsview` instead")
			} else {
				assert.NotContains(t, out, "manages this installation")
			}
		})
	}
}

func TestRestartDaemonAfterUpdatePreservesLifetime(t *testing.T) {
	const idle = 2 * time.Second
	// The temporary daemon starts last, so once it exits for being idle the
	// persistent one has been idle for longer.
	persistent := restartDaemonAfterUpdateFixture(t, true, idle)
	temporary := restartDaemonAfterUpdateFixture(t, false, idle)
	// Wait on the runtime record: finding the daemon pings it, which would keep
	// it from becoming idle.
	require.Eventually(t, func() bool {
		records, err := runtimestate.RuntimeStore(temporary).List()
		return assert.NoError(t, err) && len(records) == 0
	}, 20*time.Second, 20*time.Millisecond, "the temporary daemon must stop when idle")
	assert.NotNil(t, runtimestate.FindWritableDaemonRuntime(t.Context(), persistent), "the persistent daemon must keep running")
}

// restartDaemonAfterUpdateFixture starts a daemon, restarts it as an update
// does with the given idle timeout, and returns its data directory.
func restartDaemonAfterUpdateFixture(t *testing.T, persistent bool, idle time.Duration) string {
	t.Helper()
	dir := clitest.DataDir(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	t.Setenv("AGENTSVIEW_TEST_REAL_CLI", "1")
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("AGENTSVIEW_DAEMON_IDLE_TIMEOUT", "0s")
	var disabled []string
	for _, def := range parser.Registry {
		if def.FileBased || def.EnvVar != "" {
			disabled = append(disabled, strconv.Quote(string(def.Type)))
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("disabled_agents = ["+strings.Join(disabled, ",")+"]\n"+"host = \"127.0.0.1\"\nport = 0\nno_browser = true\nno_sync = true\ndisable_update_check = true\n[vector]\nenabled = false\n"), 0o600))
	cfg := config.Config{DataDir: dir}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, err := daemonctl.StopWritableDaemonsForUpdate(cleanupCtx, cfg)
		assert.NoError(t, err)
	})
	args := []string{"serve", "--background", "--no-sync"}
	out, err := exec.CommandContext(ctx, os.Args[0], args...).CombinedOutput()
	require.NoError(t, err, string(out))
	if persistent {
		out, err = exec.CommandContext(ctx, os.Args[0], "daemon", "start").CombinedOutput()
		require.NoError(t, err, string(out))
	}
	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	stopped, err := daemonctl.StopWritableDaemonsForUpdate(ctx, cfg)
	require.NoError(t, err)
	t.Setenv("AGENTSVIEW_DAEMON_IDLE_TIMEOUT", idle.String())
	require.NoError(t, daemonctl.RestartDaemonAfterUpdate(ctx, cfg, stopped))
	rt = runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.Equal(t, persistent, rt.Persistent)
	return dir
}

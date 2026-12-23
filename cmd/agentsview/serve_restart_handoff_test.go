package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"image/color"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/kit/daemon"
)

func TestServeRestartArgsPreserveLaunchOptions(t *testing.T) {
	t.Parallel()
	flags := newServeCommand().Flags()
	require.NoError(t, flags.Parse([]string{"--host=127.0.0.1", "--base-path=/example", "--public-origin=https://example.com", "--public-origin=https://example.org", "--allowed-subnet=192.0.2.0/24", "--no-sync", "--background", "--port=1234", "--skip-initial-sync"}))
	args := serveRestartArgs(flags)
	assert.Equal(t, []string{"--allowed-subnet=192.0.2.0/24", "--base-path=/example", "--host=127.0.0.1", "--no-sync=true", "--public-origin=https://example.com,https://example.org", "--skip-initial-sync=true"}, args)
}

// isolateServeTestHome points every config, data, and agent directory into a
// fresh temp dir and returns it with the data dir inside it.
func isolateServeTestHome(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	isolateCLISources(t, dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	t.Setenv("AGENTSVIEW_TEST_REAL_CLI", "1")
	t.Setenv("AGENTSVIEW_TEST_FIXED_PRICING", "1")
	// Without a token, every settings response runs the host's `gh auth
	// token`, which can take longer than the tests' one-second client timeout
	// on a busy Windows runner.
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "test-github-token")
	return dir, dataDir
}

// startRestartFixture starts an isolated server on an automatic loopback port
// and stops it at cleanup. The returned channel yields the foreground
// process's exit, then stays closed.
func startRestartFixture(t *testing.T, dataDir, mode string, args ...string) (*os.Process, <-chan error) {
	t.Helper()
	return startRestartFixtureAt(t, dataDir, mode, append([]string{"--host=127.0.0.1", "--port=0"}, args...)...)
}

// startRestartFixtureAt starts an isolated server with the caller's address
// flags, so the host can come from config.toml instead.
func startRestartFixtureAt(t *testing.T, dataDir, mode string, args ...string) (*os.Process, <-chan error) {
	t.Helper()
	args = append([]string{"serve", "--no-browser", "--no-update-check"}, args...)
	processCtx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	t.Cleanup(cancel)
	var done chan error
	var process *os.Process
	var output *syncBuffer
	if mode == "background" {
		out, err := exec.CommandContext(processCtx, os.Args[0], append(args, "--background")...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	} else {
		cmd := exec.CommandContext(processCtx, os.Args[0], args...)
		output = &syncBuffer{}
		cmd.Stdout = output
		cmd.Stderr = output
		configureRestartTestProcess(cmd)
		require.NoError(t, cmd.Start())
		process = cmd.Process
		done = make(chan error, 1)
		go func() { done <- cmd.Wait(); close(done) }()
	}
	t.Cleanup(func() {
		if mode == "background" {
			waitForBackgroundLaunchLock(t, dataDir)
		}
		ctx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		cfg, err := config.Load(nil)
		assert.NoError(t, err)
		_, err = stopWritableDaemonsForUpdate(ctx, config.Config{DataDir: dataDir, AuthToken: cfg.AuthToken})
		assert.NoError(t, err)
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				assert.Fail(t, "foreground server did not stop")
			}
			if t.Failed() && output != nil {
				if out := output.String(); out != "" {
					t.Logf("foreground server output:\n%s", out)
				}
			}
		}
	})
	return process, done
}

// waitForBackgroundLaunchLock waits for foreground or background startup to
// release its launch lock. A runtime record can appear before this release.
func waitForBackgroundLaunchLock(t *testing.T, dataDir string) {
	t.Helper()
	require.Eventually(t, func() bool {
		lock, acquired := acquireBackgroundLaunchLock(dataDir)
		if acquired {
			assert.NoError(t, lock.Unlock())
		}
		return acquired
	}, 30*time.Second, 100*time.Millisecond)
}

func waitForRestartRuntime(t *testing.T, dataDir string, token ...string) *DaemonRuntime {
	t.Helper()
	return waitForFixtureRuntime(t, dataDir, nil, token...)
}

func waitForFixtureRuntime(t *testing.T, dataDir string, done <-chan error, token ...string) *DaemonRuntime {
	t.Helper()
	var rt *DaemonRuntime
	var exitErr error
	var exited bool
	require.Eventually(t, func() bool {
		select {
		case exitErr = <-done:
			exited = true
			return true
		default:
		}
		rt = FindDaemonRuntime(t.Context(), dataDir, token...)
		return rt != nil
	}, 30*time.Second, 100*time.Millisecond)
	require.False(t, exited, "foreground server exited before publishing its runtime: %v", exitErr)
	return rt
}

func restartTestRequest(t *testing.T, method, url, body, token string) (*http.Response, error) {
	t.Helper()
	return restartRequest(t, 10*time.Second, method, url, body, token)
}

// restartRequest sends a request with the given client timeout; zero means the
// request ends only with the test's context.
func restartRequest(t *testing.T, timeout time.Duration, method, url, body, token string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Origin", strings.Join(strings.SplitN(url, "/", 4)[:3], "/"))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// Never reuse a connection to a server that may have just shut down.
	return (&http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
}

// restartTestSend sends a request that must succeed with the given status.
func restartTestSend(t *testing.T, method, url, body, token string, status int) {
	t.Helper()
	resp, err := restartTestRequest(t, method, url, body, token)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, "%s", data)
}

// restartTestInstance returns the answering server's instance, or "" when no
// server answers with the given token.
func restartTestInstance(t *testing.T, base, token string) string {
	t.Helper()
	resp, err := restartTestRequest(t, http.MethodGet, base+"/api/ping", "", token)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var ping struct {
		InstanceID string `json:"instance_id"`
	}
	if resp.StatusCode != http.StatusOK || json.UnmarshalRead(resp.Body, &ping) != nil {
		return ""
	}
	return ping.InstanceID
}

// restartAndWait requests a restart and returns the replacement once it
// answers and has published its runtime.
func restartAndWait(t *testing.T, dataDir, base, token string) *DaemonRuntime {
	t.Helper()
	previous := restartTestInstance(t, base, token)
	require.NotEmpty(t, previous)
	oldRuntime := waitForRestartRuntime(t, dataDir, token)
	restartTestSend(t, http.MethodPost, base+"/api/v1/daemon/restart", "", token, http.StatusOK)
	var runtime *DaemonRuntime
	require.Eventually(t, func() bool {
		replacement := restartTestInstance(t, base, token)
		runtime = FindDaemonRuntime(t.Context(), dataDir, token)
		return replacement != "" && replacement != previous && runtime != nil && runtime.Record.StartedAt.After(oldRuntime.Record.StartedAt)
	}, 30*time.Second, 100*time.Millisecond)
	return runtime
}

func TestServeRestartPreservesSkipInitialSyncAfterArchiveUpgrade(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	dbPath := filepath.Join(dataDir, "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, database.Close())
	markArchiveStale(t, dbPath)
	needsResync, _, _, err := db.ArchiveResyncState(t.Context(), dbPath)
	require.NoError(t, err)
	require.True(t, needsResync)

	output, err := os.CreateTemp(t.TempDir(), "server-output-*")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, output.Close()) })
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "serve", "--host=127.0.0.1", "--port=0", "--no-browser", "--no-update-check", "--skip-initial-sync", "--require-auth=false")
	cmd.Stdout = output
	cmd.Stderr = output
	configureRestartTestProcess(cmd)
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		ctx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		_, err := stopWritableDaemonsForUpdate(ctx, config.Config{DataDir: dataDir})
		assert.NoError(t, err)
		select {
		case <-done:
		case <-ctx.Done():
			assert.Fail(t, "foreground server did not stop")
		}
	})
	rt := waitForRestartRuntime(t, dataDir)
	base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
	// Opening SQLite here can prevent the daemon from replacing the archive
	// on Windows. Wait through HTTP until the daemon has finished the rebuild.
	require.Eventually(t, func() bool {
		resp, err := restartTestRequest(t, http.MethodGet, base+"/api/v1/sync/status", "", "")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var status struct {
			ArchiveStale   bool `json:"archive_stale"`
			StartupPending bool `json:"startup_pending"`
		}
		return resp.StatusCode == http.StatusOK && json.UnmarshalRead(resp.Body, &status) == nil && !status.ArchiveStale && !status.StartupPending
	}, 30*time.Second, 100*time.Millisecond)
	needsResync, _, _, err = db.ArchiveResyncState(t.Context(), dbPath)
	require.NoError(t, err)
	require.False(t, needsResync, "archive upgrade must finish before restart")
	restartAndWait(t, dataDir, base, "")
	contents, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	assert.NotContains(t, string(contents), "Running initial sync...")
}

func TestServeRestartHandoffAppliesImagePolicy(t *testing.T) {
	// Hold any escaped catalog fetch open to reproduce the sync-lock
	// contention without depending on a slow upstream service.
	requests := make(chan struct{}, 1)
	release := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case requests <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	t.Cleanup(func() { close(release) })
	t.Cleanup(func() { assert.Empty(t, requests, "restart fixtures must use fixed pricing catalogs") })
	t.Setenv("HTTPS_PROXY", proxy.URL)

	for _, mode := range []string{"foreground", "background"} {
		t.Run(mode, func(t *testing.T) {
			dir, dataDir := isolateServeTestHome(t)
			dir, err := filepath.EvalSymlinks(dir)
			require.NoError(t, err)
			codexDir := filepath.Join(dir, "empty", string(parser.AgentCodex))
			require.NoError(t, os.MkdirAll(filepath.Join(codexDir, "2024", "01", "01"), 0o755))
			process, done := startRestartFixture(t, dataDir, mode, "--base-path=/example", "--skip-initial-sync", "--require-auth=false")
			rt := waitForRestartRuntime(t, dataDir)
			if mode == "background" {
				output, err := exec.CommandContext(t.Context(), os.Args[0], "daemon", "start").CombinedOutput()
				require.NoError(t, err, "%s", output)
				rt = waitForRestartRuntime(t, dataDir)
				require.True(t, rt.Persistent)
			}
			base := fmt.Sprintf("http://127.0.0.1:%d/example", rt.Port)
			restartTestSend(t, http.MethodPut, base+"/api/v1/settings", `{"tool_result_images":"drop"}`, "", http.StatusOK)
			resp, err := restartTestRequest(t, http.MethodGet, base+"/api/v1/settings", "", "")
			require.NoError(t, err)
			var settings struct {
				AuthToken        string `json:"auth_token"`
				RestartSupported bool   `json:"restart_supported"`
			}
			require.NoError(t, json.UnmarshalRead(resp.Body, &settings))
			require.NoError(t, resp.Body.Close())
			assert.True(t, settings.RestartSupported)
			// Auth applies live; the replacement keeps it over the launch flag.
			restartTestSend(t, http.MethodPut, base+"/api/v1/settings", `{"require_auth":true}`, "", http.StatusOK)
			token := settings.AuthToken
			replacement := restartAndWait(t, dataDir, base, token)
			assert.Equal(t, rt.Record.PID, replacement.Record.PID)
			assert.Equal(t, rt.Port, replacement.Port)
			assert.Equal(t, "/example", replacement.BasePath)
			assert.True(t, replacement.RequireAuth)
			assert.Equal(t, rt.Persistent, replacement.Persistent)

			// A later file edit wins after Settings retired the original flag.
			disk, err := config.Load(nil)
			require.NoError(t, err)
			require.NoError(t, disk.SaveSettings(map[string]any{"require_auth": false}))
			if mode == "background" {
				waitForBackgroundLaunchLock(t, dataDir)
			}
			restartAndWait(t, dataDir, base, token)
			assert.NotEmpty(t, restartTestInstance(t, base, ""))

			const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b07"
			png := testjsonl.SolidPNGBase64(4, 3, color.RGBA{R: 30, G: 120, B: 200, A: 255})
			content := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project", "user", "2024-01-01T10:00:00Z"),
				testjsonl.CodexMsgJSON("user", "draw a blue square", "2024-01-01T10:00:01Z"),
				testjsonl.CodexImageGenerationCallJSON("ig_1", "A blue square", png, "2024-01-01T10:00:02Z"),
			)
			path := filepath.Join(codexDir, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			body, err := json.Marshal(map[string]string{"path": path})
			require.NoError(t, err)
			restartTestSend(t, http.MethodPost, base+"/api/v1/sessions/sync", string(body), "", http.StatusOK)
			database, err := db.OpenReadOnly(t.Context(), filepath.Join(dataDir, "sessions.db"))
			require.NoError(t, err)
			defer func() { _ = database.Close() }()
			page, err := database.ListSessions(t.Context(), db.SessionFilter{})
			require.NoError(t, err)
			var found bool
			for _, session := range page.Sessions {
				messages, err := database.GetAllMessages(t.Context(), session.ID)
				require.NoError(t, err)
				for _, message := range messages {
					for _, call := range message.ToolCalls {
						if call.ToolUseID == "ig_1" {
							found = true
							assert.NotContains(t, call.ResultContent, "input_image")
							assert.NotContains(t, call.ResultContent, "data:image")
							require.NotEmpty(t, call.ResultEvents)
							for _, event := range call.ResultEvents {
								assert.NotContains(t, event.Content, "input_image")
							}
						}
					}
				}
			}
			assert.True(t, found, "fixture must reach the tool-result tables")
			if mode == "foreground" {
				require.NoError(t, database.Close())
				require.NoError(t, interruptRestartTestProcess(process))
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(30 * time.Second):
					require.FailNow(t, "foreground did not exit after interrupt")
				}
			}
		})
	}
}

func TestServeRestartRefusesInvalidConfig(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	startRestartFixture(t, dataDir, "foreground", "--no-sync")
	rt := waitForRestartRuntime(t, dataDir)
	path := filepath.Join(dataDir, "config.toml")
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("[invalid TOML"), 0o600))
	resp, err := restartTestRequest(t, http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/v1/daemon/restart", rt.Port), "", "")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Contains(t, string(body), "parsing config")
	lock, acquired := acquireBackgroundLaunchLock(dataDir)
	require.True(t, acquired, "refused restart must release launch ownership")
	require.NoError(t, lock.Unlock())
	require.NoError(t, os.WriteFile(path, saved, 0o600))
	current := FindDaemonRuntime(t.Context(), dataDir)
	require.NotNil(t, current)
	assert.Equal(t, rt.Record.PID, current.Record.PID)
}

// reserveBusyIPv6LoopbackPort holds a non-ephemeral port on IPv6 loopback
// whose matching IPv4 loopback port is free. Picking below Linux's ephemeral
// port range (32768-60999) and macOS/Windows's (49152-65535) keeps concurrent
// test listeners and outbound client sockets from claiming 127.0.0.1:<port>
// during subprocess startup or self-restart.
func reserveBusyIPv6LoopbackPort(t *testing.T) int {
	t.Helper()
	ipv6Probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	require.NoError(t, ipv6Probe.Close())

	const (
		rangeStart = 20000
		rangeSpan  = 12000
	)
	offset := rand.IntN(rangeSpan)
	for i := range rangeSpan {
		port := rangeStart + (offset+i)%rangeSpan
		blocker, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort("::1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			_ = blocker.Close()
			continue
		}
		require.NoError(t, probe.Close())
		t.Cleanup(func() { assert.NoError(t, blocker.Close()) })
		return port
	}
	t.Skip("no non-ephemeral port available on IPv4 loopback while held on IPv6 loopback")
	return 0
}

// A restart that moves an explicit port to a busy address must keep the
// current server: it stops before the replacement binds, so nothing would
// answer afterward.
func TestServeRestartRefusesBusyExplicitPortOnNewHost(t *testing.T) {
	port := reserveBusyIPv6LoopbackPort(t)

	_, dataDir := isolateServeTestHome(t)
	_, done := startRestartFixtureAt(t, dataDir, "foreground", "--port="+strconv.Itoa(port), "--no-sync")
	rt := waitForFixtureRuntime(t, dataDir, done)
	require.Equal(t, port, rt.Port)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	path := filepath.Join(dataDir, "config.toml")
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append([]byte("host = \"::1\"\n"), saved...), 0o600))

	resp, err := restartTestRequest(t, http.MethodPost, base+"/api/v1/daemon/restart", "", "")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Contains(t, string(body), fmt.Sprintf("port %d on ::1 is unavailable", port))
	lock, acquired := acquireBackgroundLaunchLock(dataDir)
	require.True(t, acquired, "refused restart must release launch ownership")
	require.NoError(t, lock.Unlock())
	current := FindDaemonRuntime(t.Context(), dataDir)
	require.NotNil(t, current)
	assert.Equal(t, rt.Record.PID, current.Record.PID)

	// The current server holds its own address, so restarting on that
	// address must not count it as busy.
	require.NoError(t, os.WriteFile(path, saved, 0o600))
	replacement := restartAndWait(t, dataDir, base, "")
	assert.Equal(t, port, replacement.Port)
}

func TestForegroundServeTakesOverZeroIdleTimeoutDaemon(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	require.NoError(t, cfg.SaveSettings(map[string]any{"daemon_idle_timeout": "0s"}))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer cancel()
		_, err := stopWritableDaemonsForUpdate(ctx, config.Config{DataDir: dataDir})
		assert.NoError(t, err)
	})
	output, err := exec.CommandContext(t.Context(), os.Args[0], "session", "list", "--json").CombinedOutput()
	require.NoError(t, err, "%s", output)
	old := waitForRestartRuntime(t, dataDir)
	require.False(t, old.Persistent)
	require.NotNil(t, old.IdleTimeout)
	require.Zero(t, *old.IdleTimeout)
	waitForBackgroundLaunchLock(t, dataDir)
	process, done := startRestartFixture(t, dataDir, "foreground")
	var current *DaemonRuntime
	var processErr error
	var processExited bool
	require.Eventually(t, func() bool {
		select {
		case processErr = <-done:
			processExited = true
			return true
		default:
		}
		current = FindDaemonRuntime(t.Context(), dataDir)
		return current != nil && current.Record.PID == process.Pid
	}, 30*time.Second, 100*time.Millisecond)
	require.False(t, processExited, "foreground exited before publishing its runtime: %v", processErr)
	assert.False(t, daemon.RuntimeProcessAlive(old.Record))
	assert.NotEmpty(t, restartTestInstance(t, fmt.Sprintf("http://127.0.0.1:%d", current.Port), ""))
}

func TestReplacementServeCollectsAfterNoSyncDaemon(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0"), 0o755))
	startRestartFixture(t, dataDir, "background", "--no-sync")
	old := waitForRestartRuntime(t, dataDir)
	require.True(t, old.temporary())

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "serve", "--host=127.0.0.1", "--port=0", "--no-browser", "--no-update-check")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		_, _ = stopWritableDaemonsForUpdate(stopCtx, config.Config{DataDir: dataDir})
		select {
		case <-done:
			if t.Failed() {
				t.Logf("replacement output: %s", output.String())
			}
		case <-stopCtx.Done():
			assert.Fail(t, "replacement did not exit")
		}
	})
	var current *DaemonRuntime
	var processErr error
	var processExited bool
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			processErr, processExited = err, true
			return true
		default:
		}
		current = FindDaemonRuntime(t.Context(), dataDir)
		return current != nil && current.Record.PID != old.Record.PID
	}, 30*time.Second, 100*time.Millisecond)
	if processExited {
		require.FailNow(t, "replacement exited before publishing its runtime", "%v: %s", processErr, output.String())
	}
	assert.False(t, daemon.RuntimeProcessAlive(old.Record))
	writeRestartSession(t, cfg, "replacement-session")
	base := fmt.Sprintf("http://127.0.0.1:%d", current.Port)
	require.Eventually(t, func() bool {
		resp, err := restartTestRequest(t, http.MethodGet, base+"/api/v1/sessions", "", "")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return err == nil && resp.StatusCode == http.StatusOK && strings.Contains(string(body), "replacement-session")
	}, 30*time.Second, 100*time.Millisecond)
}

func stallRestartSettingsRequest(t *testing.T, port int, basePath string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "PUT %s/api/v1/settings HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nOrigin: http://127.0.0.1:%d\r\nContent-Type: application/json\r\nContent-Length: 1000\r\nExpect: 100-continue\r\n\r\n", basePath, port, port)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, "100 Continue")
	line, err = reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "\r\n", line)
	_, err = io.WriteString(conn, "{")
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Time{}))
	return conn, reader
}

func TestRestartClosesStalledRequestAndRetainsLaunchLock(t *testing.T) {
	for _, mode := range []string{"foreground", "background"} {
		t.Run(mode, func(t *testing.T) {
			_, dataDir := isolateServeTestHome(t)
			startRestartFixture(t, dataDir, mode, "--no-sync", "--base-path=/example")
			rt := waitForRestartRuntime(t, dataDir)
			base := fmt.Sprintf("http://127.0.0.1:%d/example", rt.Port)
			conn, reader := stallRestartSettingsRequest(t, rt.Port, "/example")
			previous := restartTestInstance(t, base, "")
			restartTestSend(t, http.MethodPost, base+"/api/v1/daemon/restart", "", "", http.StatusOK)
			lock, acquired := acquireBackgroundLaunchLock(dataDir)
			if acquired {
				require.NoError(t, lock.Unlock())
			}
			assert.False(t, acquired, "restart must reserve the launch lock while the old server drains")

			type result struct {
				runtime *DaemonRuntime
				err     error
			}
			resultCh := make(chan result, 1)
			go func() {
				cfg, err := config.Load(nil)
				if err != nil {
					resultCh <- result{err: err}
					return
				}
				current, err := ensureBackgroundServe(t.Context(), &cfg, 30*time.Second, false)
				resultCh <- result{runtime: current, err: err}
			}()
			require.Eventually(t, func() bool {
				current := restartTestInstance(t, base, "")
				return current != "" && current != previous
			}, 30*time.Second, 100*time.Millisecond)
			outcome := <-resultCh
			require.NoError(t, outcome.err)
			require.NotNil(t, outcome.runtime)
			assert.Equal(t, rt.Record.PID, outcome.runtime.Record.PID)
			assert.Equal(t, "/example", outcome.runtime.BasePath)
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			assert.Empty(t, body)
		})
	}
}

// A setting written after the restart was accepted, while the old server is
// still draining, must reach the replacement. Background work such as search
// setup writes config.toml this way.
func TestRestartReplacementReadsSettingsSavedDuringDrain(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	startRestartFixture(t, dataDir, "foreground", "--no-sync")
	rt := waitForRestartRuntime(t, dataDir)
	base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
	stallRestartSettingsRequest(t, rt.Port, "")
	previous := restartTestInstance(t, base, "")
	restartTestSend(t, http.MethodPost, base+"/api/v1/daemon/restart", "", "", http.StatusOK)

	path := filepath.Join(dataDir, "config.toml")
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append([]byte("tool_result_images = \"drop\"\n"), saved...), 0o600))

	// HTTP can answer before the replacement publishes its discovery record.
	// Cleanup needs that new record to find and stop the replacement.
	require.Eventually(t, func() bool {
		current := restartTestInstance(t, base, "")
		replacement := FindDaemonRuntime(t.Context(), dataDir)
		return current != "" && current != previous && replacement != nil && replacement.Record.StartedAt.After(rt.Record.StartedAt)
	}, 30*time.Second, 100*time.Millisecond)
	resp, err := restartTestRequest(t, http.MethodGet, base+"/api/v1/settings", "", "")
	require.NoError(t, err)
	var body struct {
		ToolResultImages string `json:"tool_result_images"`
	}
	require.NoError(t, json.UnmarshalRead(resp.Body, &body))
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, "drop", body.ToolResultImages)
}

func TestTerminationDuringRestartStopsServer(t *testing.T) {
	_, dataDir := isolateServeTestHome(t)
	process, done := startRestartFixture(t, dataDir, "foreground", "--no-sync")
	rt := waitForRestartRuntime(t, dataDir)
	base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
	stallRestartSettingsRequest(t, rt.Port, "")
	restartTestSend(t, http.MethodPost, base+"/api/v1/daemon/restart", "", "", http.StatusOK)
	require.Eventually(t, func() bool {
		probe, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", fmt.Sprintf("127.0.0.1:%d", rt.Port))
		if err != nil {
			return true
		}
		_ = probe.Close()
		return false
	}, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, interruptRestartTestProcess(process))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		require.FailNow(t, "server started again after termination during restart")
	}
	assert.Empty(t, restartTestInstance(t, base, ""))
	lock, acquired := acquireBackgroundLaunchLock(dataDir)
	require.True(t, acquired, "termination must release restart ownership")
	require.NoError(t, lock.Unlock())
}

func TestServeRestartPortChoiceWhenOccupied(t *testing.T) {
	dataDir := testDataDir(t)
	t.Setenv("AGENTSVIEW_TEST_REAL_CLI", "1")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })
	port := listener.Addr().(*net.TCPAddr).Port
	processCtx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	// Cancel only after cleanup has stopped and waited for the server below.
	t.Cleanup(cancel)
	child := exec.CommandContext(processCtx, os.Args[0], "serve", "--host=127.0.0.1", "--restart-port="+strconv.Itoa(port), "--no-sync", "--no-browser", "--no-update-check")
	require.NoError(t, child.Start())
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	t.Cleanup(func() {
		ctx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		_, err := stopWritableDaemonsForUpdate(ctx, config.Config{DataDir: dataDir})
		assert.NoError(t, err)
		select {
		case <-done:
		case <-ctx.Done():
			assert.Fail(t, "replacement did not exit")
		}
	})
	var output []byte
	require.Eventually(t, func() bool {
		output, err = exec.CommandContext(t.Context(), os.Args[0], "serve", "status").CombinedOutput()
		return err == nil && strings.Contains(string(output), "agentsview running at ")
	}, 30*time.Second, 100*time.Millisecond)
	line := strings.SplitN(string(output), "agentsview running at ", 2)[1]
	address := strings.Fields(line)[0]
	assert.NotContains(t, address, ":"+strconv.Itoa(port))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/api/ping", nil)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, response.Body.Close())
}

func TestServeRestartPreservesAutoPortForUpdate(t *testing.T) {
	for _, mode := range []string{"foreground", "background"} {
		t.Run(mode, func(t *testing.T) {
			_, dataDir := isolateServeTestHome(t)
			startRestartFixture(t, dataDir, mode, "--no-sync", "--require-auth=false")
			rt := waitForRestartRuntime(t, dataDir)
			require.NotNil(t, rt.ExplicitPort)
			require.Zero(t, *rt.ExplicitPort)
			base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
			replacement := restartAndWait(t, dataDir, base, "")
			require.Equal(t, rt.Port, replacement.Port)
			listener, occupiedPort := heldLoopbackPort(t)
			t.Cleanup(func() { assert.NoError(t, listener.Close()) })
			if mode == "background" {
				waitForBackgroundLaunchLock(t, dataDir)
			}
			stopped, err := stopWritableDaemonsForUpdate(t.Context(), config.Config{DataDir: dataDir})
			require.NoError(t, err)
			require.True(t, stopped.Stopped)
			require.Equal(t, rt.Port, stopped.Port)
			// Simulate another process claiming the previous port before update.
			stopped.Port = occupiedPort
			args := serveBackgroundChildArgs(restartDaemonAfterUpdateArgs(config.Config{}, stopped))
			cmd := newServeCommand()
			require.NoError(t, cmd.Flags().Parse(args[1:]))
			cfg, err := config.LoadPFlags(cmd.Flags())
			require.NoError(t, err)
			require.True(t, cfg.PortExplicit)
			require.Zero(t, cfg.Port)
			port, err := cmd.Flags().GetInt("restart-port")
			require.NoError(t, err)
			next, nextOpts, err := prepareRunServeRuntimeConfig(t.Context(), cfg, port, nil)
			require.NoError(t, err)
			require.NoError(t, nextOpts.Listener.Close())
			assert.Positive(t, next.Port)
			assert.NotEqual(t, occupiedPort, next.Port)
			require.NotNil(t, replacement.ExplicitPort)
			assert.Zero(t, *replacement.ExplicitPort)
		})
	}
}

func startRestartAuthFixture(t *testing.T, mode string, args ...string) (config.Config, string, string) {
	t.Helper()
	_, dataDir := isolateServeTestHome(t)
	startRestartFixture(t, dataDir, mode, append([]string{"--no-sync"}, args...)...)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	require.NoError(t, cfg.EnsureAuthToken())
	token := cfg.AuthToken
	return cfg, dataDir, token
}

func checkServeRestartUsesEditedAuthConfig(t *testing.T) {
	t.Helper()
	for _, mode := range []string{"foreground", "background"} {
		t.Run(mode, func(t *testing.T) {
			cfg, dataDir, token := startRestartAuthFixture(t, mode)
			var rt *DaemonRuntime
			require.Eventually(t, func() bool { rt = FindDaemonRuntime(t.Context(), dataDir); return rt != nil }, 30*time.Second, 100*time.Millisecond)
			base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
			require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": true}))
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/daemon/restart", nil)
			require.NoError(t, err)
			req.Header.Set("Origin", base)
			client := &http.Client{Timeout: time.Second}
			resp, err := client.Do(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			require.Eventually(t, func() bool {
				resp, err := restartTestPing(t, client, base)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				return resp.StatusCode == http.StatusUnauthorized
			}, 30*time.Second, 100*time.Millisecond)
			require.Eventually(t, func() bool { return FindDaemonRuntime(t.Context(), dataDir, token) != nil }, 30*time.Second, 100*time.Millisecond)
			req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/ping", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err = client.Do(req)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
		})
	}
}

func TestServeRestartUsesEditedAuthAfterSettingsSave(t *testing.T) {
	t.Run("file edit with unretired launch flag", func(t *testing.T) {
		cfg, dataDir, _ := startRestartAuthFixture(t, "background", "--require-auth=false")
		rt := waitForRestartRuntime(t, dataDir)
		base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
		require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": true}))
		replacement := restartAndWait(t, dataDir, base, "")
		assert.Equal(t, rt.Record.PID, replacement.Record.PID)
		assert.True(t, replacement.NoSync)
		assert.NotEmpty(t, restartTestInstance(t, base, ""))
		assert.False(t, replacement.RequireAuth)
	})
	t.Run("file edit without launch flag", checkServeRestartUsesEditedAuthConfig)
	for _, mode := range []string{"foreground", "background"} {
		t.Run(mode, func(t *testing.T) {
			cfg, dataDir, token := startRestartAuthFixture(t, mode, "--require-auth=true")
			var rt *DaemonRuntime
			require.Eventually(t, func() bool { rt = FindDaemonRuntime(t.Context(), dataDir, token); return rt != nil }, 30*time.Second, 100*time.Millisecond)
			base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
			client := &http.Client{Timeout: time.Second}
			save, err := http.NewRequestWithContext(t.Context(), http.MethodPut, base+"/api/v1/settings", strings.NewReader(`{"require_auth":false}`))
			require.NoError(t, err)
			save.Header.Set("Origin", base)
			save.Header.Set("Content-Type", "application/json")
			save.Header.Set("Authorization", "Bearer "+token)
			saved, err := client.Do(save)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, saved.StatusCode)
			require.NoError(t, saved.Body.Close())
			visible, err := restartTestPing(t, client, base)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, visible.StatusCode)
			var first struct {
				InstanceID string `json:"instance_id"`
			}
			require.NoError(t, json.UnmarshalRead(visible.Body, &first))
			require.NoError(t, visible.Body.Close())
			restart, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/daemon/restart", nil)
			require.NoError(t, err)
			restart.Header.Set("Origin", base)
			started, err := client.Do(restart)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, started.StatusCode)
			require.NoError(t, started.Body.Close())
			var secondInstance string
			require.Eventually(t, func() bool {
				response, err := restartTestPing(t, client, base)
				if err != nil {
					return false
				}
				defer response.Body.Close()
				var ping struct {
					InstanceID string `json:"instance_id"`
				}
				if response.StatusCode == http.StatusOK && json.UnmarshalRead(response.Body, &ping) == nil && ping.InstanceID != "" && ping.InstanceID != first.InstanceID {
					secondInstance = ping.InstanceID
					return true
				}
				return false
			}, 30*time.Second, 100*time.Millisecond)
			if mode == "background" {
				waitForBackgroundLaunchLock(t, dataDir)
			}
			save, err = http.NewRequestWithContext(t.Context(), http.MethodPut, base+"/api/v1/settings", strings.NewReader(`{"require_auth":true}`))
			require.NoError(t, err)
			save.Header.Set("Origin", base)
			save.Header.Set("Content-Type", "application/json")
			saved, err = client.Do(save)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, saved.StatusCode)
			require.NoError(t, saved.Body.Close())
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/daemon/restart", nil)
			require.NoError(t, err)
			req.Header.Set("Origin", base)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := client.Do(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/ping", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			require.Eventually(t, func() bool {
				resp, err := client.Do(req)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				var ping struct {
					InstanceID string `json:"instance_id"`
				}
				return resp.StatusCode == http.StatusOK && json.UnmarshalRead(resp.Body, &ping) == nil && ping.InstanceID != "" && ping.InstanceID != secondInstance
			}, 30*time.Second, 100*time.Millisecond)
			resp, err = restartTestPing(t, client, base)
			require.NoError(t, err)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			if mode == "background" {
				waitForBackgroundLaunchLock(t, dataDir)
			}
			require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": false}))
			req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/daemon/restart", nil)
			require.NoError(t, err)
			req.Header.Set("Origin", base)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err = client.Do(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			require.Eventually(t, func() bool {
				resp, err := restartTestPing(t, client, base)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				return resp.StatusCode == http.StatusOK
			}, 30*time.Second, 100*time.Millisecond)
			if mode == "background" {
				waitForBackgroundLaunchLock(t, dataDir)
			}
			require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": true}))
			req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/daemon/restart", nil)
			require.NoError(t, err)
			req.Header.Set("Origin", base)
			resp, err = client.Do(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
			require.Eventually(t, func() bool {
				resp, err := restartTestPing(t, client, base)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				return resp.StatusCode == http.StatusUnauthorized
			}, 30*time.Second, 100*time.Millisecond)
			require.Eventually(t, func() bool {
				rt := FindDaemonRuntime(t.Context(), dataDir, token)
				return rt != nil && rt.RequireAuth
			}, 30*time.Second, 100*time.Millisecond)
		})
	}
}

func TestRestartPreservesDeploymentAuthOverride(t *testing.T) {
	for _, mode := range []string{"foreground", "background"} {
		for _, initial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/initial-%t", mode, initial), func(t *testing.T) {
				t.Setenv("AGENTSVIEW_MODE", "serve")
				t.Setenv("AGENTSVIEW_REQUIRE_AUTH", strconv.FormatBool(initial))
				cfg, dataDir, token := startRestartAuthFixture(t, mode)
				rt := waitForRestartRuntime(t, dataDir, token)
				base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
				body := fmt.Sprintf(`{"require_auth":%t}`, !initial)
				restartTestSend(t, http.MethodPut, base+"/api/v1/settings", body, token, http.StatusOK)
				want := http.StatusOK
				if !initial {
					want = http.StatusUnauthorized
				}
				restartTestSend(t, http.MethodGet, base+"/api/ping", "", "", want)
				replacement := restartAndWait(t, dataDir, base, token)
				assert.Equal(t, !initial, replacement.RequireAuth)
				restartTestSend(t, http.MethodGet, base+"/api/ping", "", "", want)
				restartTestSend(t, http.MethodGet, base+"/api/ping", "", token, http.StatusOK)
				if mode == "background" {
					waitForBackgroundLaunchLock(t, dataDir)
				}
				replacement = restartAndWait(t, dataDir, base, token)
				assert.Equal(t, !initial, replacement.RequireAuth)
				restartTestSend(t, http.MethodGet, base+"/api/ping", "", "", want)
				restartTestSend(t, http.MethodGet, base+"/api/ping", "", token, http.StatusOK)
				if mode == "background" {
					waitForBackgroundLaunchLock(t, dataDir)
				}
				require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": initial}))
				replacement = restartAndWait(t, dataDir, base, token)
				assert.Equal(t, initial, replacement.RequireAuth)
			})
		}
	}
}

func TestRestartDeploymentAuthSaveAuthority(t *testing.T) {
	for _, mode := range []string{"foreground", "background"} {
		for _, scenario := range []string{"untouched", "matching save", "external restart"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				t.Setenv("AGENTSVIEW_MODE", "serve")
				t.Setenv("AGENTSVIEW_REQUIRE_AUTH", "false")
				cfg, dataDir, token := startRestartAuthFixture(t, mode)
				rt := waitForRestartRuntime(t, dataDir, token)
				base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
				if scenario == "external restart" {
					restartTestSend(t, http.MethodPut, base+"/api/v1/settings", `{"require_auth":true}`, token, http.StatusOK)
					// Runtime discovery and HTTP responses can precede startup unlocking.
					waitForBackgroundLaunchLock(t, dataDir)
					output, err := exec.CommandContext(t.Context(), os.Args[0], "daemon", "restart").CombinedOutput()
					require.NoError(t, err, "%s", output)
					replacement := waitForRestartRuntime(t, dataDir, token)
					assert.False(t, replacement.RequireAuth)
					restartTestSend(t, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/ping", replacement.Port), "", "", http.StatusOK)
					return
				}
				if scenario == "matching save" {
					restartTestSend(t, http.MethodPut, base+"/api/v1/settings", `{"require_auth":false}`, token, http.StatusOK)
				}
				require.NoError(t, cfg.SaveSettings(map[string]any{"require_auth": true}))
				replacement := restartAndWait(t, dataDir, base, token)
				assert.Equal(t, scenario == "matching save", replacement.RequireAuth)
			})
		}
		t.Run(mode+"/external restart with auth", func(t *testing.T) {
			t.Setenv("AGENTSVIEW_MODE", "serve")
			t.Setenv("AGENTSVIEW_REQUIRE_AUTH", "true")
			_, dataDir, token := startRestartAuthFixture(t, mode)
			rt := waitForRestartRuntime(t, dataDir, token)
			base := fmt.Sprintf("http://127.0.0.1:%d", rt.Port)
			restartTestSend(t, http.MethodPut, base+"/api/v1/settings", `{"require_auth":false}`, token, http.StatusOK)
			// Runtime discovery and HTTP responses can precede startup unlocking.
			waitForBackgroundLaunchLock(t, dataDir)
			output, err := exec.CommandContext(t.Context(), os.Args[0], "daemon", "restart").CombinedOutput()
			require.NoError(t, err, "%s", output)
			replacement := waitForRestartRuntime(t, dataDir, token)
			assert.True(t, replacement.RequireAuth)
			restartTestSend(t, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/ping", replacement.Port), "", "", http.StatusUnauthorized)
		})
	}
}

func restartTestPing(t *testing.T, client *http.Client, base string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/ping", nil)
	require.NoError(t, err)
	return client.Do(req)
}

func TestServeHandoffPortArgsWithoutKnownPort(t *testing.T) {
	t.Parallel()
	assert.Empty(t, serveHandoffPortArgs(0, nil))
}

func TestSessionExportCollectionOff(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		fallback, noSync, newer, missingToken bool
	}{
		{"runtime collecting", false, false, false, false},
		{"runtime collection off", false, true, false, false},
		{"runtime newer collection off", false, true, true, false},
		{"fallback collecting", true, false, false, false},
		{"fallback collection off", true, true, false, false},
		{"fallback newer collection off", true, true, true, false},
		{"fallback missing token", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dataDir := isolateServeTestHome(t)
			source := filepath.Join(t.TempDir(), "session.jsonl")
			require.NoError(t, os.WriteFile(source, []byte("example\n"), 0o600))
			seedSessionArchiveRows(t, dataDir, sessionSeed{id: "codex:example", project: "project", mut: func(s *db.Session) { s.FilePath = &source }})
			pinged := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				pinged <- struct{}{}
				http.Error(w, "unexpected probe", http.StatusInternalServerError)
			}))
			defer server.Close()
			ep := serverEndpoint(t, server)
			api := daemonAPIVersion
			if tc.newer {
				api++
			}
			if tc.fallback {
				createTime, ok := processCreateTimeMillis(os.Getpid())
				require.True(t, ok)
				writeStartupFallbackFixture(t, dataDir, ep.Host, ep.Port, os.Getpid(), strconv.FormatInt(createTime, 10))
				state := readStartupState(dataDir)
				require.NotNil(t, state)
				state.NoSync, state.NoSyncKnown, state.APIVersion = tc.noSync, true, api
				data, err := json.Marshal(state)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(startupStatePath(dataDir), data, 0o600))
			} else {
				writeRuntimeRecordFixture(t, dataDir, daemonRuntimeRecord(ep.Host, ep.Port, withRuntimeNoSync(tc.noSync), withRuntimeAPIVersion(api)))
			}
			if tc.missingToken {
				t.Setenv("AGENTSVIEW_MODE", "serve")
				t.Setenv("AGENTSVIEW_AUTH_TOKEN_FILE", filepath.Join(t.TempDir(), "missing-token"))
			}
			var stdout, stderr bytes.Buffer
			require.NoError(t, executeCLIWithLegacyFlagCompat([]string{"session", "export", "codex:example"}, &stdout, &stderr))
			assert.Contains(t, stdout.String(), "example")
			if tc.noSync && !tc.newer {
				assert.Equal(t, "Warning: "+apiclient.NotCollectingWarning+"\n", stderr.String())
			} else {
				assert.Empty(t, stderr.String())
			}
			select {
			case <-pinged:
				assert.Fail(t, "export probed the daemon")
			default:
			}
		})
	}
}

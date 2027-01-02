package daemonctl

import (
	"bufio"
	"bytes"
	"context"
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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/kit/daemon"
)

func TestProbeDaemonRecordRejectsPIDMismatch(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"service":"agentsview","pid":43}`)
	}))
	t.Cleanup(ts.Close)
	ep := clitest.ServerEndpoint(t, ts)
	_, ok := probeDaemonRecord(daemon.RuntimeRecord{PID: 42, Address: ep.Addr}, "")
	assert.False(t, ok)
}

// startTERMIgnoringProcess starts a child that ignores SIGTERM, so it survives
// a graceful stop and drives the force-kill escalation path.
func startTERMIgnoringProcess(t *testing.T) int {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "sh", "-c", "trap '' TERM; echo ready; exec sleep 60")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready", strings.TrimSpace(ready))
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

func withRuntimeStartedAt(startedAt time.Time) clitest.RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) { rec.StartedAt = startedAt }
}

func withRuntimeRequireAuth(requireAuth bool) clitest.RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) {
		rec.Metadata[runtimestate.RuntimeRequireAuth] = strconv.FormatBool(requireAuth)
	}
}

func holdExternalBackgroundLaunchLock(t *testing.T, dataDir string) func() {
	t.Helper()
	stdin := startExternalBackgroundLaunchLockHelper(t, dataDir)

	var once sync.Once
	unlock := func() {
		once.Do(func() { _ = stdin.Close() })
	}
	t.Cleanup(unlock)
	return unlock
}

func startExternalBackgroundLaunchLockHelper(
	t *testing.T,
	dataDir string,
) io.Closer {
	t.Helper()

	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestHoldExternalBackgroundLaunchLockHelperProcess$",
	)
	cmd.Env = append(
		os.Environ(),
		"AGENTSVIEW_HOLD_EXTERNAL_BACKGROUND_LAUNCH_LOCK_HELPER=1",
		"AGENTSVIEW_HOLD_EXTERNAL_BACKGROUND_LAUNCH_LOCK_DATA_DIR="+dataDir,
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		require.NoError(t, err)
	}
	if strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		require.Equal(t, "ready", strings.TrimSpace(line))
	}
	require.Eventually(t, func() bool {
		return isBackgroundLaunchActive(dataDir)
	}, 2*time.Second, 10*time.Millisecond,
		"external background launch lock should be visible to parent")
	return stdin
}

func TestHoldExternalBackgroundLaunchLockHelperProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv(
		"AGENTSVIEW_HOLD_EXTERNAL_BACKGROUND_LAUNCH_LOCK_HELPER",
	) != "1" {
		return
	}
	dataDir := os.Getenv(
		"AGENTSVIEW_HOLD_EXTERNAL_BACKGROUND_LAUNCH_LOCK_DATA_DIR",
	)
	require.NotEmpty(t, dataDir)
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	lock := flock.New(backgroundLaunchLockPath(dataDir))
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	require.NoError(t, lock.Unlock())
}

func TestWriteDaemonRuntimeFailurePreservesUpdateLaunchArgs(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimestate.MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	runtimestate.NewStartupStateWriter(dir, time.Now).SetPhase("starting HTTP server")
	host, port := runtimetest.PingServer(t)
	runtimePath, err := runtimestate.RuntimeStore(dir).Path(os.Getpid())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(runtimePath, 0o700))

	_, err = runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(nil,
		dir, host, port, "test", "https://viewer.example/base", false, true, true, new(port),
	)
	require.Error(t, err)

	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.Equal(t, "test", rt.Record.Version)
	assert.Equal(t, "https://viewer.example/base", rt.BrowserURL)
	state := runtimestate.ReadStartupState(dir)
	require.NotNil(t, state)
	assert.True(t, state.RequireAuthKnown)
	assert.True(t, state.RequireAuth)
	assert.True(t, state.NoSyncKnown)
	assert.True(t, state.NoSync)

	oldStop := StopDaemonRuntimeForUpgrade
	StopDaemonRuntimeForUpgrade = func(ctx context.Context, _ config.Config, _ *runtimestate.DaemonRuntime) error { return nil }
	t.Cleanup(func() { StopDaemonRuntimeForUpgrade = oldStop })
	result, err := StopWritableDaemonsForUpdate(t.Context(), config.Config{DataDir: dir})
	require.NoError(t, err)
	assert.True(t, result.Stopped)
	args := RestartDaemonAfterUpdateArgs(config.Config{}, result)
	assert.Contains(t, args, "--require-auth")
	assert.Contains(t, args, "--no-sync")
	assert.Contains(t, args, "--port")
	assert.NotContains(t, args, "--restart-port")
}

func TestStopWritableDaemonsForUpdateIgnoresStaleWritableRecordBeforeFallback(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	staleHost, stalePort := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteRuntimeRecordFixture(t, dir, daemon.RuntimeRecord{
		PID:       os.Getpid(),
		Service:   runtimestate.DaemonService,
		Version:   "stale",
		Network:   daemon.NetworkTCP,
		Address:   net.JoinHostPort(staleHost, strconv.Itoa(stalePort)),
		StartedAt: time.Now(),
		Metadata: map[string]string{
			runtimestate.RuntimeHost:        staleHost,
			runtimestate.RuntimePort:        strconv.Itoa(stalePort),
			runtimestate.RuntimeAPIVersion:  strconv.Itoa(runtimestate.DaemonAPIVersion),
			runtimestate.RuntimeDataVersion: strconv.Itoa(db.CurrentDataVersion()),
			runtimestate.RuntimeCreateTime:  "1",
		},
	})
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteStartupFallbackFixture(
		t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10),
	)

	oldStop := StopDaemonRuntimeForUpgrade
	var stopped *runtimestate.DaemonRuntime
	StopDaemonRuntimeForUpgrade = func(ctx context.Context, _ config.Config, rt *runtimestate.DaemonRuntime) error {
		stopped = rt
		return nil
	}
	t.Cleanup(func() { StopDaemonRuntimeForUpgrade = oldStop })

	result, err := StopWritableDaemonsForUpdate(t.Context(), config.Config{DataDir: dir})
	require.NoError(t, err)
	require.NotNil(t, stopped)
	assert.True(t, result.Stopped)
	assert.Equal(t, port, stopped.Port)
	assert.Equal(t, strconv.FormatInt(createTime, 10), stopped.Record.Metadata[runtimestate.RuntimeCreateTime])
}

func TestDaemonDiscoveryRespectsDeadline(t *testing.T) {
	for _, mode := range []string{"runtime", "incompatible", "legacy", "startup fallback", "startup wait", "external wait"} {
		t.Run(mode, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			// The stall also ends with the test, so a failed hang guard does not
			// leave server.Close waiting on the hour-long ping.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-t.Context().Done():
				}
			}))
			t.Cleanup(server.Close)
			host, port := clitest.SplitTestServerURL(t, server.URL)
			switch mode {
			case "legacy":
				body, err := json.Marshal(runtimestate.LegacyStateFile{PID: os.Getpid(), Host: host, Port: port})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "server.12345.json"), body, 0o600))
			case "startup fallback":
				createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
				require.True(t, ok)
				runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))
			case "incompatible":
				rec := runtimetest.RuntimeRecordForEndpoint(clitest.ServerEndpoint(t, server))
				rec.Metadata[runtimestate.RuntimeDataVersion] = "1"
				runtimetest.WriteRuntimeRecordFixture(t, dir, rec)
			default:
				runtimetest.WriteDaemonRuntime(t, dir, host, port, "test", false)
				if mode == "startup wait" {
					runtimestate.MarkDaemonStarting(t.Context(), dir)
					t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
				}
				if mode == "external wait" {
					runtimetest.HoldStartupLock(t, dir)
				}
			}
			// Pings and startup waits last an hour, so the call returns
			// within the hang guard only if it stops at the caller's deadline.
			runtimetest.LengthenRuntimeProbe(t)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond) //nolint:kennlint // deadlinetest: the stalled probe must stop at the deadline.
			defer cancel()
			var externalErr error
			clitest.RequireReturns(t, mode+" discovery", func() {
				switch mode {
				case "runtime":
					assert.Nil(t, runtimestate.FindDaemonRuntime(ctx, dir))
				case "incompatible":
					_, _ = runtimestate.FindIncompatibleDaemonRuntime(ctx, dir)
				case "legacy":
					runtimestate.MigrateLegacyDaemonRuntimes(ctx, dir)
				case "startup fallback":
					assert.Nil(t, runtimestate.FindStartupStateFallback(ctx, dir, ""))
				case "startup wait":
					assert.False(t, runtimestate.WaitForDaemonStartupContext(ctx, dir, time.Hour))
				case "external wait":
					_, _, externalErr = waitForExternalServeStartup(ctx, dir, "", time.Hour)
				}
			})
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			if mode == "external wait" {
				require.ErrorIs(t, externalErr, context.DeadlineExceeded)
			}
		})
	}
}

func TestDaemonRuntimeUnknownIdentityWithoutLocalPID(t *testing.T) {
	for _, reachable := range []bool{true, false} {
		t.Run(fmt.Sprintf("reachable_%t", reachable), func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			pid := clitest.DeadPID(t)
			ts := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: runtimestate.DaemonService, Version: "test", PID: pid,
			}))
			t.Cleanup(ts.Close)
			rec := runtimetest.RuntimeRecordForEndpoint(clitest.ServerEndpoint(t, ts), clitest.WithRuntimePID(pid))
			// The identity cannot be judged here, and its PID is not visible.
			// Kit applies the same unknown state across Linux PID namespaces.
			rec.ProcessIdentityV2 = "future-v1:unavailable"
			path := runtimetest.WriteRuntimeRecordFixture(t, dir, rec)
			if !reachable {
				ts.Close()
			}

			rt := runtimestate.FindDaemonRuntime(t.Context(), dir)
			if reachable {
				require.NotNil(t, rt)
				assert.Equal(t, pid, rt.Record.PID)
			} else {
				assert.Nil(t, rt)
			}
			assert.FileExists(t, path, "a failed local PID check or ping cannot prove the owner exited")
			assert.True(t, runtimestate.HasLiveDaemonRuntime(t.Context(), dir))
			assert.True(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
			assert.Len(t, runtimestate.LiveDaemonRecords(t.Context(), dir), 1)
			writers, err := runtimestate.WritableDaemonRecords(t.Context(), dir, "")
			require.NoError(t, err)
			assert.Len(t, writers, 1, "an unjudged owner must prevent a second writer")

			deps := DefaultDaemonCommandDeps()
			deps.LoadReadOnlyConfig = func() (config.Config, error) {
				return config.Config{DataDir: dir}, nil
			}
			var out bytes.Buffer
			require.NoError(t, RunDaemonStatus(t.Context(), &out, deps))
			if reachable {
				assert.Contains(t, out.String(), "agentsview running at")
			} else {
				assert.Contains(t, out.String(), "not responding")
			}

			if reachable {
				waitDeps := DefaultDaemonLaunchWaitDeps()
				waitDeps.LoadReadOnlyConfig = deps.LoadReadOnlyConfig
				observation := WaitForDaemonLaunchContentionWithDeps(t.Context(), dir, waitDeps)
				require.NoError(t, observation.Err)
				assert.Len(t, observation.Records, 1)
				assert.Empty(t, observation.UnconfirmedRecords)

				rec.Metadata[runtimestate.RuntimeAPIVersion] = "0"
				_, err := runtimestate.RuntimeStore(dir).Write(rec)
				require.NoError(t, err)
				incompatible, err := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
				require.Error(t, err)
				require.NotNil(t, incompatible)
				assert.Equal(t, pid, incompatible.Record.PID)
			}
		})
	}
}

func TestBasePathDaemonDiscoveryAndAPITransport(t *testing.T) {
	for _, token := range []string{"", "test-token"} {
		t.Run(token, func(t *testing.T) {
			ts := httptest.NewUnstartedServer(nil)
			cfg := config.Config{
				Host: "127.0.0.1", Port: ts.Listener.Addr().(*net.TCPAddr).Port,
				RequireAuth: token != "", AuthToken: token,
			}
			srv := server.New(cfg, nil, nil, server.WithBasePath("/viewer/"))
			ts.Config.Handler = srv.Handler()
			ts.Start()
			defer ts.Close()
			ep := clitest.ServerEndpoint(t, ts)
			dir := t.TempDir()
			_, err := runtimestate.WriteDaemonRuntimeWithAuth(dir, ep.Host, ep.Port, "test", "https://viewer.example/viewer", true, token != "")
			require.NoError(t, err)
			rt := runtimestate.FindDaemonRuntime(t.Context(), dir, token)
			require.NotNil(t, rt, "prefixed daemon must be discoverable")
			tr := TransportFromRuntime(rt)
			assert.Equal(t, ts.URL+"/viewer", tr.URL)
			assert.Equal(t, "https://viewer.example/viewer", tr.BrowserURL)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tr.URL+"/api/ping", nil)
			require.NoError(t, err)
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
}

func TestRuntimePublicationFailurePreservesLifetimeThroughUpdate(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(strconv.FormatBool(persistent), func(t *testing.T) {
			// A configured zero timeout does not imply explicit persistence.
			dir := runtimetest.RuntimeTestDir(t)
			runtimestate.MarkDaemonStarting(t.Context(), dir)
			t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
			writer := runtimestate.NewStartupStateWriter(dir, time.Now)
			writer.State.Persistent = persistent
			writer.State.IdleTimeout = "0s"
			writer.SetPhase("starting HTTP server")
			host, port := runtimetest.PingServer(t)
			path, err := runtimestate.RuntimeStore(dir).Path(os.Getpid())
			require.NoError(t, err)
			require.NoError(t, os.Mkdir(path, 0o700))
			_, err = runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(nil, dir, host, port, "test", "", false, false, false, nil)
			require.Error(t, err)
			rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
			require.NotNil(t, rt)
			assert.Equal(t, persistent, rt.Persistent)
			require.NotNil(t, rt.IdleTimeout)
			assert.Zero(t, *rt.IdleTimeout)
			oldStop := StopDaemonRuntimeForUpgrade
			StopDaemonRuntimeForUpgrade = func(context.Context, config.Config, *runtimestate.DaemonRuntime) error { return nil }
			t.Cleanup(func() { StopDaemonRuntimeForUpgrade = oldStop })
			result, err := StopWritableDaemonsForUpdate(t.Context(), config.Config{DataDir: dir})
			require.NoError(t, err)
			assert.True(t, result.Stopped)
			assert.Equal(t, persistent, result.Persistent)
		})
	}
}

func TestEnsureTransportLongLivedSurfacesIncompatibleWritableAlongsideReadOnly(t *testing.T) {
	cases := []struct {
		name        string
		persistent  bool
		dataVersion string
		wantAhead   bool
	}{
		{
			name:        "older_persistent",
			persistent:  true,
			dataVersion: "1",
			wantAhead:   false,
		},
		{
			name:        "newer_persistent",
			persistent:  true,
			dataVersion: strconv.Itoa(db.CurrentDataVersion() + 1),
			wantAhead:   true,
		},
		{
			name:        "older_temporary",
			persistent:  false,
			dataVersion: "1",
			wantAhead:   false,
		},
		{
			name:        "newer_temporary",
			persistent:  false,
			dataVersion: strconv.Itoa(db.CurrentDataVersion() + 1),
			wantAhead:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)

			// Current read-only replica server under a distinct unreachable local
			// PID with unknown process identity (matching Linux PID namespaces), so
			// both records coexist in RuntimeStore and FindDaemonRuntime selects
			// the compatible read-only server first.
			roPID := clitest.DeadPID(t)
			roTS := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: runtimestate.DaemonService, Version: "test", PID: roPID,
			}))
			t.Cleanup(roTS.Close)
			roRec := runtimetest.RuntimeRecordForEndpoint(
				clitest.ServerEndpoint(t, roTS),
				clitest.WithRuntimePID(roPID),
			)
			roRec.Metadata[runtimestate.RuntimeReadOnly] = "true"
			roRec.Metadata[runtimestate.RuntimeDataVersion] = strconv.Itoa(db.CurrentDataVersion())
			roRec.ProcessIdentityV2 = "future-v1:unavailable"
			runtimetest.WriteRuntimeRecordFixture(t, dir, roRec)

			var rwPings atomic.Int32
			rwHandler := daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: runtimestate.DaemonService, Version: "0.0.1-compat", PID: os.Getpid(),
			})
			rwTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rwPings.Add(1)
				rwHandler.ServeHTTP(w, r)
			}))
			t.Cleanup(rwTS.Close)
			rwRec := runtimetest.RuntimeRecordForEndpoint(clitest.ServerEndpoint(t, rwTS))
			rwRec.Metadata[runtimestate.RuntimeDataVersion] = tc.dataVersion
			rwRec.Metadata[runtimestate.RuntimePersistent] = strconv.FormatBool(tc.persistent)
			if !tc.persistent {
				rwRec.Metadata[runtimestate.RuntimeIdleTimeout] = "5m"
			}
			runtimetest.WriteRuntimeRecordFixture(t, dir, rwRec)

			// Prove discovery selects the read-only server before testing EnsureTransport.
			discovered := runtimestate.FindDaemonRuntime(t.Context(), dir)
			require.NotNil(t, discovered)
			require.True(t, discovered.ReadOnly, "expected discovery to select read-only server first")
			require.Equal(t, roPID, discovered.Record.PID)

			cfg := config.Config{DataDir: dir, NoDaemonAutostart: true}
			_, err := EnsureTransport(t.Context(), &cfg, IntentLongLived, time.Second)
			require.Error(t, err)
			compatErr, ok := errors.AsType[*LongLivedCompatibilityError](err)
			require.True(t, ok, "expected LongLivedCompatibilityError when incompatible writable daemon coexists with read-only server, got: %v", err)
			assert.Equal(t, tc.wantAhead, compatErr.DaemonAhead)
			if !tc.persistent {
				assert.Zero(t, rwPings.Load(), "temporary incompatible writable daemon must not be pinged")
			}
		})
	}
}

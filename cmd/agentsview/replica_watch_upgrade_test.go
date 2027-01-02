package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivepush"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/daemon"
)

func TestReplicaWatchUpgradeExitError(t *testing.T) {
	clitest.SetTestVersion(t, "0.52.0")

	tooNewDB := &db.DataVersionTooNewError{DatabaseVersion: 240, BinaryVersion: 228}
	newerDaemon := &daemonctl.LongLivedCompatibilityError{
		Cause: &runtimestate.DaemonCompatibilityError{
			DaemonAPI: 69, ClientAPI: 57,
			DaemonData: 240, ClientData: 228,
		},
		DaemonAhead: true,
	}
	olderDaemon := &daemonctl.LongLivedCompatibilityError{
		Cause: &runtimestate.DaemonCompatibilityError{
			DaemonAPI: 45, ClientAPI: 57,
			DaemonData: 216, ClientData: 228,
		},
		DaemonAhead: false,
	}
	transientErr := errors.New("connection refused")

	probeNewer := &archivePushWatchHooks{
		probeInstalledBinary: func(context.Context) (string, string, bool) {
			return "0.53.0", "abc123", true
		},
	}
	probeSame := &archivePushWatchHooks{
		probeInstalledBinary: func(context.Context) (string, string, bool) {
			return "0.52.0", "abc123", true
		},
	}
	probeUnavailable := &archivePushWatchHooks{
		probeInstalledBinary: func(context.Context) (string, string, bool) {
			return "", "", false
		},
	}

	tests := []struct {
		name     string
		err      error
		hooks    *archivePushWatchHooks
		wantExit bool
	}{
		{
			name:     "database newer and installed binary upgraded exits",
			err:      tooNewDB,
			hooks:    probeNewer,
			wantExit: true,
		},
		{
			name:     "wrapped database newer and installed binary upgraded exits",
			err:      storage.PushNotStartedError{Err: tooNewDB},
			hooks:    probeNewer,
			wantExit: true,
		},
		{
			name:     "daemon newer and installed binary upgraded exits",
			err:      newerDaemon,
			hooks:    probeNewer,
			wantExit: true,
		},
		{
			name:     "database newer but installed binary unchanged keeps retrying",
			err:      tooNewDB,
			hooks:    probeSame,
			wantExit: false,
		},
		{
			name:     "database newer but probe fails keeps retrying",
			err:      tooNewDB,
			hooks:    probeUnavailable,
			wantExit: false,
		},
		{
			name:     "daemon older than watcher keeps retrying even if newer binary installed",
			err:      olderDaemon,
			hooks:    probeNewer,
			wantExit: false,
		},
		{
			name:     "transient error keeps retrying even if newer binary installed",
			err:      transientErr,
			hooks:    probeNewer,
			wantExit: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := replicaWatchUpgradeExitError(t.Context(), "pg watch", tt.err, tt.hooks)
			if tt.wantExit {
				require.Error(t, got)
				assert.Contains(t, got.Error(), "0.53.0")
				assert.Contains(t, got.Error(), "0.52.0")
			} else {
				assert.NoError(t, got)
			}
		})
	}
}

func TestArchivePushWatchExitsWhenUpgradedOnVersionMismatch(t *testing.T) {
	clitest.SetTestVersion(t, "0.52.0")

	for _, label := range []string{"pg watch", "clickhouse watch"} {
		t.Run(label, func(t *testing.T) {
			var pushes atomic.Int32
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)

			hooks := &archivePushWatchHooks{
				probeInstalledBinary: func(context.Context) (string, string, bool) {
					return "0.53.0", "newsha", true
				},
			}
			watch := archivePushWatch{
				hooks:    hooks,
				label:    label,
				debounce: time.Hour,
				interval: time.Hour,
				push: func(context.Context, pushReason, bool, *filewatch.WatchBatch) error {
					pushes.Add(1)
					return &db.DataVersionTooNewError{DatabaseVersion: 240, BinaryVersion: 228}
				},
				startNotifications: func(context.Context, func()) (func(), func()) {
					return func() {}, func() {}
				},
			}
			err := watch.run(ctx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "installed binary (0.53.0) differs from running binary (0.52.0)")
			assert.Equal(t, int32(1), pushes.Load(), "must exit after the first mismatch without retrying or running a shutdown flush")
		})
	}
}

func TestPushLoopExitsOnFatalErrorDuringIntervalPush(t *testing.T) {
	t.Parallel()
	floorCh := make(chan time.Time, 1)
	var pushes atomic.Int32
	fatalSentinel := errors.New("installed binary upgraded")

	loop := &pushLoop{
		debounce: time.Hour,
		maxRetry: time.Hour,
		dirty:    make(chan struct{}, 1),
		floor:    floorCh,
		after:    func(time.Duration) <-chan time.Time { return make(chan time.Time) },
		label:    "pg watch",
		push: func(_ context.Context, reason pushReason, _ *filewatch.WatchBatch) error {
			n := pushes.Add(1)
			if n == 1 {
				return nil
			}
			assert.Equal(t, reasonInterval, reason)
			return &db.DataVersionTooNewError{DatabaseVersion: 240, BinaryVersion: 228}
		},
		fatalErr: func(_ context.Context, err error) error {
			if db.IsDataVersionTooNew(err) {
				return fatalSentinel
			}
			return nil
		},
	}

	// Simulate an already-running watcher whose startup push succeeded, then
	// an interval push hits a version mismatch after an upgrade on disk.
	loop.enqueueUnscoped(reasonStartup, nil, false)
	loop.runNextTask(t.Context(), false)
	require.NoError(t, loop.exitErr)

	floorCh <- time.Now()
	loop.Run(t.Context())
	require.ErrorIs(t, loop.exitErr, fatalSentinel)
	assert.Equal(t, int32(2), pushes.Load(), "must not run a shutdown flush after fatal upgrade exit")
}

func TestResolveInstalledBinaryPathHomebrewAfterUpgrade(t *testing.T) {
	t.Parallel()
	prefix := t.TempDir()
	oldBin := filepath.Join(prefix, "Cellar", "agentsview", "0.52.0", "bin", "agentsview")
	newBin := filepath.Join(prefix, "Cellar", "agentsview", "0.53.0", "bin", "agentsview")
	stableLink := filepath.Join(prefix, "bin", "agentsview")

	require.NoError(t, os.MkdirAll(filepath.Dir(oldBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(newBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(stableLink), 0o755))
	require.NoError(t, os.WriteFile(oldBin, []byte("old"), 0o755))
	require.NoError(t, os.WriteFile(newBin, []byte("new"), 0o755))
	// Symlink now points at 0.53.0 while the running process's executable is still 0.52.0.
	requireSymlink(t, newBin, stableLink)

	got := resolveInstalledBinaryPath("agentsview", func() (string, error) {
		return oldBin, nil
	})
	assert.Equal(t, stableLink, got)

	// Absolute argv[0] pointing to the stable symlink wins directly.
	gotAbs := resolveInstalledBinaryPath(stableLink, func() (string, error) {
		return oldBin, nil
	})
	assert.Equal(t, stableLink, gotAbs)
}

func TestLocalOwnerPushWatchExitsWithoutHangingOnUpgrade(t *testing.T) {
	clitest.SetTestVersion(t, "0.52.0")

	for _, failAt := range []struct {
		name      string
		failCount int32
	}{
		{name: "startup push", failCount: 1},
		{name: "interval push", failCount: 2},
	} {
		t.Run(failAt.name, func(t *testing.T) {
			backend := testLocalArchiveWriteBackend(t)
			var pushes atomic.Int32
			floorCh := make(chan time.Time, 1)
			tooNew := &db.DataVersionTooNewError{DatabaseVersion: 240, BinaryVersion: 228}

			backend.watchHooks = &archivePushWatchHooks{
				startWatcher: func(
					config.Config, *syncpkg.Engine, filewatch.WatchCallback,
					filewatch.WatcherOptions,
				) (func(), func(), []string) {
					return func() {}, func() {}, nil
				},
				startupSync: func(context.Context, *syncpkg.Engine, bool) (bool, error) {
					return false, nil
				},
				newReplicaPusher: func(*syncpkg.Engine) *replicaPusher {
					target := &fakeTarget{}
					target.onPush = func() {
						if pushes.Add(1) >= failAt.failCount {
							target.pushErr = tooNew
						}
					}
					return &replicaPusher{
						session: archivepush.ReplicaSession{
							Connect: func(context.Context) (storage.Pusher, error) {
								return target, nil
							},
						},
						vectors: newVectorReconcile(),
					}
				},
				newLoop: func(
					label string, debounce, interval time.Duration,
					push func(context.Context, pushReason, *filewatch.WatchBatch) error,
				) (*pushLoop, func()) {
					loop, ticker := newPushLoopWithLabel(label, debounce, interval, push)
					loop.floor = floorCh
					return loop, ticker.Stop
				},
				probeInstalledBinary: func(context.Context) (string, string, bool) {
					return "0.53.0", "newsha", true
				},
			}

			if failAt.failCount == 2 {
				floorCh <- time.Now()
			}

			// Use an uncanceled context so any missing worker cancellation
			// hangs until the test timeout rather than masking the bug.
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)

			err := backend.ReplicaPushWatch(
				ctx,
				pgReplica{},
				storage.ConfiguredReplica{Target: storage.ReplicaTarget{URL: "postgres://example/test", Schema: "agentsview"}},
				ReplicaPushConfig{},
				nil, nil, time.Hour, time.Hour,
			)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "installed binary (0.53.0) differs from running binary (0.52.0)")
			assert.Equal(t, failAt.failCount, pushes.Load())
		})
	}
}

func TestParseVersionOutput(t *testing.T) {
	t.Parallel()
	ver, commit := parseVersionOutput([]byte(`{"schema_version":1,"name":"agentsview","version":"0.53.0","commit":"deadbeef","build_date":"2026-12-30"}`))
	assert.Equal(t, "0.53.0", ver)
	assert.Equal(t, "deadbeef", commit)

	ver, commit = parseVersionOutput([]byte("agentsview 0.53.0 (commit cafebabe, built 2026-12-30)\n"))
	assert.Equal(t, "0.53.0", ver)
	assert.Equal(t, "cafebabe", commit)
}

func TestServiceStatusReportsOlderRunningWatcherAndMatchingHealth(t *testing.T) {
	dir := t.TempDir()
	clitest.SetTestVersion(t, "0.52.0")

	target := storage.ConfiguredReplica{
		Name: "team",
		Target: storage.ReplicaTarget{
			URL:    "postgres://example/team",
			Schema: "agentsview",
		},
	}
	otherTarget := storage.ConfiguredReplica{
		Name: "team",
		Target: storage.ReplicaTarget{
			URL:    "postgres://example/other",
			Schema: "agentsview",
		},
	}

	now := time.Date(2026, 12, 30, 16, 0, 0, 0, time.UTC)
	health := newReplicaWatchHealth(dir, "pg", target, 15*time.Minute, func() time.Time { return now })
	health.finish(nil)

	// Without a live lifecycle record, no running version is reported, while
	// LastSuccessAt is returned only for the matching target and destination.
	stopped := readServiceWatchStatus(dir, "pg", target, true)
	assert.Empty(t, stopped.runningVersion)
	assert.Equal(t, "2026-12-30T16:00:00Z", stopped.lastSuccessAt)

	mismatched := readServiceWatchStatus(dir, "pg", otherTarget, true)
	assert.Empty(t, mismatched.lastSuccessAt, "health record from another destination must not be reported")

	// Publish the same lifecycle runtime record that existing watchers write
	// under v0.51+, then upgrade the installed version to 0.53.0.
	_, cleanup, err := runtimestate.InstallReplicaWatchLifecycle(dir, "pg", target.Name)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	buildinfo.Version = "0.53.0"
	running := readServiceWatchStatus(dir, "pg", target, true)
	if runtime.GOOS != "windows" {
		assert.Equal(t, "0.52.0", running.runningVersion)
	}
	assert.Equal(t, "2026-12-30T16:00:00Z", running.lastSuccessAt)

	// Another target must not inherit this watcher's version or last success.
	otherName := storage.ConfiguredReplica{Name: "other", Target: target.Target}
	otherStatus := readServiceWatchStatus(dir, "pg", otherName, true)
	assert.Empty(t, otherStatus.runningVersion)
	assert.Empty(t, otherStatus.lastSuccessAt)

	var out strings.Builder
	writeServiceStatusReport(
		&out, "Service is active", running.lastSuccessAt, true,
		"0.52.0", buildinfo.Version,
	)
	assert.Equal(
		t,
		"Service is active\nRunning version: 0.52.0 (installed: 0.53.0; restart the service to upgrade)\nLast push: 2026-12-30T16:00:00Z\n",
		out.String(),
	)

	// Matching versions omit the upgrade warning.
	var sameOut strings.Builder
	writeServiceStatusReport(&sameOut, "Service is active", running.lastSuccessAt, true, "0.53.0", "0.53.0")
	assert.Equal(t, "Service is active\nLast push: 2026-12-30T16:00:00Z\n", sameOut.String())

	// Newer running watcher does not print reversed upgrade advice.
	var newerOut strings.Builder
	writeServiceStatusReport(&newerOut, "Service is active", running.lastSuccessAt, true, "0.54.0", "0.53.0")
	assert.Equal(
		t,
		"Service is active\nRunning version: 0.54.0 (installed: 0.53.0; running watcher is newer than this binary)\nLast push: 2026-12-30T16:00:00Z\n",
		newerOut.String(),
	)

	// Non-semver version skew uses neutral wording.
	var devOut strings.Builder
	writeServiceStatusReport(&devOut, "Service is active", running.lastSuccessAt, true, "dev", "0.53.0")
	assert.Equal(
		t,
		"Service is active\nRunning version: dev (installed: 0.53.0; restart the service to match the installed binary)\nLast push: 2026-12-30T16:00:00Z\n",
		devOut.String(),
	)
}

func TestServiceStatusFailedFirstPushReportsNeverInsteadOfWatermark(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	appCfg := config.Config{
		DataDir: dir,
		DBPath:  dbPath,
		PG: config.PGConfig{
			URL:    "postgres://example/team",
			Schema: "agentsview",
		},
	}
	target := storage.ConfiguredReplica{
		Target: storage.ReplicaTarget{
			URL:    appCfg.PG.URL,
			Schema: appCfg.PG.Schema,
		},
	}
	// Seed a database watermark that moved before a push failed.
	backend := testLocalArchiveWriteBackend(t)
	appCfg.DBPath = backend.appCfg.DBPath
	_, err := backend.database.Writer().ExecContext(
		t.Context(),
		`INSERT INTO pg_sync_state (key, value) VALUES (?, ?)`,
		"last_push_at", "2026-12-30T15:00:00Z",
	)
	require.NoError(t, err)

	// Write a matching health record whose first push failed (LastSuccessAt is zero).
	now := time.Date(2026, 12, 30, 15, 0, 5, 0, time.UTC)
	health := newReplicaWatchHealth(dir, "pg", target, 15*time.Minute, func() time.Time { return now })
	health.start()
	health.finish(errors.New("push finalization failed"))

	watchStatus := readServiceWatchStatus(dir, "pg", target, true)
	assert.True(t, watchStatus.hasMatchingHealth)
	assert.Empty(t, watchStatus.lastSuccessAt)

	lastPush, available := resolveServiceStatusLastPush(
		t.Context(), appCfg, pgReplica{}, target, true, watchStatus,
	)
	assert.True(t, available)
	assert.Empty(t, lastPush, "failed first push must report never instead of falling back to DB watermark")
	assert.Equal(t, "never", db.ValueOrNever(lastPush))
}

func TestPrepareReplicaPushWatchWaitsInsteadOfRestartLoopWithOlderDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	// Publish an older incompatible persistent daemon runtime.
	endpoint := runtimetest.NewPingDaemon(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.RuntimeRecordForEndpoint(endpoint, func(rec *daemon.RuntimeRecord) {
		rec.Version = "0.50.0"
		rec.Metadata["api_version"] = "1"
		rec.Metadata["data_version"] = "1"
		rec.Metadata["persistent"] = "true"
	}))
	clitest.SetTestVersion(t, "0.53.0")

	appCfg := config.Config{
		DataDir: dir,
		DBPath:  filepath.Join(dir, "sessions.db"),
		PG: config.PGConfig{
			URL:    "postgres://example/team",
			Schema: "agentsview",
		},
	}

	run, cleanup, err := prepareReplicaPushWatch(
		t.Context(), pgReplica{}, appCfg, ReplicaPushConfig{}, "", false,
	)
	require.NoError(t, err, "newly upgraded watcher must not exit into a restart loop while an older persistent daemon is running")
	require.NotNil(t, run)
	t.Cleanup(cleanup)

	// The older persistent daemon must still be untouched (not killed/replaced).
	rt, compatErr := runtimestate.FindIncompatibleWritableDaemonRuntime(t.Context(), dir, "")
	require.Error(t, compatErr)
	require.NotNil(t, rt)
	assert.Equal(t, "0.50.0", rt.Record.Version)
}

func TestWatchPushWriterDoesNotPingIncompatibleTemporaryDaemon(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	var pings atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pings.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"agentsview-daemon","pid":` + strconv.Itoa(os.Getpid()) + `,"version":"0.50.0"}`))
	}))
	t.Cleanup(srv.Close)

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	rec := daemon.NewRuntimeRecord(
		runtimestate.DaemonService,
		"0.50.0",
		daemon.Endpoint{Network: "tcp", Address: net.JoinHostPort(host, portStr)},
	)
	rec.Metadata = map[string]string{
		runtimestate.RuntimeHost:        host,
		"port":                          strconv.Itoa(port),
		"api_version":                   "1",
		"data_version":                  "1",
		"persistent":                    "false",
		runtimestate.RuntimeIdleTimeout: "4s",
	}
	runtimetest.WriteRuntimeRecordFixture(t, dir, rec)
	clitest.SetTestVersion(t, "0.53.0")

	appCfg := config.Config{
		DataDir:           dir,
		DBPath:            filepath.Join(dir, "sessions.db"),
		NoDaemonAutostart: true,
	}
	backend := daemonArchiveWriteBackend{appCfg: appCfg}
	nextWriter := backend.watchPushWriter()

	// Repeated watch retries (both push retries and notification retries) must
	// not send HTTP pings to the incompatible temporary daemon, allowing its
	// idle shutdown timer to expire naturally.
	for range 3 {
		_, _, werr := nextWriter(t.Context())
		require.Error(t, werr)
		var compat *daemonctl.LongLivedCompatibilityError
		require.ErrorAs(t, werr, &compat)
		assert.False(t, compat.DaemonAhead)
	}
	assert.Zero(t, pings.Load(), "retries must not ping an incompatible temporary daemon")

	// Once the temporary daemon exits and removes its runtime record, the next
	// retry resolves a writer cleanly.
	runtimestate.RemoveDaemonRuntime(dir)
	writer, cleanup, err := nextWriter(t.Context())
	require.NoError(t, err)
	require.NotNil(t, writer)
	t.Cleanup(cleanup)
}

func TestWatchPushWriterDoesNotPingIncompatibleTemporaryStartupFallback(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	var pings atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pings.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"agentsview-daemon","pid":` + strconv.Itoa(os.Getpid()) + `,"version":"0.50.0"}`))
	}))
	t.Cleanup(srv.Close)

	host, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	if !ok {
		t.Skip("process create time unavailable")
	}
	runtimetest.WriteStartupFallbackFixture(
		t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10),
	)
	state := runtimestate.ReadStartupState(dir)
	require.NotNil(t, state)
	state.APIVersion = 1
	state.DataVersion = 1
	state.Persistent = false
	state.IdleTimeout = "4s"
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), data, 0o600))

	appCfg := config.Config{
		DataDir:           dir,
		DBPath:            filepath.Join(dir, "sessions.db"),
		NoDaemonAutostart: true,
	}
	backend := daemonArchiveWriteBackend{appCfg: appCfg}
	nextWriter := backend.watchPushWriter()

	for range 3 {
		_, _, werr := nextWriter(t.Context())
		require.Error(t, werr)
		var compat *daemonctl.LongLivedCompatibilityError
		require.ErrorAs(t, werr, &compat)
		assert.False(t, compat.DaemonAhead)
	}
	assert.Zero(t, pings.Load(), "retries must not ping an incompatible temporary startup fallback")
}

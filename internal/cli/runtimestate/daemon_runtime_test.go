package runtimestate_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/daemon"
)

func TestRuntimeRecordIdentityState(t *testing.T) {
	identity, ok := daemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok, "must be able to read this process identity")
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok, "must be able to read this process create time")

	mismatched := clitest.MismatchedProcessIdentity(t, identity)

	legacy := strconv.FormatInt(createTime, 10)
	tests := []struct {
		name       string
		v2         daemon.ProcessIdentity
		createTime string
		want       runtimestate.ProcessCreateTimeState
	}{
		{name: "v2 match overrides legacy mismatch", v2: identity, createTime: "1", want: runtimestate.ProcessCreateTimeMatch},
		{name: "v2 mismatch overrides legacy match", v2: mismatched, createTime: legacy, want: runtimestate.ProcessCreateTimeMismatch},
		{name: "present malformed v2 stays unknown", v2: "future-v1:12345", createTime: legacy, want: runtimestate.ProcessCreateTimeUnknown},
		{name: "legacy match", createTime: legacy, want: runtimestate.ProcessCreateTimeMatch},
		{name: "legacy mismatch", createTime: "1", want: runtimestate.ProcessCreateTimeMismatch},
		{name: "legacy unknown", createTime: "not-a-time", want: runtimestate.ProcessCreateTimeUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := daemon.RuntimeRecord{
				PID:               os.Getpid(),
				ProcessIdentityV2: tt.v2,
				Metadata: map[string]string{
					runtimestate.RuntimeCreateTime: tt.createTime,
				},
			}
			assert.Equal(t, tt.want, runtimestate.RuntimeRecordIdentityState(rec))
		})
	}
}

// TestSameProcessStartMarkerNeverReportsExternal hammers the race between
// TryMarkDaemonStarting's flock-acquire-then-register sequence and the
// IsExternalDaemonStarting probe: a start marker owned by this process must
// never be classified as an external daemon startup, even mid-acquisition.
// Misclassification makes waitForExternalServeStartup return before the
// same-process owner publishes its runtime record, which surfaced as a flaky
// "serve --background is already in progress" error in
// TestEnsureBackgroundServeConcurrentLaunchConvergesOnDaemon.
func TestSameProcessStartMarkerNeverReportsExternal(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o700))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtimestate.MarkDaemonStarting(t.Context(), dir)
			runtimestate.UnmarkDaemonStarting(dir)
		}
	})
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
		runtimestate.UnmarkDaemonStarting(dir)
	})

	deadline := time.Now().Add(300 * time.Millisecond) //nolint:kennlint // deadlinetest: absence check; repeated lock probes must never classify this process as an external startup
	for time.Now().Before(deadline) {
		require.False(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir),
			"same-process start marker reported as external")
	}
}

func failRuntimeRecordListing(t *testing.T) {
	t.Helper()
	oldList := runtimestate.ListDaemonRuntimeRecords
	runtimestate.ListDaemonRuntimeRecords = func(runtimestate.DaemonRuntimeStore) ([]daemon.RuntimeRecord, error) {
		return nil, errors.New("store unavailable")
	}
	t.Cleanup(func() { runtimestate.ListDaemonRuntimeRecords = oldList })
}

func TestFindDaemonRuntime_UsesStartupFallbackWhenRuntimeStoreInspectionFails(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(
		t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10),
	)
	failRuntimeRecordListing(t)

	rt := runtimestate.FindDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.True(t, rt.RuntimeFallback)
	assert.Equal(t, port, rt.Port)
}

func TestFindIncompatibleDaemonRuntime_UsesStartupFallbackWhenRuntimeStoreInspectionFails(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(
		t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10),
	)
	state := runtimestate.ReadStartupState(dir)
	require.NotNil(t, state)
	state.APIVersion = runtimestate.DaemonAPIVersion + 1
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), data, 0o600))
	failRuntimeRecordListing(t)

	rt, compatErr := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	require.Error(t, compatErr)
	assert.True(t, rt.RuntimeFallback)
	assert.ErrorContains(t, compatErr, "API version")
}

func TestWritableDaemonFallbackResolver(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))

	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.True(t, rt.RuntimeFallback)
	assert.Equal(t, port, rt.Port)

	state := runtimestate.ReadStartupState(dir)
	require.NotNil(t, state)
	state.CreateTime = "1"
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), data, 0o600))
	assert.Nil(t, runtimestate.FindWritableDaemonRuntime(t.Context(), dir), "stale fallback must fail closed")
}

func TestFindWritableDaemonRuntime_StartupFallbackSurvivesStartLockProbeError(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	state := runtimestate.StartupState{
		PID:          os.Getpid(),
		StartedAt:    time.Now().Add(-time.Minute),
		Phase:        "starting HTTP server",
		Host:         host,
		Port:         port,
		RuntimeError: "permission denied writing runtime record",
		CreateTime:   strconv.FormatInt(createTime, 10),
		APIVersion:   runtimestate.DaemonAPIVersion,
		DataVersion:  db.CurrentDataVersion(),
		UpdatedAt:    time.Now(),
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), data, 0o600))

	oldTryLock := runtimestate.TryAcquireStartLock
	runtimestate.TryAcquireStartLock = func(daemon.RuntimeStore, context.Context) (func(), bool, error) {
		return nil, false, errors.New("simulated lock probe failure")
	}
	t.Cleanup(func() { runtimestate.TryAcquireStartLock = oldTryLock })

	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.True(t, rt.RuntimeFallback)
	assert.True(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
}

func TestLocalWritableDaemonRecordsWithFallbackPreservesReadOnlyRecords(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	readOnlyHost, readOnlyPort := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteRuntimeRecordFixture(t, dir, daemon.RuntimeRecord{
		PID:       os.Getpid(),
		Service:   runtimestate.DaemonService,
		Version:   "test",
		Network:   daemon.NetworkTCP,
		Address:   net.JoinHostPort(readOnlyHost, strconv.Itoa(readOnlyPort)),
		StartedAt: time.Now(),
		Metadata: map[string]string{
			runtimestate.RuntimeHost:        readOnlyHost,
			runtimestate.RuntimePort:        strconv.Itoa(readOnlyPort),
			runtimestate.RuntimeReadOnly:    "true",
			runtimestate.RuntimeAPIVersion:  strconv.Itoa(runtimestate.DaemonAPIVersion),
			runtimestate.RuntimeDataVersion: strconv.Itoa(db.CurrentDataVersion()),
			runtimestate.RuntimeCreateTime:  strconv.FormatInt(createTime, 10),
		},
	})
	host, port := runtimetest.PingServer(t)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))

	records, fallback := runtimestate.LocalWritableDaemonRecordsWithFallback(t.Context(), dir, "")
	require.True(t, fallback)
	require.Len(t, records, 2)

	readOnlySeen := false
	writableSeen := false
	for _, rec := range records {
		rt := runtimestate.DaemonRuntimeFromRecord(rec)
		if rt.ReadOnly {
			readOnlySeen = true
			assert.Equal(t, readOnlyPort, rt.Port)
			continue
		}
		writableSeen = true
		assert.Equal(t, port, rt.Port)
	}
	assert.True(t, readOnlySeen)
	assert.True(t, writableSeen)
}

func TestFindDaemonRuntime_IgnoresIncompatibleStartupStateFallback(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(
		t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10),
	)
	state := runtimestate.ReadStartupState(dir)
	require.NotNil(t, state)
	state.APIVersion = runtimestate.DaemonAPIVersion + 1
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), data, 0o600))

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
	rt, compatErr := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	require.Error(t, compatErr)
	assert.Contains(t, compatErr.Error(), "API version")
	assert.True(t, rt.RuntimeFallback)
}

func TestWriteDaemonRuntimeFailurePreservesManagedCaddyIdentity(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimestate.MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	runtimestate.NewStartupStateWriter(dir, time.Now).SetPhase("starting HTTP server")
	host, port := runtimetest.PingServer(t)
	runtimePath, err := runtimestate.RuntimeStore(dir).Path(os.Getpid())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(runtimePath, 0o700))
	caddyCreateTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)

	_, err = runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(nil,
		dir, host, port, "test", "", false, false, false, nil, os.Getpid(),
	)
	require.Error(t, err)

	state := runtimestate.ReadStartupState(dir)
	require.NotNil(t, state)
	assert.Equal(t, os.Getpid(), state.CaddyPID)
	assert.Equal(t, strconv.FormatInt(caddyCreateTime, 10), state.CaddyCreateTime)

	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.Equal(t, strconv.Itoa(os.Getpid()), rt.Record.Metadata[runtimestate.RuntimeCaddyPID])
	assert.Equal(t, strconv.FormatInt(caddyCreateTime, 10), rt.Record.Metadata[runtimestate.RuntimeCaddyCreateTime])
}

func assertRuntimeRecordRemoved(
	t *testing.T,
	dataDir string,
	pid int,
	msgAndArgs ...any,
) {
	t.Helper()
	if len(msgAndArgs) == 0 {
		msgAndArgs = []any{"runtime record should be removed"}
	}
	clitest.AssertPathRemoved(t, runtimetest.RuntimePath(dataDir, pid), msgAndArgs...)
}

func requireFoundRuntime(
	t *testing.T, dataDir string, authTokens ...string,
) *runtimestate.DaemonRuntime {
	t.Helper()
	rt := runtimestate.FindDaemonRuntime(t.Context(), dataDir, authTokens...)
	require.NotNil(t, rt, "expected running server")
	return rt
}

func requireMigratedIncompatibleRuntime(
	t *testing.T, dataDir string,
) *runtimestate.DaemonRuntime {
	t.Helper()
	rt, err := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dataDir)
	require.NotNil(t, rt, "expected incompatible runtime")
	require.Error(t, err)
	return rt
}

func writeProbeableLegacyRuntime(
	t *testing.T,
	dataDir string,
	state runtimestate.LegacyStateFile,
) (clitest.DaemonEndpoint, string) {
	t.Helper()
	endpoint := runtimetest.NewPingDaemon(t)
	if state.PID == 0 {
		state.PID = os.Getpid()
	}
	if state.Host == "" {
		state.Host = endpoint.Host
	}
	if state.Port == 0 {
		state.Port = endpoint.Port
	}
	return endpoint, runtimetest.WriteLegacyRuntimeState(t, dataDir, state)
}

func rewriteLegacyState(
	t *testing.T,
	path string,
	mutate func(*runtimestate.LegacyStateFile),
) {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var state runtimestate.LegacyStateFile
	require.NoError(t, json.Unmarshal(data, &state))
	mutate(&state)
	data, err = json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func TestWriteAndRemoveDaemonRuntime(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	endpoint := runtimetest.NewPingDaemon(t)

	path, err := runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(nil,
		dir, endpoint.Host, endpoint.Port, "1.0.0", "", false, true, true, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, runtimetest.RuntimePath(dir, os.Getpid()), path)

	rec := clitest.ReadRuntimeRecord(t, path)
	assert.Equal(t, runtimestate.DaemonService, rec.Service)
	assert.Equal(t, "1.0.0", rec.Version)
	assert.Equal(t, os.Getpid(), rec.PID)
	assert.Equal(t, daemon.NetworkTCP, rec.Network)
	assert.Equal(t, endpoint.Addr, rec.Address)
	assert.Equal(t, "true", rec.Metadata[runtimestate.RuntimeRequireAuth])
	assert.Equal(t, "true", rec.Metadata[runtimestate.RuntimeNoSync])
	assert.Equal(t, strconv.Itoa(runtimestate.DaemonAPIVersion), rec.Metadata[runtimestate.RuntimeAPIVersion])
	assert.Equal(t, strconv.Itoa(db.CurrentDataVersion()), rec.Metadata[runtimestate.RuntimeDataVersion])

	rt := runtimestate.DaemonRuntimeFromRecord(rec)
	assert.True(t, rt.RequireAuth)
	assert.True(t, rt.RequireAuthKnown)
	assert.True(t, rt.NoSync)

	runtimestate.RemoveDaemonRuntime(dir)
	clitest.AssertPathRemoved(t, path, "runtime record not removed")
}

func TestDaemonRuntimeStoreLegacyRecords(t *testing.T) {
	for _, tt := range []struct {
		name     string
		wrongPID bool
	}{
		{name: "record whose PID differs from its filename is ignored", wrongPID: true},
		{name: "older legacy record precedes new runtime record"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			store := runtimestate.DaemonRuntimeStore{Dir: filepath.Join(dir, "run"), LegacyDir: dir}
			rec := daemon.NewRuntimeRecord(runtimestate.DaemonService, "test", daemon.Endpoint{
				Network: daemon.NetworkTCP, Address: "127.0.0.1:1",
			})
			filenamePID := rec.PID
			if tt.wrongPID {
				filenamePID = clitest.DeadPID(t)
			}
			path := filepath.Join(dir, fmt.Sprintf("daemon.%d.json", filenamePID))
			body, err := json.Marshal(rec)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, body, 0o600))
			var newPath string
			if !tt.wrongPID {
				newRec := rec
				newRec.PID++
				newRec.StartedAt = rec.StartedAt.Add(time.Hour)
				newPath, err = store.Write(newRec)
				require.NoError(t, err)
			}

			records, err := store.List()
			require.NoError(t, err)
			if tt.wrongPID {
				assert.Empty(t, records)
				assert.FileExists(t, path)
				return
			}
			require.Len(t, records, 2)
			assert.Equal(t, newPath, records[1].SourcePath)
			assert.Equal(t, rec.PID, records[0].PID)
			assert.Equal(t, path, records[0].SourcePath)
			assert.FileExists(t, path)
		})
	}
}

func TestFindDaemonRuntime_NoFiles(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
}

func TestFindDaemonRuntime_StaleFile(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	_, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
		"127.0.0.1", 9999,
		clitest.WithRuntimePID(clitest.DeadPID(t)),
		clitest.WithRuntimeVersion("1.0.0"),
	))
	require.NoError(t, err)

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir), "expected nil for stale PID")
	assert.False(t, runtimestate.IsDaemonActive(t.Context(), dir), "dead runtime record should not be active")
}

func TestFindDaemonRuntime_InvalidJSON(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	path := runtimetest.RuntimePath(dir, os.Getpid())
	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o644))

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir), "expected nil for invalid JSON")
}

func TestFindDaemonRuntime_IgnoresNonRuntimeFiles(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	require.NoError(t, os.WriteFile(
		runtimetest.RuntimePath(dir, os.Getpid())+".tmp",
		[]byte("{}"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		dir+"/config.json",
		[]byte("{}"), 0o644,
	))

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
}

func TestFindDaemonRuntime_LiveProcess(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	endpoint, _ := runtimetest.WriteLiveRuntime(t, dir, false, clitest.WithRuntimeVersion("1.0.0"))

	result := requireFoundRuntime(t, dir)
	assert.Equal(t, endpoint.Port, result.Port)
	assert.Equal(t, os.Getpid(), result.Record.PID)
	assert.False(t, result.ReadOnly)
}

func TestFindDaemonRuntime_IgnoresIncompatibleRuntime(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimetest.WriteLiveRuntime(t, dir, false,
		clitest.WithRuntimeVersion("old"),
		runtimetest.WithRuntimeAPIVersion(14), // API 14 cannot interpret idle catch-up readiness.
	)

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir))
	rt, compatErr := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	require.Error(t, compatErr)
	assert.Contains(t, compatErr.Error(), "API version")
	assert.Contains(t, compatErr.Error(), "restart the daemon")
	assert.True(t, runtimestate.IsLocalDaemonActive(t.Context(), dir),
		"incompatible writable daemon still owns the local archive")
}

func TestFindDaemonRuntime_ReadOnly(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimetest.WriteLiveRuntime(t, dir, true, clitest.WithRuntimeVersion("1.0.0"))

	result := requireFoundRuntime(t, dir)
	assert.True(t, result.ReadOnly)
	assert.False(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
	assert.True(t, runtimestate.IsDaemonActive(t.Context(), dir))
}

func TestFindDaemonRuntime_BindAllMetadata(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	endpoint := runtimetest.NewPingDaemon(t)
	_, err := runtimestate.WriteDaemonRuntime(dir, "0.0.0.0", endpoint.Port, "1.0.0", false)
	require.NoError(t, err)

	result := requireFoundRuntime(t, dir)
	assert.Equal(t, "0.0.0.0", result.Host)
	assert.Equal(t, endpoint.Port, result.Port)
}

func TestFindDaemonRuntime_UsesAuthToken(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.AuthenticatedPingServer(t, "secret")
	_, err := runtimestate.WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir),
		"expected no discovery without bearer token")

	result := runtimestate.FindDaemonRuntime(t.Context(), dir, "secret")
	require.NotNil(t, result, "expected discovery with bearer token")
	assert.Equal(t, port, result.Port)
	assert.False(t, result.ReadOnly)
}

func TestFindDaemonRuntimeWithSignedLoopbackService(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "https://127.0.0.1:4443")
	t.Setenv("AGENTSVIEW_SIGNING_KEY_ID", "example")
	t.Setenv("AGENTSVIEW_SIGNING_KEY_FILE", filepath.Join(t.TempDir(), "key"))
	dir := runtimetest.RuntimeTestDir(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"ok":true,"service":"agentsview","pid":%d,"project_identity_backfill_error":"blocked"}`, os.Getpid())
	}))
	t.Cleanup(ts.Close)
	ep := clitest.ServerEndpoint(t, ts)
	runtimetest.WriteDaemonRuntime(t, dir, ep.Host, ep.Port, "test", false)
	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir, "")
	require.NotNil(t, rt)
	assert.Equal(t, "blocked", rt.BackfillError)
}

func TestIsDaemonActive_LivePIDNoPingClaimsOwnership(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimetest.WriteRuntimeRecordFixture(t, dir, runtimetest.DaemonRuntimeRecord(
		"127.0.0.1", 59999,
		clitest.WithRuntimeVersion("1.0.0"),
	))

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir), "expected no discoverable daemon")
	assert.True(t, runtimestate.IsDaemonActive(t.Context(), dir),
		"live runtime record should still suppress writes")
	assert.True(t, runtimestate.IsLocalDaemonActive(t.Context(), dir),
		"live writable runtime record should claim the SQLite archive")
}

func TestIsDaemonActive_DeadPIDDaemonRuntime(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	pid := clitest.DeadPID(t)
	path, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
		"127.0.0.1", 59994,
		clitest.WithRuntimePID(pid),
	))
	require.NoError(t, err)

	assert.False(t, runtimestate.IsDaemonActive(t.Context(), dir), "expected false for dead PID runtime record")
	clitest.AssertPathRemoved(t, path, "dead runtime record not cleaned up")
}

func TestIsDaemonActive_StartLock(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)

	require.False(t, runtimestate.IsDaemonActive(t.Context(), dir), "expected false with no files")

	runtimestate.MarkDaemonStarting(t.Context(), dir)
	require.True(t, runtimestate.IsDaemonActive(t.Context(), dir), "expected true with start lock")

	runtimestate.UnmarkDaemonStarting(dir)
	require.False(t, runtimestate.IsDaemonActive(t.Context(), dir), "expected false after start lock released")
}

func TestFindDaemonRuntime_MigratesLegacyWritableStateFile(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	startedAt := time.Now().UTC().Add(-time.Minute)
	endpoint, legacyPath := writeProbeableLegacyRuntime(t, dir, runtimestate.LegacyStateFile{
		Version:   "legacy",
		StartedAt: startedAt.Format(time.RFC3339Nano),
	})

	result := runtimestate.FindDaemonRuntime(t.Context(), dir)
	require.Nil(t, result, "legacy state without compatibility metadata is incompatible")
	incompatible := requireMigratedIncompatibleRuntime(t, dir)
	assert.Equal(t, os.Getpid(), incompatible.Record.PID)
	assert.Equal(t, endpoint.Host, incompatible.Host)
	assert.Equal(t, endpoint.Port, incompatible.Port)
	assert.Equal(t, "legacy", incompatible.Record.Version)
	assert.False(t, incompatible.ReadOnly)
	assert.True(t, runtimestate.IsDaemonActive(t.Context(), dir))
	assert.True(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))

	clitest.AssertPathRemoved(t, legacyPath,
		"migrated legacy state file should be removed")
	runtimePath := runtimetest.RuntimePath(dir, os.Getpid())
	assert.FileExists(t, runtimePath, "kit runtime record should be written")
}

func TestFindDaemonRuntime_MigratesLegacyReadOnlyStateFile(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	_, legacyPath := writeProbeableLegacyRuntime(t, dir, runtimestate.LegacyStateFile{
		ReadOnly: true,
	})

	result := runtimestate.FindDaemonRuntime(t.Context(), dir)
	require.Nil(t, result, "read-only legacy state without compatibility metadata is incompatible")
	incompatible := requireMigratedIncompatibleRuntime(t, dir)
	assert.True(t, incompatible.ReadOnly)
	assert.False(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
	assert.True(t, runtimestate.IsDaemonActive(t.Context(), dir))
	clitest.AssertPathRemoved(t, legacyPath,
		"migrated legacy state file should be removed")
}

func TestFindDaemonRuntime_LegacyStateFileUsesPortFromName(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	endpoint, legacyPath := writeProbeableLegacyRuntime(t, dir, runtimestate.LegacyStateFile{})
	rewriteLegacyState(t, legacyPath, func(state *runtimestate.LegacyStateFile) {
		state.Port = 0
	})

	result, compatErr := runtimestate.FindIncompatibleDaemonRuntime(t.Context(), dir)
	require.NotNil(t, result, "expected legacy port from file name to migrate")
	require.Error(t, compatErr)
	assert.Equal(t, endpoint.Port, result.Port)
}

func TestIsLocalDaemonActive_LegacyDeadPIDStateFileRemoved(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	pid := clitest.DeadPID(t)
	path := runtimetest.WriteLegacyRuntimeState(t, dir, runtimestate.LegacyStateFile{PID: pid})

	assert.False(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
	clitest.AssertPathRemoved(t, path, "dead legacy state file not removed")
	assertRuntimeRecordRemoved(t, dir, pid,
		"dead legacy state should not become a kit runtime record")
}

func TestIsLocalDaemonActive_UnprobeableLegacyStateFileDoesNotSuppressWrites(
	t *testing.T,
) {
	dir := runtimetest.RuntimeTestDir(t)
	path := runtimetest.WriteLegacyRuntimeState(t, dir, runtimestate.LegacyStateFile{
		PID:  os.Getpid(),
		Host: "127.0.0.1",
		Port: 59999,
	})

	assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dir), "unprobeable legacy state must not migrate")
	assert.False(t, runtimestate.IsDaemonActive(t.Context(), dir))
	assert.False(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
	assert.FileExists(t, path, "unprobeable live legacy state should be left intact")
	assertRuntimeRecordRemoved(t, dir, os.Getpid(),
		"unprobeable legacy state should not become a kit runtime record")
}

func writeStartupStateForTest(
	t *testing.T, dir string, pid int, createTime string, updatedAt time.Time,
) {
	t.Helper()
	state := runtimestate.StartupState{
		PID:        pid,
		Phase:      "initial sync",
		StartedAt:  updatedAt,
		UpdatedAt:  updatedAt,
		CreateTime: createTime,
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), data, 0o600))
}

func wellPastStartupGrace() time.Time {
	return time.Now().Add(-runtimestate.OrphanedStartupStateGracePeriod - time.Second)
}

// Inject only the initial error; recovery must acquire the real kit lock.
func errorThenRecoverableTryLock(t *testing.T, dir string) func(daemon.RuntimeStore, context.Context) (func(), bool, error) {
	t.Helper()
	calls := 0
	return func(store daemon.RuntimeStore, ctx context.Context) (func(), bool, error) {
		require.Equal(t, config.RuntimeDir(dir), store.Dir)
		calls++
		if calls == 1 {
			return nil, false, errors.New("simulated lock probe failure")
		}
		release, acquired, err := store.TryAcquireStartLock(ctx)
		if err != nil || !acquired {
			return release, acquired, err
		}
		return func() {
			defer release()
			assert.NoFileExists(t, runtimestate.StartupStatePath(dir), "cleanup must precede release")
		}, true, nil
	}
}

func TestIsDaemonStarting_ProbeErrorWithDeadOwnerPastGracePeriodSelfHeals(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	writeStartupStateForTest(t, dir, clitest.DeadPID(t), "", wellPastStartupGrace())

	oldTryLock := runtimestate.TryAcquireStartLock
	runtimestate.TryAcquireStartLock = errorThenRecoverableTryLock(t, dir)
	t.Cleanup(func() { runtimestate.TryAcquireStartLock = oldTryLock })

	assert.False(t, runtimestate.HasStartupLock(t.Context(), dir),
		"a lock probe error must self-heal a confirmably dead owner once the grace period passes and the lock is verified free")
	clitest.AssertPathRemoved(t, runtimestate.StartupStatePath(dir), "orphaned startup-state.json not removed")
}

func TestIsDaemonStarting_OrphanedSnapshotButLockStillUnrecoverableStaysBlocked(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	// The snapshot looks orphaned (dead pid, past the grace period), but the
	// underlying lock genuinely still can't be acquired -- proof the probe
	// error case can't be told apart from a live holder by the snapshot
	// alone. Must fail closed rather than trust the snapshot.
	writeStartupStateForTest(t, dir, clitest.DeadPID(t), "", wellPastStartupGrace())

	oldTryLock := runtimestate.TryAcquireStartLock
	runtimestate.TryAcquireStartLock = func(daemon.RuntimeStore, context.Context) (func(), bool, error) {
		return nil, false, errors.New("simulated lock probe failure")
	}
	t.Cleanup(func() { runtimestate.TryAcquireStartLock = oldTryLock })

	assert.True(t, runtimestate.HasStartupLock(t.Context(), dir),
		"an orphaned-looking snapshot must not be trusted when the lock itself can't be verified free")
	assert.FileExists(t, runtimestate.StartupStatePath(dir),
		"startup-state.json must not be removed without verifying the lock is actually free")
}

func TestIsDaemonStarting_ProbeErrorWithDeadOwnerWithinGracePeriodStaysBlocked(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	// A dead pid alone is not enough within the grace period: a lock probe
	// can error for a live holder too (e.g. a transient sharing violation),
	// and that holder may not have published its own snapshot yet, so the
	// on-disk snapshot can still be a previous, now-dead holder's leftover.
	// Self-healing here would let a second process start concurrently with
	// a genuinely in-progress one.
	writeStartupStateForTest(t, dir, clitest.DeadPID(t), "", time.Now())

	oldTryLock := runtimestate.TryAcquireStartLock
	runtimestate.TryAcquireStartLock = func(daemon.RuntimeStore, context.Context) (func(), bool, error) {
		return nil, false, errors.New("simulated lock probe failure")
	}
	t.Cleanup(func() { runtimestate.TryAcquireStartLock = oldTryLock })

	assert.True(t, runtimestate.HasStartupLock(t.Context(), dir),
		"a fresh snapshot must stay blocked even with a dead recorded pid")
	assert.FileExists(t, runtimestate.StartupStatePath(dir))
}

func TestIsDaemonStarting_ProbeErrorWithRecycledPIDPastGracePeriodSelfHeals(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	// A wrong-but-parseable create time simulates the recorded pid having
	// been recycled by a different, unrelated process since the snapshot
	// was written.
	writeStartupStateForTest(
		t, dir, os.Getpid(), strconv.FormatInt(createTime+1, 10), wellPastStartupGrace(),
	)

	oldTryLock := runtimestate.TryAcquireStartLock
	runtimestate.TryAcquireStartLock = errorThenRecoverableTryLock(t, dir)
	t.Cleanup(func() { runtimestate.TryAcquireStartLock = oldTryLock })

	assert.False(t, runtimestate.HasStartupLock(t.Context(), dir),
		"a lock probe error must self-heal a recycled pid once the grace period passes and the lock is verified free")
	clitest.AssertPathRemoved(t, runtimestate.StartupStatePath(dir), "orphaned startup-state.json not removed")
}

func TestIsDaemonStarting_ProbeErrorWithUnverifiableCreateTimeStaysBlocked(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	// A live pid whose recorded create time can't be parsed/compared is an
	// unknown state, not a confirmed mismatch: it must not self-heal a
	// possibly-genuine in-progress startup, even once stale.
	writeStartupStateForTest(t, dir, os.Getpid(), "not-a-number", wellPastStartupGrace())

	oldTryLock := runtimestate.TryAcquireStartLock
	runtimestate.TryAcquireStartLock = func(daemon.RuntimeStore, context.Context) (func(), bool, error) {
		return nil, false, errors.New("simulated lock probe failure")
	}
	t.Cleanup(func() { runtimestate.TryAcquireStartLock = oldTryLock })

	assert.True(t, runtimestate.HasStartupLock(t.Context(), dir),
		"an unverifiable create-time state must fail closed, not self-heal")
	assert.FileExists(t, runtimestate.StartupStatePath(dir))
}

func TestIsDaemonStarting_CleanlyHeldLockStaysBlockedEvenWithStaleSnapshot(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	// The lock is cleanly, unambiguously held by someone right now, but the
	// on-disk snapshot still names a dead pid: the window between a fresh
	// holder acquiring the lock and publishing its first snapshot. The lock
	// itself is authoritative here and must not be second-guessed by a
	// snapshot that simply hasn't caught up yet.
	writeStartupStateForTest(t, dir, clitest.DeadPID(t), "", wellPastStartupGrace())

	release, acquired, err := runtimestate.RuntimeStore(dir).TryAcquireStartLock(t.Context())
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(release)

	assert.True(t, runtimestate.HasStartupLock(t.Context(), dir),
		"a cleanly-held lock must stay blocked regardless of a stale snapshot")
	assert.FileExists(t, runtimestate.StartupStatePath(dir))
	assert.True(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir), "a kit holder is not our startup marker")
	owned, acquired := runtimestate.TryMarkDaemonStarting(t.Context(), dir)
	assert.False(t, owned)
	assert.False(t, acquired)
}

func TestIsDaemonStarting_LiveOwnerStaysBlocked(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	writeStartupStateForTest(t, dir, os.Getpid(), "", wellPastStartupGrace())

	oldTryLock := runtimestate.TryAcquireStartLock
	runtimestate.TryAcquireStartLock = func(daemon.RuntimeStore, context.Context) (func(), bool, error) {
		return nil, false, errors.New("simulated lock probe failure")
	}
	t.Cleanup(func() { runtimestate.TryAcquireStartLock = oldTryLock })

	assert.True(t, runtimestate.HasStartupLock(t.Context(), dir),
		"a startup lock whose recorded owner is alive (no create time to cross-check) must stay blocked")
	assert.FileExists(t, runtimestate.StartupStatePath(dir))
}

func TestIsDaemonStarting_LegacyStartupLock(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, fmt.Sprintf("%s%d", runtimestate.LegacyStartupLockPrefix, os.Getpid())),
		[]byte(strconv.Itoa(os.Getpid())),
		0o644,
	))

	assert.True(t, runtimestate.IsDaemonStarting(t.Context(), dir))
	assert.True(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
}

func TestReadOnlyStartupProbe(t *testing.T) {
	t.Run("unknown lock", func(t *testing.T) {
		assert.True(t, runtimestate.IsExternalDaemonStartingReadOnly(t.Context(), "relative"))
	})
	t.Run("no lock", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		assert.False(t, runtimestate.IsExternalDaemonStartingReadOnly(t.Context(), dir))
		_, err := os.Stat(filepath.Join(config.RuntimeDir(dir), "daemon.lock"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("legacy markers", func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		stale := filepath.Join(dir, runtimestate.LegacyStartupLockPrefix+"0-stale")
		require.NoError(t, os.WriteFile(stale, []byte(strconv.Itoa(clitest.DeadPID(t))), 0o600))
		assert.False(t, runtimestate.IsExternalDaemonStartingReadOnly(t.Context(), dir))
		assert.FileExists(t, stale)
		live := filepath.Join(dir, fmt.Sprintf("%s%d", runtimestate.LegacyStartupLockPrefix, os.Getpid()))
		require.NoError(t, os.WriteFile(live, []byte(strconv.Itoa(os.Getpid())), 0o600))
		assert.True(t, runtimestate.IsExternalDaemonStartingReadOnly(t.Context(), dir))
		assert.FileExists(t, live)
		assert.FileExists(t, stale)
	})
}

func TestLiveWritableRuntimeWithMismatchedCreateTimeIsRemoved(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	liveCreateTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	if !ok {
		t.Skip("process create time is unavailable on this platform")
	}
	_, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
		"127.0.0.1", 9,
		clitest.WithRuntimeMetadata(
			runtimestate.RuntimeCreateTime, strconv.FormatInt(liveCreateTime+1, 10),
		),
	))
	require.NoError(t, err)

	assert.False(t, runtimestate.HasLiveWritableDaemonRuntime(t.Context(), dir))
	assert.False(t, runtimestate.IsLocalDaemonActive(t.Context(), dir))
	assertRuntimeRecordRemoved(t, dir, os.Getpid(),
		"mismatched create-time runtime record should be removed")
}

func TestCompareProcessCreateTime(t *testing.T) {
	tests := []struct {
		name     string
		recorded string
		live     int64
		liveOK   bool
		want     runtimestate.ProcessCreateTimeState
	}{
		{name: "exact match", recorded: "1234", live: 1234, liveOK: true, want: runtimestate.ProcessCreateTimeMatch},
		{name: "proven mismatch", recorded: "1234", live: 1235, liveOK: true, want: runtimestate.ProcessCreateTimeMismatch},
		{name: "missing recorded value", recorded: "", live: 1234, liveOK: true, want: runtimestate.ProcessCreateTimeUnknown},
		{name: "malformed recorded value", recorded: "not-a-time", live: 1234, liveOK: true, want: runtimestate.ProcessCreateTimeUnknown},
		{name: "zero recorded value", recorded: "0", live: 1234, liveOK: true, want: runtimestate.ProcessCreateTimeUnknown},
		{name: "negative recorded value", recorded: "-1", live: 1234, liveOK: true, want: runtimestate.ProcessCreateTimeUnknown},
		{name: "live lookup unavailable", recorded: "1234", live: 0, liveOK: false, want: runtimestate.ProcessCreateTimeUnknown},
		{name: "nonpositive live value", recorded: "1234", live: 0, liveOK: true, want: runtimestate.ProcessCreateTimeUnknown},
		{name: "negative live value", recorded: "1234", live: -1, liveOK: true, want: runtimestate.ProcessCreateTimeUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, runtimestate.CompareProcessCreateTime(
				tt.recorded, tt.live, tt.liveOK,
			))
		})
	}
}

func TestWritableDaemonRecordsFiltersAndCleansRuntimeRecords(t *testing.T) {
	liveCreateTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	if !ok {
		t.Skip("process create time is unavailable on this platform")
	}

	tests := []struct {
		name        string
		options     []clitest.RuntimeRecordOption
		wantRecords int
		wantFile    bool
	}{
		{
			name:        "matching writable record",
			options:     []clitest.RuntimeRecordOption{clitest.WithRuntimeMetadata(runtimestate.RuntimeCreateTime, strconv.FormatInt(liveCreateTime, 10))},
			wantRecords: 1,
			wantFile:    true,
		},
		{
			name:        "missing create time is preserved as unknown",
			wantRecords: 1,
			wantFile:    true,
		},
		{
			name:        "malformed create time is preserved as unknown",
			options:     []clitest.RuntimeRecordOption{clitest.WithRuntimeMetadata(runtimestate.RuntimeCreateTime, "not-a-time")},
			wantRecords: 1,
			wantFile:    true,
		},
		{
			name:        "zero create time is preserved as unknown",
			options:     []clitest.RuntimeRecordOption{clitest.WithRuntimeMetadata(runtimestate.RuntimeCreateTime, "0")},
			wantRecords: 1,
			wantFile:    true,
		},
		{
			name:        "negative create time is preserved as unknown",
			options:     []clitest.RuntimeRecordOption{clitest.WithRuntimeMetadata(runtimestate.RuntimeCreateTime, "-1")},
			wantRecords: 1,
			wantFile:    true,
		},
		{
			name:        "proven mismatch is removed",
			options:     []clitest.RuntimeRecordOption{clitest.WithRuntimeMetadata(runtimestate.RuntimeCreateTime, strconv.FormatInt(liveCreateTime+1, 10))},
			wantRecords: 0,
			wantFile:    false,
		},
		{
			name:        "read only record is ignored but preserved",
			options:     []clitest.RuntimeRecordOption{runtimetest.WithRuntimeReadOnly(true)},
			wantRecords: 0,
			wantFile:    true,
		},
		{
			name:        "another service is ignored but preserved",
			options:     []clitest.RuntimeRecordOption{func(rec *daemon.RuntimeRecord) { rec.Service = "other" }},
			wantRecords: 0,
			wantFile:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			path, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
				"127.0.0.1", 9, tt.options...,
			))
			require.NoError(t, err)

			records, err := runtimestate.WritableDaemonRecords(t.Context(), dir, "")
			require.NoError(t, err)
			require.Len(t, records, tt.wantRecords)
			if tt.wantRecords > 0 {
				assert.Equal(t, os.Getpid(), records[0].PID)
				assert.Equal(t, path, records[0].SourcePath)
			}
			if tt.wantFile {
				assert.FileExists(t, path)
			} else {
				clitest.AssertPathRemoved(t, path)
			}
		})
	}
}

func TestWritableDaemonRecordsCleansDeadRecord(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	pid := clitest.DeadPID(t)
	path, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
		"127.0.0.1", 9, clitest.WithRuntimePID(pid),
	))
	require.NoError(t, err)

	records, err := runtimestate.WritableDaemonRecords(t.Context(), dir, "")
	require.NoError(t, err)
	assert.Empty(t, records)
	clitest.AssertPathRemoved(t, path, "dead runtime record should be cleaned up")
}

func TestWritableDaemonRecordsReturnsEveryLiveWritableRecord(t *testing.T) {
	clitest.RequirePOSIXSignals(t, "requires a long-lived child process")
	dir := runtimetest.RuntimeTestDir(t)
	pids := []int{os.Getpid(), clitest.StartSleepProcess(t)}
	wantPaths := make(map[int]string, len(pids))
	for i, pid := range pids {
		path, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
			"127.0.0.1", 10+i, clitest.WithRuntimePID(pid),
		))
		require.NoError(t, err)
		wantPaths[pid] = path
	}

	records, err := runtimestate.WritableDaemonRecords(t.Context(), dir, "")
	require.NoError(t, err)
	require.Len(t, records, len(pids))
	for _, rec := range records {
		assert.Equal(t, wantPaths[rec.PID], rec.SourcePath)
		delete(wantPaths, rec.PID)
	}
	assert.Empty(t, wantPaths, "all live writable records should be returned")
}

func TestWritableDaemonRecordsMigratesLegacyRuntime(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	endpoint, legacyPath := writeProbeableLegacyRuntime(t, dir, runtimestate.LegacyStateFile{})

	records, err := runtimestate.WritableDaemonRecords(t.Context(), dir, "")
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, endpoint.Port, runtimestate.DaemonRuntimeFromRecord(records[0]).Port)
	assert.Equal(t, runtimetest.RuntimePath(dir, os.Getpid()), records[0].SourcePath)
	clitest.AssertPathRemoved(t, legacyPath, "migrated legacy record should be removed")
}

func TestWritableDaemonRecordsReportsMismatchedRecordRemovalFailure(
	t *testing.T,
) {
	clitest.RequirePOSIXSignals(t, "directory removal permissions require POSIX semantics")
	dir := runtimetest.RuntimeTestDir(t)
	liveCreateTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	path, err := runtimetest.WriteRuntimeRecord(dir, runtimetest.DaemonRuntimeRecord(
		"127.0.0.1", 9,
		clitest.WithRuntimeMetadata(
			runtimestate.RuntimeCreateTime, strconv.FormatInt(liveCreateTime+1, 10),
		),
	))
	require.NoError(t, err)
	stored, err := runtimestate.RuntimeStore(dir).List()
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	records, err := runtimestate.WritableDaemonRecordsFromStore(
		staticRuntimeRecordStore{records: stored},
	)
	assert.Nil(t, records)
	require.Error(t, err)
	require.ErrorContains(t, err, "remove mismatched daemon runtime record")
	require.ErrorContains(t, err, path)
	assert.FileExists(t, path, "failed cleanup must leave the record recoverable")
}

type staticRuntimeRecordStore struct {
	records []daemon.RuntimeRecord
}

func (staticRuntimeRecordStore) CleanupDead() (int, error) {
	return 0, nil
}

func (s staticRuntimeRecordStore) List() ([]daemon.RuntimeRecord, error) {
	return s.records, nil
}

type cleanupFailingRuntimeRecordStore struct {
	err error
}

func (s cleanupFailingRuntimeRecordStore) CleanupDead() (int, error) {
	return 0, s.err
}

func (cleanupFailingRuntimeRecordStore) List() ([]daemon.RuntimeRecord, error) {
	return nil, nil
}

type listFailingRuntimeRecordStore struct {
	err error
}

func (listFailingRuntimeRecordStore) CleanupDead() (int, error) {
	return 0, nil
}

func (s listFailingRuntimeRecordStore) List() ([]daemon.RuntimeRecord, error) {
	return nil, s.err
}

func TestWritableDaemonRecordsSurfacesRuntimeStoreErrors(t *testing.T) {
	tests := []struct {
		name  string
		store runtimestate.DaemonRuntimeRecordStore
		want  string
	}{
		{
			name:  "cleanup failure",
			store: cleanupFailingRuntimeRecordStore{err: errors.New("cleanup failed")},
			want:  "cleanup failed",
		},
		{
			name:  "list failure",
			store: listFailingRuntimeRecordStore{err: errors.New("list failed")},
			want:  "list failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			records, err := runtimestate.WritableDaemonRecordsFromStore(tt.store)
			assert.Nil(t, records)
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestStartLock_OwnProcess(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)

	require.False(t, runtimestate.HasStartupLock(t.Context(), dir), "expected false before lock written")

	runtimestate.MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	require.True(t, runtimestate.HasStartupLock(t.Context(), dir), "expected true after lock written")
	assert.False(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir))
	release, acquired, err := runtimestate.RuntimeStore(dir).TryAcquireStartLock(t.Context())
	if acquired {
		release()
	}
	require.NoError(t, err)
	assert.False(t, acquired, "our marker must exclude kit startup callers")

	runtimestate.UnmarkDaemonStarting(dir)
	require.False(t, runtimestate.HasStartupLock(t.Context(), dir), "expected false after start lock released")
	release, acquired, err = runtimestate.RuntimeStore(dir).TryAcquireStartLock(t.Context())
	require.NoError(t, err)
	require.True(t, acquired, "unmark and probes must release kit ownership")
	release()
}

func TestWaitForDaemonStartup_AlreadyRunning(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimetest.WriteLiveRuntime(t, dir, false, clitest.WithRuntimeVersion("1.0.0"))

	assert.True(t, runtimestate.WaitForDaemonStartupContext(t.Context(), dir, time.Second),
		"expected true, server is running")
}

func TestWaitForDaemonStartup_LockClearsNoServer(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)

	assert.False(t, runtimestate.WaitForDaemonStartupContext(t.Context(), dir, time.Second),
		"expected false, no start lock and no server")
}

func TestProbeHostForDial(t *testing.T) {
	t.Parallel()
	tests := []struct {
		host string
		want string
	}{
		{"", "127.0.0.1"},
		{"0.0.0.0", "127.0.0.1"},
		{"::", "::1"},
		{"127.0.0.1", "127.0.0.1"},
		{"192.168.1.100", "192.168.1.100"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, runtimestate.ProbeHostForDial(tt.host),
			"probeHostForDial(%q)", tt.host)
	}
}

func TestDaemonRuntime_ReadOnlyPersisted(t *testing.T) {
	t.Parallel()
	dir := runtimetest.RuntimeTestDir(t)
	host, port := runtimetest.PingServer(t)

	path, err := runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(&runtimestate.DaemonLifetime{Persistent: true}, dir, host, port, "test", "", true, false, false, nil)
	require.NoError(t, err)

	rec := clitest.ReadRuntimeRecord(t, path)
	assert.NotContains(t, rec.Metadata, runtimestate.RuntimePersistent)
	assert.NotContains(t, rec.Metadata, runtimestate.RuntimeIdleTimeout)
	assert.Equal(t, "true", rec.Metadata[runtimestate.RuntimeReadOnly])
	assert.Equal(t, strconv.Itoa(port), rec.Metadata[runtimestate.RuntimePort])
	assert.Equal(t, "test", rec.Version)
}

func TestDaemonRuntimePublishesLifetime(t *testing.T) {
	for _, lifetime := range []runtimestate.DaemonLifetime{{IdleTimeout: 2 * time.Second}, {Persistent: true}} {
		t.Run(strconv.FormatBool(lifetime.Persistent), func(t *testing.T) {
			dir := runtimetest.RuntimeTestDir(t)
			path, err := runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(&lifetime, dir, "127.0.0.1", 8080, "test", "", false, false, false, nil)
			require.NoError(t, err)
			rt := runtimestate.DaemonRuntimeFromRecord(clitest.ReadRuntimeRecord(t, path))
			assert.Equal(t, lifetime.Persistent, rt.Persistent)
			require.NotNil(t, rt.IdleTimeout)
			assert.Equal(t, lifetime.IdleTimeout, *rt.IdleTimeout)
		})
	}
}

func TestFailedFallbackPromotionPreservesAutomaticLifetime(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	runtimestate.MarkDaemonStarting(t.Context(), dir)
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	writer := runtimestate.NewStartupStateWriter(dir, time.Now)
	writer.State.IdleTimeout = "2s"
	writer.SetPhase("starting HTTP server")
	host, port := runtimetest.PingServer(t)
	path, err := runtimestate.RuntimeStore(dir).Path(os.Getpid())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(path, 0o700))
	_, err = runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(nil, dir, host, port, "test", "", false, false, false, nil)
	require.Error(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(dir, runtimestate.StartupStateFileName+".tmp"), 0o700))
	require.Error(t, runtimestate.PublishPersistentDaemon(dir))
	rt := runtimestate.FindWritableDaemonRuntime(t.Context(), dir)
	require.NotNil(t, rt)
	assert.False(t, rt.Persistent)
	require.NotNil(t, rt.IdleTimeout)
	assert.Equal(t, 2*time.Second, *rt.IdleTimeout)
}

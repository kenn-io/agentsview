// Package runtimetest holds test fixtures for a running daemon: runtime records,
// startup state, held locks and servers that answer the daemon probe.
package runtimetest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/daemon"
)

func WriteUnjudgedOwnerLockedRecord(
	t *testing.T,
	dir string,
	pid int,
	opts ...clitest.RuntimeRecordOption,
) (daemon.RuntimeRecord, string) {
	t.Helper()
	allOpts := append([]clitest.RuntimeRecordOption{
		clitest.WithRuntimePID(pid),
		clitest.WithRuntimeMetadata(runtimestate.RuntimeOwnerLock, "true"),
	}, opts...)
	rec := DaemonRuntimeRecord("127.0.0.1", 1, allOpts...)
	// Unjudged process identity mirrors a same-boot foreign Linux PID namespace
	// when the caller is also in a nested namespace (container restart).
	rec.ProcessIdentityV2 = "future-v1:unavailable"
	path := WriteRuntimeRecordFixture(t, dir, rec)
	rec.SourcePath = path
	return rec, path
}

func SetStartProbeTick(t *testing.T, tick time.Duration) {
	t.Helper()
	require.Positive(t, tick)
	old := time.Duration(atomic.SwapInt64(&runtimestate.StartProbeTickNanos, int64(tick)))
	t.Cleanup(func() {
		atomic.StoreInt64(&runtimestate.StartProbeTickNanos, int64(old))
	})
}

// LengthenRuntimeProbe makes each runtime ping wait an hour, so only
// the caller's context can end a ping to a stalled daemon.
func LengthenRuntimeProbe(t *testing.T) {
	t.Helper()
	old := atomic.SwapInt64(&runtimestate.RuntimeProbeNanos, int64(time.Hour))
	t.Cleanup(func() { atomic.StoreInt64(&runtimestate.RuntimeProbeNanos, old) })
}

// OnlyLiveRuntimeRecord asserts exactly one live runtime record exists in dir
// and returns it.
func OnlyLiveRuntimeRecord(t *testing.T, dir string) daemon.RuntimeRecord {
	t.Helper()
	records := runtimestate.LiveDaemonRecords(t.Context(), dir)
	require.Len(t, records, 1)
	return records[0]
}

func WriteRuntimeRecord(
	dataDir string, rec daemon.RuntimeRecord,
) (string, error) {
	if rec.Service == "" {
		rec.Service = runtimestate.DaemonService
	}
	if rec.Metadata == nil {
		rec.Metadata = map[string]string{}
	}
	return runtimestate.RuntimeStore(dataDir).Write(rec)
}

// WriteRuntimeRecordFixture writes rec to dir, failing the test on error and
// registering cleanup that removes the runtime record.
func WriteRuntimeRecordFixture(
	t *testing.T, dir string, rec daemon.RuntimeRecord,
) string {
	t.Helper()
	path, err := WriteRuntimeRecord(dir, rec)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dir) })
	return path
}

func WithRuntimeAPIVersion(v int) clitest.RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) {
		rec.Metadata[runtimestate.RuntimeAPIVersion] = strconv.Itoa(v)
	}
}

func WithRuntimeNoSync(noSync bool) clitest.RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) {
		rec.Metadata[runtimestate.RuntimeNoSync] = strconv.FormatBool(noSync)
	}
}

func WithRuntimeReadOnly(readOnly bool) clitest.RuntimeRecordOption {
	return func(rec *daemon.RuntimeRecord) {
		rec.Metadata[runtimestate.RuntimeReadOnly] = strconv.FormatBool(readOnly)
	}
}

// DaemonRuntimeRecord builds a runtime record for the given address with the
// metadata fields the daemon writes. It defaults to a live, current-API,
// writable record; options override individual fields.
func DaemonRuntimeRecord(
	host string, port int, opts ...clitest.RuntimeRecordOption,
) daemon.RuntimeRecord {
	rec := daemon.RuntimeRecord{
		PID:       os.Getpid(),
		Network:   daemon.NetworkTCP,
		Address:   net.JoinHostPort(host, strconv.Itoa(port)),
		Service:   runtimestate.DaemonService,
		Version:   "test",
		StartedAt: time.Now(),
		Metadata: map[string]string{
			runtimestate.RuntimeHost:        host,
			runtimestate.RuntimePort:        strconv.Itoa(port),
			runtimestate.RuntimeReadOnly:    "false",
			runtimestate.RuntimeAPIVersion:  strconv.Itoa(runtimestate.DaemonAPIVersion),
			runtimestate.RuntimeDataVersion: strconv.Itoa(db.CurrentDataVersion()),
		},
	}
	for _, opt := range opts {
		opt(&rec)
	}
	return rec
}

func RuntimeRecordForEndpoint(
	endpoint clitest.DaemonEndpoint, opts ...clitest.RuntimeRecordOption,
) daemon.RuntimeRecord {
	return DaemonRuntimeRecord(endpoint.Host, endpoint.Port, opts...)
}

func RuntimePath(dataDir string, pid int) string {
	path, err := runtimestate.RuntimeStore(dataDir).Path(pid)
	if err != nil {
		return filepath.Join(dataDir, fmt.Sprintf("daemon.%d.json", pid))
	}
	return path
}

func RuntimeTestDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "runtime")
	_, err := runtimestate.RuntimeStore(dir).LockPath()
	require.NoError(t, err)
	return dir
}

func HoldExternalDaemonStartLock(t *testing.T, dataDir string) func() {
	t.Helper()
	lockPath, err := runtimestate.RuntimeStore(dataDir).LockPath()
	require.NoError(t, err)
	stdin := clitest.StartExternalDaemonStartLockHelper(t, lockPath)

	var once sync.Once
	unlock := func() {
		once.Do(func() {
			_ = stdin.Close()
			require.Eventually(t, func() bool {
				return !runtimestate.IsExternalDaemonStarting(context.WithoutCancel(t.Context()), dataDir)
			}, 5*time.Second, 10*time.Millisecond,
				"external daemon start lock should be released")
		})
	}
	t.Cleanup(unlock)
	return unlock
}

func NewPingDaemon(t *testing.T) clitest.DaemonEndpoint {
	t.Helper()
	ts := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: runtimestate.DaemonService,
		Version: "test",
	}))
	t.Cleanup(ts.Close)
	return clitest.ServerEndpoint(t, ts)
}

func NewPingDaemonWithProbeSignal(t *testing.T) (clitest.DaemonEndpoint, <-chan struct{}) {
	t.Helper()
	pinged := make(chan struct{})
	var pingedOnce sync.Once
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: runtimestate.DaemonService,
		Version: "test",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pingedOnce.Do(func() { close(pinged) })
		ping.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return clitest.ServerEndpoint(t, ts), pinged
}

func PingServer(t *testing.T) (host string, port int) {
	t.Helper()
	endpoint := NewPingDaemon(t)
	return endpoint.Host, endpoint.Port
}

func WriteStartupFallbackFixture(
	t *testing.T, dir, host string, port, pid int, createTime string,
) {
	t.Helper()
	require.NoError(t, runtimestate.MarkDaemonStarting(t.Context(), dir))
	t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })
	WriteStartupFallbackState(t, dir, host, port, pid, createTime)
}

// WriteStartupFallbackState publishes discovery metadata without taking the
// start lock, so fixtures with an external lock owner can publish its state.
func WriteStartupFallbackState(
	t *testing.T, dir, host string, port, pid int, createTime string,
) {
	t.Helper()
	state := runtimestate.StartupState{
		PID:          pid,
		StartedAt:    time.Now().Add(-time.Minute),
		Phase:        "starting HTTP server",
		Host:         host,
		Port:         port,
		RuntimeError: "permission denied writing runtime record",
		CreateTime:   createTime,
		APIVersion:   runtimestate.DaemonAPIVersion,
		DataVersion:  db.CurrentDataVersion(),
		UpdatedAt:    time.Now(),
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(runtimestate.StartupStatePath(dir), data, 0o600))
}

func NewAuthenticatedPingDaemon(t *testing.T, token string) clitest.DaemonEndpoint {
	t.Helper()
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: runtimestate.DaemonService,
		Version: "test",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ping.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return clitest.ServerEndpoint(t, ts)
}

func AuthenticatedPingServer(
	t *testing.T, token string,
) (host string, port int) {
	t.Helper()
	endpoint := NewAuthenticatedPingDaemon(t, token)
	return endpoint.Host, endpoint.Port
}

func WriteLiveRuntime(
	t *testing.T,
	dir string,
	readOnly bool,
	opts ...clitest.RuntimeRecordOption,
) (clitest.DaemonEndpoint, string) {
	t.Helper()
	endpoint := NewPingDaemon(t)
	allOpts := append([]clitest.RuntimeRecordOption{WithRuntimeReadOnly(readOnly)}, opts...)
	path := WriteRuntimeRecordFixture(
		t, dir, RuntimeRecordForEndpoint(endpoint, allOpts...),
	)
	return endpoint, path
}

func WriteLegacyRuntimeState(
	t *testing.T,
	dataDir string,
	state runtimestate.LegacyStateFile,
) string {
	t.Helper()
	if state.Port <= 0 {
		state.Port = 59999
	}
	path := filepath.Join(dataDir, fmt.Sprintf("server.%d.json", state.Port))
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
	return path
}

func WritableRecord(pid int, path string) daemon.RuntimeRecord {
	return daemon.RuntimeRecord{
		PID: pid, Service: runtimestate.DaemonService, Version: "1.2.3",
		Network: daemon.NetworkTCP, Address: fmt.Sprintf("127.0.0.1:%d", 8000+pid),
		SourcePath: path,
		StartedAt:  time.Unix(100, 0),
		Metadata: map[string]string{
			runtimestate.RuntimeHost: "127.0.0.1", runtimestate.RuntimePort: strconv.Itoa(8000 + pid),
			runtimestate.RuntimeAPIVersion:  strconv.Itoa(runtimestate.DaemonAPIVersion),
			runtimestate.RuntimeDataVersion: strconv.Itoa(db.CurrentDataVersion()),
		},
	}
}

// StartEmbeddingsTestDaemon starts an httptest server that answers the kit
// daemon ping (so FindDaemonRuntime's probe succeeds) plus the given
// embeddings endpoint handlers, writes a live writable runtime record for
// it into dataDir (so IsLocalDaemonActive reports true), and registers
// cleanup. Handlers are keyed by "METHOD /path".
func StartEmbeddingsTestDaemon(
	t *testing.T, dataDir string, handlers map[string]http.HandlerFunc,
) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: runtimestate.DaemonService,
		Version: "test",
	}))
	if _, ok := handlers["POST /api/v1/embeddings/switch-drain"]; !ok {
		mux.HandleFunc("POST /api/v1/embeddings/switch-drain", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: ready\ndata: true\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
	}
	for pattern, h := range handlers {
		mux.HandleFunc(pattern, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	endpoint := clitest.ServerEndpoint(t, srv)
	WriteDaemonRuntime(t, dataDir, endpoint.Host, endpoint.Port, "test", false)
}

func NewPingDaemonWithPID(t *testing.T, pid int) clitest.DaemonEndpoint {
	t.Helper()
	ts := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: runtimestate.DaemonService,
		Version: "test",
		PID:     pid,
	}))
	t.Cleanup(ts.Close)
	return clitest.ServerEndpoint(t, ts)
}

// IsolateServeTestHome points every config, data, and agent directory into a
// fresh temp dir and returns it with the data dir inside it.
func IsolateServeTestHome(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	clitest.IsolateCLISources(t, dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	t.Setenv("AGENTSVIEW_TEST_REAL_CLI", "1")
	t.Setenv("AGENTSVIEW_TEST_FIXED_PRICING", "1")
	t.Setenv(clitest.ServeDrainVar, "2s")
	SetStartProbeTick(t, 20*time.Millisecond)
	// Avoid running `gh auth token` for every settings response.
	// It can delay requests on busy Windows runners.
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "test-github-token")
	return dir, dataDir
}

func SessionUsageRuntimeServer(
	t *testing.T,
	sessionHandler http.HandlerFunc,
) *httptest.Server {
	t.Helper()
	return SessionUsageRuntimeServerWithMachines(
		t, `{"machines":[],"machine_labels":{},"machine_aliases":{}}`,
		sessionHandler,
	)
}

func SessionUsageRuntimeServerWithMachines(
	t *testing.T,
	machineResponse string,
	sessionHandler http.HandlerFunc,
	onMachineRequest ...func(),
) *httptest.Server {
	t.Helper()
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: runtimestate.DaemonService,
		Version: "test",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		if r.URL.Path == "/api/ping" {
			ping.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/sync" && r.URL.Query().Get("startup_only") == "true" {
			clitest.WriteJSONResponse(w, `{}`)
			return
		}
		if r.URL.Path == "/api/v1/machines" {
			if len(onMachineRequest) > 0 {
				onMachineRequest[0]()
			}
			clitest.WriteJSONResponse(w, machineResponse)
			return
		}
		sessionHandler(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func DaemonRuntimeFromTestURL(t *testing.T, rawURL string) *runtimestate.DaemonRuntime {
	t.Helper()

	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	return &runtimestate.DaemonRuntime{Host: host, Port: port}
}

// DaemonRouteTestServer starts an httptest server that answers daemon ping
// probes and dispatches the given routes by exact path.
func DaemonRouteTestServer(
	t *testing.T,
	routes map[string]http.HandlerFunc,
) *httptest.Server {
	t.Helper()
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: runtimestate.DaemonService,
		Version: "test",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		if r.URL.Path == "/api/ping" {
			ping.ServeHTTP(w, r)
			return
		}
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func RegisterSyncRouteTestRuntime(
	t *testing.T,
	dataDir string,
	rawURL string,
) {
	t.Helper()
	RegisterTestRuntime(t, dataDir, rawURL, false)
}

func RegisterTestRuntime(
	t *testing.T,
	dataDir string,
	rawURL string,
	readOnly bool,
) {
	t.Helper()

	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	_, err = runtimestate.WriteDaemonRuntime(dataDir, host, port, "test", readOnly)
	require.NoError(t, err)
}

// WriteDaemonRuntime writes a runtime record for dir and
// registers its removal, centralizing the WriteDaemonRuntime plus
// RemoveDaemonRuntime cleanup pairing the transport tests repeat.
func WriteDaemonRuntime(
	t *testing.T, dir, host string, port int, daemonVersion string, readOnly bool,
) {
	t.Helper()
	_, err := runtimestate.WriteDaemonRuntime(dir, host, port, daemonVersion, readOnly)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dir) })
}

// WriteUnreachableDaemonRuntime holds a loopback port and closes every
// accepted connection so daemon probes fail without releasing the port for
// an unrelated parallel test to claim. The runtime record looks owned (live
// PID) but no daemon can be reached. Returns the unprobeable port.
func WriteUnreachableDaemonRuntime(t *testing.T, dir string, readOnly bool) int {
	t.Helper()
	ln, port := clitest.FreeTCPListener(t)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	WriteDaemonRuntime(t, dir, "127.0.0.1", port, "test", readOnly)
	return port
}

// IncompatibleRuntimeRecord builds a writable runtime record whose API
// version metadata is "0", which the compatibility check rejects. It
// models a daemon from an older release that still owns the archive.
func IncompatibleRuntimeRecord(
	host string, port int, daemonVersion string, noSync bool,
) daemon.RuntimeRecord {
	meta := map[string]string{
		runtimestate.RuntimeHost:        host,
		runtimestate.RuntimePort:        strconv.Itoa(port),
		runtimestate.RuntimeReadOnly:    "false",
		runtimestate.RuntimeAPIVersion:  "0",
		runtimestate.RuntimeDataVersion: strconv.Itoa(db.CurrentDataVersion()),
	}
	if noSync {
		meta[runtimestate.RuntimeNoSync] = "true"
	}
	return daemon.RuntimeRecord{
		PID:       os.Getpid(),
		Network:   daemon.NetworkTCP,
		Address:   net.JoinHostPort(host, strconv.Itoa(port)),
		Service:   runtimestate.DaemonService,
		Version:   daemonVersion,
		StartedAt: time.Now(),
		Metadata:  meta,
	}
}

// WriteIncompatibleDaemonRuntime writes an IncompatibleRuntimeRecord for
// dir and registers its removal.
func WriteIncompatibleDaemonRuntime(
	t *testing.T, dir, host string, port int, daemonVersion string, noSync bool,
) {
	t.Helper()
	_, err := WriteRuntimeRecord(
		dir, IncompatibleRuntimeRecord(host, port, daemonVersion, noSync),
	)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dir) })
}

// WriteNewerDataVersionDaemonRuntime writes a runtime record for a daemon
// that matches this client's API version but was already upgraded to a
// newer data version than this binary knows about, simulating a client
// (e.g. a long-running pg push --watch process) still running an older
// binary after the daemon it talks to has been restarted post-upgrade.
func WriteNewerDataVersionDaemonRuntime(
	t *testing.T, dir, host string, port int, daemonVersion string,
) {
	t.Helper()
	meta := map[string]string{
		runtimestate.RuntimeHost:        host,
		runtimestate.RuntimePort:        strconv.Itoa(port),
		runtimestate.RuntimeReadOnly:    "false",
		runtimestate.RuntimeAPIVersion:  strconv.Itoa(runtimestate.DaemonAPIVersion),
		runtimestate.RuntimeDataVersion: strconv.Itoa(db.CurrentDataVersion() + 1),
	}
	rec := daemon.RuntimeRecord{
		PID:       os.Getpid(),
		Network:   daemon.NetworkTCP,
		Address:   net.JoinHostPort(host, strconv.Itoa(port)),
		Service:   runtimestate.DaemonService,
		Version:   daemonVersion,
		StartedAt: time.Now(),
		Metadata:  meta,
	}
	_, err := WriteRuntimeRecord(dir, rec)
	require.NoError(t, err)
	t.Cleanup(func() { runtimestate.RemoveDaemonRuntime(dir) })
}

// AssertWriteOwnerLockHeld verifies the write-owner flock for dataDir is held
// by probing a competing acquisition, which must fail while the lock is held.
func AssertWriteOwnerLockHeld(t *testing.T, dataDir, msg string) {
	t.Helper()
	probe, err := runtimestate.TryAcquireWriteOwnerLock(dataDir)
	if err == nil {
		require.NoError(t, probe.Close())
	}
	var held runtimestate.WriteOwnerLockHeldError
	assert.ErrorAs(t, err, &held, msg)
}

// RequireWriteOwnerLockReleased verifies the write-owner flock for dataDir is
// free by acquiring and immediately releasing a probe lock.
func RequireWriteOwnerLockReleased(t *testing.T, dataDir, msg string) {
	t.Helper()
	probe, err := runtimestate.TryAcquireWriteOwnerLock(dataDir)
	require.NoError(t, err, msg)
	require.NoError(t, probe.Close())
}

func AcquireWriteOwnerLock(
	t *testing.T,
	dataDir string,
) *runtimestate.WriteOwnerLock {
	t.Helper()
	lock, err := runtimestate.TryAcquireWriteOwnerLock(dataDir)
	require.NoError(t, err)
	return lock
}

func HoldWriteOwnerLock(
	t *testing.T,
	dataDir string,
) *runtimestate.WriteOwnerLock {
	t.Helper()
	lock := AcquireWriteOwnerLock(t, dataDir)
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	return lock
}

// WriteAuthenticatedLegacyRuntime serves pings that need token and writes a
// legacy state file for them.
func WriteAuthenticatedLegacyRuntime(
	t *testing.T,
	dataDir string,
	token string,
	state runtimestate.LegacyStateFile,
) (clitest.DaemonEndpoint, string) {
	t.Helper()
	endpoint := NewAuthenticatedPingDaemon(t, token)
	if state.PID == 0 {
		state.PID = os.Getpid()
	}
	if state.Host == "" {
		state.Host = endpoint.Host
	}
	if state.Port == 0 {
		state.Port = endpoint.Port
	}
	return endpoint, WriteLegacyRuntimeState(t, dataDir, state)
}

// HoldStartupLock holds the daemon startup lock without marking this process as
// the starting daemon, as another process does.
func HoldStartupLock(t *testing.T, dataDir string) *flock.Flock {
	t.Helper()

	lockPath, err := runtimestate.RuntimeStore(dataDir).LockPath()
	require.NoError(t, err)
	startLock := flock.New(lockPath)
	locked, err := startLock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { require.NoError(t, startLock.Unlock()) })
	return startLock
}

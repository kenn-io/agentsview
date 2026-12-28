// ABOUTME: Adapts kit daemon runtime records for agentsview CLI transport.
// ABOUTME: Keeps daemon discovery metadata close to commands that use it.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

const (
	daemonService = "agentsview"
	// Version 3 adds repair scan-completion and remaining-count certainty to
	// embeddings status; older daemons cannot represent those semantics safely.
	daemonAPIVersion       = server.APIVersion
	runtimeReadOnly        = "read_only"
	runtimeHost            = "host"
	runtimeBrowserURL      = "browser_url"
	runtimePort            = "port"
	runtimeExplicitPort    = "explicit_port"
	runtimeRequireAuth     = "require_auth"
	runtimePersistent      = "persistent"
	runtimeIdleTimeout     = "idle_timeout"
	runtimeNoSync          = "no_sync"
	runtimeAPIVersion      = "api_version"
	runtimeDataVersion     = "data_version"
	runtimeCreateTime      = "create_time"
	runtimeOwnerLock       = "owner_lock"
	runtimeCaddyPID        = "caddy_pid"
	runtimeCaddyCreateTime = "caddy_create_time"
	daemonOwnerLockFile    = "daemon.lock.owner"
	defaultStartProbeTick  = 250 * time.Millisecond
	defaultRuntimeProbe    = 500 * time.Millisecond
)

var (
	startProbeTickNanos int64 = int64(defaultStartProbeTick)
	// runtimeProbeNanos bounds one runtime ping. Tests lengthen it to show a
	// stalled daemon is abandoned at the caller's deadline, not this bound.
	runtimeProbeNanos      int64 = int64(defaultRuntimeProbe)
	tryAcquireStartLock          = daemon.RuntimeStore.TryAcquireStartLock
	runtimeProbeHTTPClient       = func(ep daemon.Endpoint, opts daemon.HTTPClientOptions) *http.Client {
		return ep.HTTPClient(opts)
	}
)

func startProbeTick() time.Duration {
	return time.Duration(atomic.LoadInt64(&startProbeTickNanos))
}

func runtimeProbeTimeout() time.Duration {
	return time.Duration(atomic.LoadInt64(&runtimeProbeNanos))
}

// DaemonRuntime is the agentsview-specific view of a kit daemon runtime record.
type DaemonRuntime struct {
	Record           daemon.RuntimeRecord
	BackfillError    string
	Host             string
	BrowserURL       string
	BasePath         string
	Port             int
	ExplicitPort     *int // Original --port value, including zero; nil if not recorded.
	ReadOnly         bool
	RequireAuth      bool
	RequireAuthKnown bool
	Persistent       bool
	IdleTimeout      *time.Duration
	NoSync           bool
	API              int
	Data             int
	RuntimeFallback  bool
	RuntimeError     string
}

// temporary reports whether the daemon exits when idle.
func (rt *DaemonRuntime) temporary() bool {
	return !rt.Persistent && rt.IdleTimeout != nil && *rt.IdleTimeout > 0
}

func (rt *DaemonRuntime) replaceableByForeground() bool {
	return !rt.Persistent && rt.IdleTimeout != nil
}

func (rt *DaemonRuntime) collectionOff() bool {
	return rt.API <= daemonAPIVersion && server.CollectionOff(rt.NoSync, rt.ReadOnly)
}

type daemonRuntimeStore struct {
	daemon.RuntimeStore
	legacyDir string
}

func runtimeStore(dataDir string) daemonRuntimeStore {
	dir := config.RuntimeDir(dataDir)
	if dir != dataDir && safefileio.ValidatePrivateDir(dataDir) != nil {
		// Kit no longer makes the data dir private on every call. Restrict it
		// only when needed so later commands leave archive metadata alone.
		_ = safefileio.EnsurePrivateDir(dataDir)
	}
	return daemonRuntimeStore{
		Dir:       dir,
		legacyDir: dataDir,
	}
}

func (s daemonRuntimeStore) List() ([]daemon.RuntimeRecord, error) {
	records, err := s.RuntimeStore.List()
	if err != nil || s.Dir == s.legacyDir {
		return records, err
	}
	// Remove this bridge once upgrades from 0.45.x and earlier are unsupported.
	legacy, err := scanDaemonRecords(s.legacyDir, s.Read)
	if err != nil {
		return nil, err
	}
	records = append(records, legacy...)
	slices.SortFunc(records, func(a, b daemon.RuntimeRecord) int {
		if order := a.StartedAt.Compare(b.StartedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.PID, b.PID)
	})
	return records, nil
}

func scanDaemonRecords(dir string, read func(string) (daemon.RuntimeRecord, error)) ([]daemon.RuntimeRecord, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read runtime dir: %w", err)
	}
	var records []daemon.RuntimeRecord
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "daemon.") || !strings.HasSuffix(name, ".json") {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "daemon."), ".json"))
		if err != nil || pid <= 0 {
			continue
		}
		path := filepath.Join(dir, name)
		rec, err := read(path)
		if err != nil || rec.PID != pid || rec.Address == "" {
			continue
		}
		records = append(records, rec)
	}
	return records, nil
}

// RuntimeStore.List and Read can repair directory permissions during an export.
func readDaemonRecordOnly(path string) (daemon.RuntimeRecord, error) {
	var rec daemon.RuntimeRecord
	file, err := safefileio.OpenCurrentUserFile(path)
	if err != nil {
		return rec, err
	}
	defer func() { _ = file.Close() }()
	err = json.UnmarshalRead(file, &rec)
	return rec, err
}

// A rebuild can keep the daemon too busy to answer a ping.
func hasCompatibleWritableDaemon(dataDir string) bool {
	records, _ := scanDaemonRecords(config.RuntimeDir(dataDir), readDaemonRecordOnly)
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) || runtimeRecordIdentityState(rec) == processCreateTimeMismatch {
			continue
		}
		rt := daemonRuntimeFromRecord(rec)
		if !rt.ReadOnly && daemonRuntimeCompatibilityError(rt) == nil {
			return true
		}
	}
	return false
}

// WriteDaemonRuntime writes a shared kit daemon runtime record for the running
// server. It returns the path written. The optional caddyPID records a managed
// Caddy child so `serve stop` can terminate it if the server is force-killed
// before it can stop Caddy itself.
func WriteDaemonRuntime(
	dataDir string, host string, port int, version string,
	readOnly bool, caddyPID ...int,
) (string, error) {
	return WriteDaemonRuntimeWithAuth(
		dataDir, host, port, version, "", readOnly, false, caddyPID...,
	)
}

func WriteDaemonRuntimeWithAuth(
	dataDir string, host string, port int, version, browserURL string,
	readOnly bool, requireAuth bool, caddyPID ...int,
) (string, error) {
	return WriteDaemonRuntimeWithAuthAndNoSync(nil,
		dataDir, host, port, version, browserURL, readOnly, requireAuth, false,
		nil, caddyPID...,
	)
}

type daemonLifetime struct {
	Persistent  bool
	IdleTimeout time.Duration
}

func WriteDaemonRuntimeWithAuthAndNoSync(
	lifetime *daemonLifetime, dataDir string, host string, port int, version, browserURL string,
	readOnly bool, requireAuth bool, noSync bool, explicitPort *int, caddyPID ...int,
) (string, error) {
	ep := daemon.Endpoint{
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(probeHostForDial(host), strconv.Itoa(port)),
	}
	rec := daemon.NewRuntimeRecord(daemonService, version, ep)
	rec.Metadata = map[string]string{
		runtimeHost:        host,
		runtimeBrowserURL:  browserURL,
		runtimePort:        strconv.Itoa(port),
		runtimeReadOnly:    strconv.FormatBool(readOnly),
		runtimeRequireAuth: strconv.FormatBool(requireAuth),
		runtimeNoSync:      strconv.FormatBool(noSync),
		runtimeAPIVersion:  strconv.Itoa(daemonAPIVersion),
		runtimeDataVersion: strconv.Itoa(db.CurrentDataVersion()),
	}
	if !readOnly && lifetime != nil {
		rec.Metadata[runtimePersistent] = strconv.FormatBool(lifetime.Persistent)
		rec.Metadata[runtimeIdleTimeout] = lifetime.IdleTimeout.String()
	}
	if !readOnly && ownsDaemonOwnerLock(dataDir) {
		rec.Metadata[runtimeOwnerLock] = "true"
	}
	if explicitPort != nil {
		rec.Metadata[runtimeExplicitPort] = strconv.Itoa(*explicitPort)
	}
	// Persist the OS create time for compatibility with older runtime records
	// and platforms without the stronger Kit process identity. Best-effort: if
	// it cannot be read, stop falls back to the other identity evidence.
	if ct, ok := processCreateTimeMillis(os.Getpid()); ok {
		rec.Metadata[runtimeCreateTime] = strconv.FormatInt(ct, 10)
	}
	if len(caddyPID) > 0 && caddyPID[0] > 0 {
		rec.Metadata[runtimeCaddyPID] = strconv.Itoa(caddyPID[0])
		if ct, ok := processCreateTimeMillis(caddyPID[0]); ok {
			rec.Metadata[runtimeCaddyCreateTime] = strconv.FormatInt(ct, 10)
		}
	}
	caddy := 0
	if len(caddyPID) > 0 && caddyPID[0] > 0 {
		caddy = caddyPID[0]
	}
	path, err := runtimeStore(dataDir).Write(rec)
	if err != nil {
		if !readOnly {
			publishStartupStateFallback(dataDir, host, port, browserURL, requireAuth, noSync, explicitPort, caddy, err)
		}
		return "", err
	}
	return path, nil
}

// processCreateTimeMillis returns the OS-reported create time of pid in
// milliseconds since the Unix epoch. ok is false when the process is gone or
// its create time cannot be read.
func processCreateTimeMillis(pid int) (int64, bool) {
	proc, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, false
	}
	created, err := proc.CreateTime()
	if err != nil {
		return 0, false
	}
	return created, true
}

type processCreateTimeState int

const (
	processCreateTimeUnknown processCreateTimeState = iota
	processCreateTimeMatch
	processCreateTimeMismatch
)

func compareProcessCreateTime(
	recorded string, live int64, liveOK bool,
) processCreateTimeState {
	recordedMillis, err := strconv.ParseInt(recorded, 10, 64)
	if err != nil || recordedMillis <= 0 || !liveOK || live <= 0 {
		return processCreateTimeUnknown
	}
	if recordedMillis == live {
		return processCreateTimeMatch
	}
	return processCreateTimeMismatch
}

func processCreateTimeStateForPID(
	pid int, recorded string,
) processCreateTimeState {
	live, ok := processCreateTimeMillis(pid)
	return compareProcessCreateTime(recorded, live, ok)
}

func runtimeRecordIdentityState(rec daemon.RuntimeRecord) processCreateTimeState {
	if rec.ProcessIdentityV2 != "" {
		switch daemon.CompareRuntimeProcessIdentity(rec) {
		case daemon.ProcessIdentityMatch:
			return processCreateTimeMatch
		case daemon.ProcessIdentityMismatch:
			return processCreateTimeMismatch
		default:
			return processCreateTimeUnknown
		}
	}
	return processCreateTimeStateForPID(
		rec.PID, rec.Metadata[runtimeCreateTime],
	)
}

// RemoveDaemonRuntime removes the current process's kit daemon runtime record.
func RemoveDaemonRuntime(dataDir string) {
	path, err := runtimeStore(dataDir).Path(os.Getpid())
	if err == nil {
		_ = os.Remove(path)
	}
}

var listDaemonRuntimeRecords = func(store daemonRuntimeStore) ([]daemon.RuntimeRecord, error) {
	return store.List()
}

// FindDaemonRuntime returns a live agentsview daemon whose kit runtime record
// passes the ping probe. Writable daemons are preferred over read-only pg serve
// daemons when both are discoverable. When authToken is non-empty, it is sent
// as a bearer token so require_auth daemons remain discoverable.
func FindDaemonRuntime(ctx context.Context, dataDir string, authToken ...string) *DaemonRuntime {
	migrateLegacyDaemonRuntimes(ctx, dataDir, authToken...)

	store := runtimeStore(dataDir)
	_, _ = store.CleanupDead()

	token := firstAuthToken(authToken)
	records, err := listDaemonRuntimeRecords(store)
	if err != nil {
		rt := findStartupStateFallback(ctx, dataDir, token)
		if rt != nil && daemonRuntimeCompatibilityError(rt) == nil {
			return rt
		}
		return nil
	}

	var readOnly *DaemonRuntime
	writableRecordSeen := false
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		if runtimeRecordIsStale(store, rec) {
			continue
		}
		if !daemonRuntimeFromRecord(rec).ReadOnly {
			writableRecordSeen = true
		}
		info, err := probeRuntime(ctx, rec, token, daemon.ProbeOptions{
			ExpectedService: daemonService,
			Timeout:         runtimeProbeTimeout(),
		})
		if err != nil || info.PID != rec.PID {
			continue
		}
		rt := daemonRuntimeFromRecord(rec)
		rt.BackfillError = info.BackfillError
		if daemonRuntimeCompatibilityError(rt) != nil {
			continue
		}
		if !rt.ReadOnly {
			return rt
		}
		if readOnly == nil {
			readOnly = rt
		}
	}
	if !writableRecordSeen {
		if rt := findStartupStateFallback(ctx, dataDir, token); rt != nil {
			if daemonRuntimeCompatibilityError(rt) != nil {
				return nil
			}
			return rt
		}
	}
	return readOnly
}

// FindWritableDaemonRuntime resolves the writable daemon used by lifecycle
// operations. Runtime records stay primary; the startup-state fallback is
// accepted only for a writable daemon with a live, identity-matching ping.
func FindWritableDaemonRuntime(ctx context.Context, dataDir string, authToken ...string) *DaemonRuntime {
	rt := FindDaemonRuntime(ctx, dataDir, authToken...)
	if rt == nil || rt.ReadOnly {
		return nil
	}
	return rt
}

// writableDaemonRecordsWithFallback appends a confirmed fallback only when no live writable record exists.
func writableDaemonRecordsWithFallback(
	records []daemon.RuntimeRecord,
	resolve func() *DaemonRuntime,
) ([]daemon.RuntimeRecord, bool) {
	if resolve == nil {
		return records, false
	}
	filtered := records[:0]
	hasWritable := false
	for _, rec := range records {
		rt := daemonRuntimeFromRecord(rec)
		if !rt.ReadOnly && runtimeRecordIdentityState(rec) == processCreateTimeMismatch {
			continue
		}
		filtered = append(filtered, rec)
		if !rt.ReadOnly {
			hasWritable = true
		}
	}
	records = filtered
	if hasWritable {
		return records, false
	}
	rt := resolve()
	if rt == nil {
		return records, false
	}
	return append(records, rt.Record), rt.RuntimeFallback
}

func localWritableDaemonRecordsWithFallback(
	ctx context.Context, dataDir, authToken string,
) ([]daemon.RuntimeRecord, bool) {
	return writableDaemonRecordsWithFallback(
		liveDaemonRecords(ctx, dataDir),
		func() *DaemonRuntime {
			return FindWritableDaemonRuntime(ctx, dataDir, authToken)
		},
	)
}

func validatedStartupFallback(ctx context.Context, dataDir string) *startupState {
	if !IsDaemonStarting(ctx, dataDir) {
		return nil
	}
	st := readStartupState(dataDir)
	if st == nil || st.PID <= 0 || st.Host == "" || st.Port <= 0 ||
		st.RuntimeError == "" || st.CreateTime == "" ||
		!daemon.ProcessAlive(st.PID) ||
		!processCreateTimeMatches(st.PID, st.CreateTime) {
		return nil
	}
	return st
}

func findStartupStateFallback(ctx context.Context, dataDir, authToken string) *DaemonRuntime {
	st := validatedStartupFallback(ctx, dataDir)
	if st == nil {
		return nil
	}
	rec := daemon.NewRuntimeRecord(daemonService, "", daemon.Endpoint{
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(probeHostForDial(st.Host), strconv.Itoa(st.Port)),
	})
	rec.PID = st.PID
	rec.ProcessIdentity = ""
	rec.ProcessIdentityV2 = ""
	rec.StartedAt = st.StartedAt
	rec.Metadata = map[string]string{
		runtimeHost:        st.Host,
		runtimeBrowserURL:  st.BrowserURL,
		runtimePort:        strconv.Itoa(st.Port),
		runtimeReadOnly:    "false",
		runtimeAPIVersion:  strconv.Itoa(st.APIVersion),
		runtimeDataVersion: strconv.Itoa(st.DataVersion),
		runtimeCreateTime:  st.CreateTime,
	}
	if st.ExplicitPort != nil {
		rec.Metadata[runtimeExplicitPort] = strconv.Itoa(*st.ExplicitPort)
	}
	if st.RequireAuthKnown {
		rec.Metadata[runtimeRequireAuth] = strconv.FormatBool(st.RequireAuth)
	}
	rec.Metadata[runtimePersistent] = strconv.FormatBool(st.Persistent)
	if st.IdleTimeout != "" {
		rec.Metadata[runtimeIdleTimeout] = st.IdleTimeout
	}
	if st.NoSyncKnown {
		rec.Metadata[runtimeNoSync] = strconv.FormatBool(st.NoSync)
	}
	if st.CaddyPID > 0 {
		rec.Metadata[runtimeCaddyPID] = strconv.Itoa(st.CaddyPID)
	}
	if st.CaddyCreateTime != "" {
		rec.Metadata[runtimeCaddyCreateTime] = st.CaddyCreateTime
	}
	info, err := probeRuntime(ctx, rec, authToken,
		daemon.ProbeOptions{ExpectedService: daemonService, Timeout: runtimeProbeTimeout()})
	if err != nil || info.PID != st.PID {
		return nil
	}
	rec.Version = info.Version
	rt := daemonRuntimeFromRecord(rec)
	rt.BackfillError = info.BackfillError
	rt.RuntimeFallback = true
	rt.RuntimeError = st.RuntimeError
	return rt
}

func FindIncompatibleDaemonRuntime(
	ctx context.Context, dataDir string, authToken ...string,
) (*DaemonRuntime, error) {
	rt := findIncompatibleDaemonRuntime(ctx, dataDir, firstAuthToken(authToken))
	if rt == nil {
		return nil, nil
	}
	return rt, daemonRuntimeCompatibilityError(rt)
}

func findIncompatibleWritableDaemonRuntime(
	ctx context.Context, dataDir string, authToken ...string,
) (*DaemonRuntime, error) {
	rt, err := FindIncompatibleDaemonRuntime(ctx, dataDir, authToken...)
	if rt != nil && rt.ReadOnly {
		return nil, nil
	}
	return rt, err
}

func findIncompatibleDaemonRuntime(
	ctx context.Context, dataDir string, token string,
) *DaemonRuntime {
	migrateLegacyDaemonRuntimes(ctx, dataDir, token)

	store := runtimeStore(dataDir)
	_, _ = store.CleanupDead()
	records, err := listDaemonRuntimeRecords(store)
	if err != nil {
		rt := findStartupStateFallback(ctx, dataDir, token)
		if rt != nil && daemonRuntimeCompatibilityError(rt) != nil {
			return rt
		}
		return nil
	}

	var readOnly *DaemonRuntime
	writableRecordSeen := false
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		if runtimeRecordIsStale(store, rec) {
			continue
		}
		if !daemonRuntimeFromRecord(rec).ReadOnly {
			writableRecordSeen = true
		}
		info, err := probeRuntime(ctx, rec, token, daemon.ProbeOptions{
			ExpectedService: daemonService,
			Timeout:         runtimeProbeTimeout(),
		})
		if err != nil || info.PID != rec.PID {
			continue
		}
		rt := daemonRuntimeFromRecord(rec)
		if daemonRuntimeCompatibilityError(rt) == nil {
			continue
		}
		if !rt.ReadOnly {
			return rt
		}
		if readOnly == nil {
			readOnly = rt
		}
	}
	if !writableRecordSeen {
		if rt := findStartupStateFallback(ctx, dataDir, token); rt != nil &&
			daemonRuntimeCompatibilityError(rt) != nil {
			return rt
		}
	}
	return readOnly
}

func firstAuthToken(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	return tokens[0]
}

type runtimePing struct {
	daemon.PingInfo
	BackfillError string
}

func probeRuntime(
	ctx context.Context,
	rec daemon.RuntimeRecord,
	authToken string,
	opts daemon.ProbeOptions,
) (runtimePing, error) {
	ep := rec.Endpoint()
	if opts.Path == "" {
		opts.Path = daemon.DefaultPingPath
	}
	opts.Path = daemonRuntimeFromRecord(rec).BasePath + opts.Path
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = time.Second
	}
	client := runtimeProbeHTTPClient(ep, daemon.HTTPClientOptions{
		Timeout:           timeout,
		DisableKeepAlives: true,
	})
	var body bytes.Buffer
	client.Transport = runtimeProbeTransport{base: client.Transport, token: authToken, body: &body}
	info, err := daemon.ProbeHTTP(ctx, client, ep.BaseURL(), opts)
	if err != nil {
		return runtimePing{}, err
	}
	var details struct {
		BackfillError string `json:"project_identity_backfill_error"`
	}
	if err := json.Unmarshal(body.Bytes(), &details); err != nil {
		return runtimePing{}, fmt.Errorf("decode daemon ping: %w", err)
	}
	return runtimePing{PingInfo: info, BackfillError: details.BackfillError}, nil
}

type runtimeProbeTransport struct {
	base  http.RoundTripper
	token string
	body  *bytes.Buffer
}

func (t runtimeProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.token != "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err == nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, t.body), resp.Body}
	}
	return resp, err
}

func daemonRuntimeFromRecord(rec daemon.RuntimeRecord) *DaemonRuntime {
	// The configured public URL is origin-only; startup appends the server mount path.
	basePath := ""
	if browser, err := url.Parse(rec.Metadata[runtimeBrowserURL]); err == nil {
		basePath = strings.TrimRight(browser.EscapedPath(), "/")
	}
	ep := rec.Endpoint()
	host, portText, _ := net.SplitHostPort(ep.Address)
	port, _ := strconv.Atoi(portText)
	if rec.Metadata != nil {
		if h := rec.Metadata[runtimeHost]; h != "" {
			host = h
		}
		if p := rec.Metadata[runtimePort]; p != "" {
			if parsed, err := strconv.Atoi(p); err == nil {
				port = parsed
			}
		}
	}
	readOnly := false
	requireAuth := false
	requireAuthKnown := false
	noSync := false
	var explicitPort *int
	apiVersion := 0
	dataVersion := 0
	if rec.Metadata != nil {
		if port, err := strconv.Atoi(rec.Metadata[runtimeExplicitPort]); err == nil {
			explicitPort = new(port)
		}
		readOnly, _ = strconv.ParseBool(rec.Metadata[runtimeReadOnly])
		if raw, ok := rec.Metadata[runtimeRequireAuth]; ok {
			requireAuth, _ = strconv.ParseBool(raw)
			requireAuthKnown = true
		}
		noSync, _ = strconv.ParseBool(rec.Metadata[runtimeNoSync])
		apiVersion, _ = strconv.Atoi(rec.Metadata[runtimeAPIVersion])
		dataVersion, _ = strconv.Atoi(rec.Metadata[runtimeDataVersion])
	}
	var idleTimeout *time.Duration
	if parsed, err := time.ParseDuration(rec.Metadata[runtimeIdleTimeout]); err == nil {
		idleTimeout = &parsed
	}
	persistent, _ := strconv.ParseBool(rec.Metadata[runtimePersistent])
	return &DaemonRuntime{
		Persistent: persistent, IdleTimeout: idleTimeout,
		Record:           rec,
		Port:             port,
		ExplicitPort:     explicitPort,
		Host:             host,
		BrowserURL:       rec.Metadata[runtimeBrowserURL],
		BasePath:         basePath,
		ReadOnly:         readOnly,
		RequireAuth:      requireAuth,
		RequireAuthKnown: requireAuthKnown,
		NoSync:           noSync,
		API:              apiVersion,
		Data:             dataVersion,
	}
}

func daemonRuntimeCompatibilityError(rt *DaemonRuntime) error {
	if rt == nil {
		return nil
	}
	if rt.API != daemonAPIVersion {
		return fmt.Errorf(
			"daemon API version %d is incompatible with client API version %d; "+
				"restart the daemon after upgrading AgentsView",
			rt.API, daemonAPIVersion,
		)
	}
	if rt.Data != db.CurrentDataVersion() {
		return fmt.Errorf(
			"daemon data version %d is incompatible with client data version %d",
			rt.Data, db.CurrentDataVersion(),
		)
	}
	return nil
}

// liveDaemonRecords returns runtime records for agentsview daemons in dataDir
// whose process may still be alive. Unlike FindDaemonRuntime it does not require
// a successful ping, so it can target a hung server (e.g. for stop) and retain
// records whose process identity cannot be checked from this PID namespace.
func liveDaemonRecords(ctx context.Context, dataDir string) []daemon.RuntimeRecord {
	migrateLegacyDaemonRuntimes(ctx, dataDir)

	store := runtimeStore(dataDir)
	_, _ = store.CleanupDead()
	records, err := store.List()
	if err != nil {
		return nil
	}
	var alive []daemon.RuntimeRecord
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		if stale, _ := reclaimStaleOwnerLockedRecord(store, rec, true); stale {
			continue
		}
		alive = append(alive, rec)
	}
	return alive
}

type daemonRuntimeRecordStore interface {
	CleanupDead() (int, error)
	List() ([]daemon.RuntimeRecord, error)
}

// writableDaemonRecords returns writable agentsview records whose processes may
// still be alive. It does not probe the daemon, so callers can recover or stop a
// hung process without overlooking an owner in another PID namespace.
func writableDaemonRecords(
	ctx context.Context, dataDir string, authToken string,
) ([]daemon.RuntimeRecord, error) {
	migrateLegacyDaemonRuntimes(ctx, dataDir, authToken)
	return writableDaemonRecordsFromStore(runtimeStore(dataDir))
}

func writableDaemonRecordsFromStore(
	store daemonRuntimeRecordStore,
) ([]daemon.RuntimeRecord, error) {
	if _, err := store.CleanupDead(); err != nil {
		return nil, fmt.Errorf("clean dead daemon runtime records: %w", err)
	}
	records, err := store.List()
	if err != nil {
		return nil, fmt.Errorf("list daemon runtime records: %w", err)
	}

	var writable []daemon.RuntimeRecord
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		if runtimeRecordIdentityState(rec) == processCreateTimeMismatch {
			if rec.SourcePath != "" {
				if err := os.Remove(rec.SourcePath); err != nil &&
					!errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf(
						"remove mismatched daemon runtime record %s: %w",
						rec.SourcePath, err,
					)
				}
			}
			continue
		}
		if daemonRuntimeFromRecord(rec).ReadOnly {
			continue
		}
		if realStore, ok := store.(daemonRuntimeStore); ok {
			stale, err := reclaimStaleOwnerLockedRecord(realStore, rec, true)
			if err != nil {
				return nil, err
			}
			if stale {
				continue
			}
		}
		writable = append(writable, rec)
	}
	return writable, nil
}

func hasLiveDaemonRuntime(ctx context.Context, dataDir string, authToken ...string) bool {
	migrateLegacyDaemonRuntimes(ctx, dataDir, authToken...)

	store := runtimeStore(dataDir)
	_, _ = store.CleanupDead()
	records, err := store.List()
	if err != nil {
		return false
	}
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		if runtimeRecordIsStale(store, rec) {
			continue
		}
		return true
	}
	return false
}

type legacyStateFile struct {
	PID       int    `json:"pid"`
	Port      int    `json:"port,omitempty"`
	Host      string `json:"host,omitempty"`
	Version   string `json:"version,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

func isLegacyStateFileName(name string) bool {
	return strings.HasPrefix(name, "server.") &&
		strings.HasSuffix(name, ".json")
}

func migrateLegacyDaemonRuntimes(ctx context.Context, dataDir string, authToken ...string) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return
	}
	token := firstAuthToken(authToken)
	for _, entry := range entries {
		if !isLegacyStateFileName(entry.Name()) {
			continue
		}
		path := filepath.Join(dataDir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var sf legacyStateFile
		if err := json.Unmarshal(data, &sf); err != nil {
			continue
		}
		if !daemon.ProcessAlive(sf.PID) {
			_ = os.Remove(path)
			continue
		}
		if sf.Port <= 0 {
			sf.Port = legacyPortFromStateFileName(entry.Name())
		}
		if sf.Port <= 0 {
			continue
		}
		rec := legacyRuntimeRecord(sf)
		info, err := probeRuntime(ctx, rec, token, daemon.ProbeOptions{
			ExpectedService: daemonService,
			Timeout:         runtimeProbeTimeout(),
		})
		if err != nil || info.PID != sf.PID {
			continue
		}
		if rec.Version == "" {
			rec.Version = info.Version
		}
		if _, err := runtimeStore(dataDir).Write(rec); err != nil {
			continue
		}
		_ = os.Remove(path)
	}
}

func legacyPortFromStateFileName(name string) int {
	portText := strings.TrimSuffix(strings.TrimPrefix(name, "server."), ".json")
	port, _ := strconv.Atoi(portText)
	return port
}

func legacyRuntimeRecord(sf legacyStateFile) daemon.RuntimeRecord {
	host := sf.Host
	if host == "" {
		host = "127.0.0.1"
	}
	rec := daemon.RuntimeRecord{
		PID:     sf.PID,
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(probeHostForDial(host), strconv.Itoa(sf.Port)),
		Service: daemonService,
		Version: sf.Version,
		Metadata: map[string]string{
			runtimeHost:     host,
			runtimePort:     strconv.Itoa(sf.Port),
			runtimeReadOnly: strconv.FormatBool(sf.ReadOnly),
		},
	}
	if sf.StartedAt != "" {
		if startedAt, err := time.Parse(time.RFC3339Nano, sf.StartedAt); err == nil {
			rec.StartedAt = startedAt.UTC()
		}
	}
	return rec
}

func hasLiveWritableDaemonRuntime(ctx context.Context, dataDir string, authToken ...string) bool {
	migrateLegacyDaemonRuntimes(ctx, dataDir, authToken...)

	store := runtimeStore(dataDir)
	_, _ = store.CleanupDead()
	records, err := store.List()
	if err != nil {
		return false
	}
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		if runtimeRecordIsStale(store, rec) {
			continue
		}
		if !daemonRuntimeFromRecord(rec).ReadOnly {
			return true
		}
	}
	return false
}

func runtimeRecordHasMismatchedIdentity(
	store daemonRuntimeStore,
	rec daemon.RuntimeRecord,
) bool {
	if runtimeRecordIdentityState(rec) != processCreateTimeMismatch {
		return false
	}
	path := rec.SourcePath
	if path == "" {
		path, _ = store.Path(rec.PID)
	}
	if path != "" {
		_ = os.Remove(path)
	}
	return true
}

func runtimeRecordIsStale(
	store daemonRuntimeStore,
	rec daemon.RuntimeRecord,
) bool {
	if runtimeRecordHasMismatchedIdentity(store, rec) {
		return true
	}
	stale, _ := reclaimStaleOwnerLockedRecord(store, rec, true)
	return stale
}

func runtimeRecordHasOwnerLock(rec daemon.RuntimeRecord) bool {
	if rec.Metadata == nil {
		return false
	}
	held, err := strconv.ParseBool(rec.Metadata[runtimeOwnerLock])
	return err == nil && held
}

func sameStaleOwnerLockedRecord(a, b daemon.RuntimeRecord) bool {
	return a.PID == b.PID &&
		a.Service == b.Service &&
		a.Address == b.Address &&
		a.StartedAt.Equal(b.StartedAt) &&
		a.ProcessIdentityV2 == b.ProcessIdentityV2 &&
		a.ProcessIdentity == b.ProcessIdentity &&
		a.Metadata[runtimeCreateTime] == b.Metadata[runtimeCreateTime] &&
		!daemonRuntimeFromRecord(b).ReadOnly &&
		runtimeRecordHasOwnerLock(b)
}

func daemonOwnerLockPath(dataDir string) string {
	return filepath.Join(config.RuntimeDir(dataDir), daemonOwnerLockFile)
}

func (s daemonRuntimeStore) ownerLockPath() string {
	return filepath.Join(s.Dir, daemonOwnerLockFile)
}

// ownerLockOpenFlag opens an existing daemon.lock.owner without creating it.
// Exclusive flock requires O_RDWR on AIX, Solaris, and illumos; on Linux,
// macOS, BSD, and Windows, gofrs/flock locks an O_RDONLY handle.
func ownerLockOpenFlag() int {
	switch runtime.GOOS {
	case "aix", "solaris", "illumos":
		return os.O_RDWR
	default:
		return os.O_RDONLY
	}
}

type heldDaemonOwnerLock struct {
	lock    *flock.Flock
	existed bool
}

var (
	// daemonOwnerLockMu serializes same-process acquisition, release, and
	// staleness checks so observers never see a gap between holding the flock
	// and updating daemonOwnerLocks.
	daemonOwnerLockMu sync.Mutex
	daemonOwnerLocks  = map[string]heldDaemonOwnerLock{}
)

// hasUnresolvedOwnerLockedWritableRecord reports whether store contains a
// writable owner_lock record whose process identity cannot be judged locally.
// Creating a fresh daemon.lock.owner while such a record exists would give a
// new inode that does not contend with a live daemon still holding a deleted
// lock file.
func hasUnresolvedOwnerLockedWritableRecord(store daemonRuntimeStore) bool {
	records, err := store.List()
	if err != nil {
		return true
	}
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if !daemon.RuntimeProcessAlive(rec) {
			continue
		}
		if daemonRuntimeFromRecord(rec).ReadOnly || !runtimeRecordHasOwnerLock(rec) {
			continue
		}
		if runtimeRecordIdentityState(rec) == processCreateTimeUnknown {
			return true
		}
	}
	return false
}

// tryAcquireDaemonOwnerLock acquires an exclusive flock on daemon.lock.owner
// for the full lifetime of a writable daemon. Unlike db.write.lock, this lock
// is never yielded during sync-worker passes and stays held until after
// RemoveDaemonRuntime finishes on shutdown, so another process in any PID
// namespace that can acquire it knows the prior owner-locked daemon is gone.
// When daemon.lock.owner is missing while an unjudged owner_lock writable
// record exists, it refuses to create a replacement lock inode.
func tryAcquireDaemonOwnerLock(ctx context.Context, dataDir string) (release func(), acquired bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	store := runtimeStore(dataDir)
	if safefileio.ValidatePrivateDir(store.Dir) != nil {
		if err := safefileio.EnsurePrivateDir(store.Dir); err != nil {
			return nil, false, fmt.Errorf("prepare runtime dir for daemon owner lock: %w", err)
		}
	}
	path := filepath.Clean(store.ownerLockPath())

	daemonOwnerLockMu.Lock()
	defer daemonOwnerLockMu.Unlock()
	if _, ok := daemonOwnerLocks[path]; ok {
		return nil, false, nil
	}

	// Prefer locking an existing daemon.lock.owner inode without O_CREATE so
	// we can distinguish acquiring the prior owner's lock from creating a fresh
	// file after the original lock file was deleted out from under a live daemon.
	existed := true
	lock := flock.New(path, flock.SetFlag(ownerLockOpenFlag()))
	locked, err := lock.TryLock()
	if err != nil {
		_ = lock.Close()
		if !errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("acquiring daemon owner lock %s: %w", path, err)
		}
		if hasUnresolvedOwnerLockedWritableRecord(store) {
			return nil, false, nil
		}
		existed = false
		lock = flock.New(path)
		locked, err = lock.TryLock()
		if err != nil {
			_ = lock.Close()
			return nil, false, fmt.Errorf("acquiring daemon owner lock %s: %w", path, err)
		}
	}
	if !locked {
		_ = lock.Close()
		return nil, false, nil
	}
	daemonOwnerLocks[path] = heldDaemonOwnerLock{lock: lock, existed: existed}
	var releaseOnce sync.Once
	release = func() {
		releaseOnce.Do(func() {
			daemonOwnerLockMu.Lock()
			defer daemonOwnerLockMu.Unlock()
			delete(daemonOwnerLocks, path)
			if unlockErr := lock.Close(); unlockErr != nil {
				log.Printf("release daemon owner lock %s: %v", path, unlockErr)
			}
		})
	}
	return release, true, nil
}

func ownsDaemonOwnerLock(dataDir string) bool {
	path := filepath.Clean(daemonOwnerLockPath(dataDir))
	daemonOwnerLockMu.Lock()
	defer daemonOwnerLockMu.Unlock()
	_, ok := daemonOwnerLocks[path]
	return ok
}

func daemonOwnerLockHeld(dataDir string, externalOnly bool) bool {
	path := filepath.Clean(daemonOwnerLockPath(dataDir))
	daemonOwnerLockMu.Lock()
	defer daemonOwnerLockMu.Unlock()
	if _, ownedHere := daemonOwnerLocks[path]; ownedHere {
		return !externalOnly
	}
	lock := flock.New(path, flock.SetFlag(ownerLockOpenFlag()))
	defer func() { _ = lock.Close() }()
	locked, err := lock.TryLock()
	if err != nil {
		return false
	}
	if locked {
		_ = lock.Unlock()
		return false
	}
	return true
}

func isDaemonOwnerLockHeld(dataDir string) bool {
	return daemonOwnerLockHeld(dataDir, false)
}

func isExternalDaemonOwnerLockHeld(dataDir string) bool {
	return daemonOwnerLockHeld(dataDir, true)
}

// reclaimStaleOwnerLockedRecord proves a writable runtime record with an
// unjudged process identity (such as a record from another Linux PID namespace
// after a hard-killed container) is dead by acquiring daemon.lock.owner
// exclusively without creating it, re-verifying the record file under that
// lock, and optionally unlinking it. Missing, contended, or unreadable lock
// files fail closed so a live cross-namespace daemon is never disturbed.
func reclaimStaleOwnerLockedRecord(
	store daemonRuntimeStore,
	rec daemon.RuntimeRecord,
	remove bool,
) (bool, error) {
	if daemonRuntimeFromRecord(rec).ReadOnly || !runtimeRecordHasOwnerLock(rec) {
		return false, nil
	}
	if runtimeRecordIdentityState(rec) != processCreateTimeUnknown {
		return false, nil
	}
	lockPath := filepath.Clean(store.ownerLockPath())

	daemonOwnerLockMu.Lock()
	defer daemonOwnerLockMu.Unlock()
	if held, ownedHere := daemonOwnerLocks[lockPath]; ownedHere {
		if !held.existed {
			return false, nil
		}
	} else {
		lock := flock.New(lockPath, flock.SetFlag(ownerLockOpenFlag()))
		locked, err := lock.TryLock()
		if err != nil || !locked {
			_ = lock.Close()
			return false, nil
		}
		defer func() { _ = lock.Close() }()
	}

	path := rec.SourcePath
	if path == "" {
		var err error
		path, err = store.Path(rec.PID)
		if err != nil {
			return false, nil
		}
	}
	current, err := store.Read(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, nil
	}
	if !sameStaleOwnerLockedRecord(rec, current) ||
		runtimeRecordIdentityState(current) != processCreateTimeUnknown {
		return false, nil
	}
	if !remove {
		return true, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove stale daemon runtime record %s: %w", path, err)
	}
	return true, nil
}

type heldStartLock struct {
	release func()
}

var startLocks sync.Map

// startLockMu makes "this process holds the start flock" and "the lock is
// registered in startLocks" a single atomic state for same-process observers.
// Without it, a probe running between markDaemonStarting's flock acquire and
// its startLocks registration sees the lock held with no registration and
// misreports a same-process startup as an external daemon.
var startLockMu sync.Mutex

// markDaemonStarting acquires the kit daemon start lock for this data dir while
// the server is starting. owned reports whether this process now owns the
// marker; acquired reports whether this call acquired it.
func markDaemonStarting(ctx context.Context, dataDir string) (owned bool, acquired bool) {
	path, err := runtimeStore(dataDir).LockPath()
	if err != nil {
		return false, false
	}
	startLockMu.Lock()
	defer startLockMu.Unlock()
	if _, ok := startLocks.Load(path); ok {
		return true, false
	}
	release, locked, err := runtimeStore(dataDir).TryAcquireStartLock(ctx)
	if err != nil || !locked {
		return false, false
	}
	startLocks.Store(path, heldStartLock{release: release})
	return true, true
}

// MarkDaemonStarting retains the start lock until UnmarkDaemonStarting.
// Readiness probes briefly take the same lock, so startup must wait for
// ownership rather than silently proceed when a probe holds it.
func MarkDaemonStarting(ctx context.Context, dataDir string) error {
	store := runtimeStore(dataDir)
	path, err := store.LockPath()
	if err != nil {
		return err
	}
	startLockMu.Lock()
	defer startLockMu.Unlock()
	if _, ok := startLocks.Load(path); ok {
		return nil
	}
	release, err := store.AcquireStartLock(ctx)
	if err != nil {
		return err
	}
	startLocks.Store(path, heldStartLock{release: release})
	return nil
}

// UnmarkDaemonStarting releases the kit daemon start lock for this data dir.
func UnmarkDaemonStarting(dataDir string) {
	path, err := runtimeStore(dataDir).LockPath()
	if err != nil {
		return
	}
	startLockMu.Lock()
	defer startLockMu.Unlock()
	value, ok := startLocks.LoadAndDelete(path)
	if !ok {
		return
	}
	// Remove the startup snapshot before releasing the lock so the
	// file never outlives the "starting" state readers trust it under.
	removeStartupState(dataDir)
	held := value.(heldStartLock)
	held.release()
}

func isDaemonStarting(ctx context.Context, dataDir string) bool {
	return daemonStartingWithLockProbe(ctx, dataDir, false, false)
}

func daemonStartingWithLockProbe(ctx context.Context, dataDir string, external, readOnly bool) bool {
	if readOnly && isLegacyDaemonStarting(dataDir, false) {
		return true
	}
	dir := config.RuntimeDir(dataDir)
	if dir != dataDir {
		// Remove this bridge once upgrades from 0.45.x and earlier are unsupported.
		if readOnly {
			held, err := (daemon.RuntimeStore{Dir: dataDir}).StartLockHeld(ctx)
			if err == nil && held {
				return true
			}
		} else {
			path := filepath.Join(dataDir, "daemon.lock")
			if _, err := os.Stat(path); err == nil {
				lock := flock.New(path)
				defer lock.Close()
				acquired, err := lock.TryLock()
				if err == nil {
					if !acquired {
						return true
					}
					_ = lock.Unlock()
				}
			}
		}
	}
	path := filepath.Join(dir, "daemon.lock")
	if !readOnly {
		var err error
		path, err = runtimeStore(dataDir).LockPath()
		if err != nil {
			return false
		}
	}
	startLockMu.Lock()
	defer startLockMu.Unlock()
	if _, ok := startLocks.Load(path); ok {
		return !external
	}
	probe := func() (func(), bool, error) {
		if readOnly {
			held, err := (daemon.RuntimeStore{Dir: dir}).StartLockHeld(ctx)
			return func() {}, !held, err
		}
		return tryAcquireStartLock(runtimeStore(dataDir).RuntimeStore, ctx)
	}
	release, locked, err := probe()
	if err == nil {
		if locked {
			release()
			return false
		}
		// The lock is cleanly, unambiguously held by someone else right now.
		// That is authoritative on its own: a process can legitimately hold
		// the lock for a moment before its first startup snapshot write, so
		// cross-checking a snapshot here could read a still-stale one left
		// by a *previous*, now-dead holder and wrongly wave through a
		// concurrent second launch while the real owner is still starting.
		return true
	}
	// An error leaves ownership unknown. Retry for an old snapshot whose
	// recorded owner is gone; only the writable probe may clean it up.
	if !orphanedStartupState(dataDir, orphanedStartupStateNow()) {
		return true
	}
	release, recoveryLocked, recoveryErr := probe()
	if recoveryErr != nil || !recoveryLocked {
		return true
	}
	// The writable probe removes the snapshot while holding the lock, before a
	// new holder can publish its own snapshot.
	if !readOnly {
		removeStartupState(dataDir)
	}
	release()
	return false
}

// orphanedStartupStateGracePeriod is the minimum snapshot age for retrying an
// ambiguous lock probe. Age and process identity select retry candidates;
// successful lock acquisition is still required before removing the snapshot.
const orphanedStartupStateGracePeriod = 10 * time.Second

// orphanedStartupStateNow is overridden in tests.
var orphanedStartupStateNow = time.Now

// orphanedStartupState reports whether dataDir holds a startup snapshot that
// is both stale (unwritten for at least orphanedStartupStateGracePeriod) and
// whose recorded owner is confirmably gone: the pid is not alive, or it is
// alive but its OS create time explicitly mismatches the snapshot (the pid
// was recycled by an unrelated process). A missing/unreadable snapshot, one
// still within the grace period, or one whose owner's create time can't be
// verified either way, is not evidence of anything and must not self-heal a
// possibly-genuine in-progress startup.
func orphanedStartupState(dataDir string, now time.Time) bool {
	st := readStartupState(dataDir)
	if st == nil || st.PID <= 0 {
		return false
	}
	lastWrite := st.UpdatedAt
	if lastWrite.IsZero() {
		lastWrite = st.StartedAt
	}
	if lastWrite.IsZero() || now.Sub(lastWrite) < orphanedStartupStateGracePeriod {
		return false
	}
	if !daemon.ProcessAlive(st.PID) {
		return true
	}
	return st.CreateTime != "" &&
		processCreateTimeStateForPID(st.PID, st.CreateTime) == processCreateTimeMismatch
}

func isExternalDaemonStarting(ctx context.Context, dataDir string) bool {
	return daemonStartingWithLockProbe(ctx, dataDir, true, false)
}

// isExternalDaemonStartingReadOnly observes the start lock without preparing
// the runtime directory or changing its permissions.
func isExternalDaemonStartingReadOnly(ctx context.Context, dataDir string) bool {
	return daemonStartingWithLockProbe(ctx, dataDir, true, true)
}

const legacyStartupLockPrefix = "server.starting."

func isLegacyDaemonStarting(dataDir string, clean bool) bool {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), legacyStartupLockPrefix) {
			continue
		}
		path := filepath.Join(dataDir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var pid int
		if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil {
			continue
		}
		if !daemon.ProcessAlive(pid) {
			if clean {
				_ = os.Remove(path)
			}
			continue
		}
		return true
	}
	return false
}

// IsDaemonStarting reports whether the shared kit daemon start lock is held.
func IsDaemonStarting(ctx context.Context, dataDir string) bool {
	return isDaemonStarting(ctx, dataDir) || isLegacyDaemonStarting(dataDir, true)
}

// IsDaemonActive reports whether a server process is managing dataDir.
func IsDaemonActive(ctx context.Context, dataDir string, authToken ...string) bool {
	return hasLiveDaemonRuntime(ctx, dataDir, authToken...) ||
		IsDaemonStarting(ctx, dataDir) ||
		isDaemonOwnerLockHeld(dataDir)
}

// IsLocalDaemonActive reports whether a writable local daemon is managing the
// SQLite archive in dataDir.
func IsLocalDaemonActive(ctx context.Context, dataDir string, authToken ...string) bool {
	return hasLiveWritableDaemonRuntime(ctx, dataDir, authToken...) ||
		IsDaemonStarting(ctx, dataDir) ||
		isDaemonOwnerLockHeld(dataDir)
}

// WaitForDaemonStartupContext polls until the daemon start lock clears or a
// running daemon is detected, up to the given timeout or until ctx ends.
func WaitForDaemonStartupContext(
	ctx context.Context,
	dataDir string,
	timeout time.Duration,
	authToken ...string,
) bool {
	started := time.Now()
	deadline := started.Add(timeout)
	progress := daemonLaunchProgressWriter{w: daemonProgressWriter(ctx)}
	var lastUpdate time.Time
	for time.Now().Before(deadline) {
		if FindDaemonRuntime(ctx, dataDir, authToken...) != nil {
			return true
		}
		if !IsDaemonStarting(ctx, dataDir) {
			return false
		}
		state := readStartupState(dataDir)
		if state != nil && state.UpdatedAt.After(lastUpdate) {
			lastUpdate = state.UpdatedAt
			deadline = time.Now().Add(timeout)
		}
		progress.progress(state, startupSnapshotElapsed(state, started, time.Now()))
		wait := min(time.Until(deadline), startProbeTick())
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
}

// probeHostForDial converts a bind-all address to a loopback address suitable
// for TCP readiness probes and daemon runtime endpoints.
func probeHostForDial(host string) string {
	switch host {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "::1"
	default:
		return host
	}
}

func publishPersistentDaemon(dataDir string) error {
	store := runtimeStore(dataDir)
	path, err := store.Path(os.Getpid())
	if err != nil {
		return err
	}
	rec, err := store.Read(path)
	if err != nil {
		st := readStartupState(dataDir)
		if st == nil || st.PID != os.Getpid() || st.RuntimeError == "" {
			return err
		}
		st.Persistent, st.IdleTimeout = true, "0s"
		data, err := json.Marshal(st)
		if err != nil {
			return err
		}
		return writeStartupState(dataDir, data)
	}
	rec.Metadata[runtimePersistent], rec.Metadata[runtimeIdleTimeout] = "true", "0s"
	_, err = store.Write(rec)
	return err
}

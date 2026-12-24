package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	stdlibsync "sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/clickhouse"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/sshremote"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type syncRouteFixture struct {
	dir       string
	dbPath    string
	claudeDir string
	db        *db.DB
	srv       *Server
	handler   http.Handler
}

type offlineRemoteTransport struct{ err error }

func (tr offlineRemoteTransport) RoundTrip(
	*http.Request,
) (*http.Response, error) {
	if tr.err != nil {
		return nil, tr.err
	}
	return nil, syscall.ETIMEDOUT
}

type syncRouteFixtureConfig struct {
	stale          bool
	noSync         bool
	archiveContent config.ArchiveContent
	remoteHosts    []config.RemoteHost
	disabledAgents []parser.AgentType
	extraAgentDirs map[parser.AgentType][]string
	broadcaster    *Broadcaster
	engine         *syncpkg.Engine
	syncRunner     LocalSyncRunner
	resyncRunner   LocalResyncRunner
	version        string
	noTrailerScan  bool
}

type syncRouteFixtureOption func(*syncRouteFixtureConfig)

// Serial: callers replace the process-wide log output.
func captureServerLogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buf
}

func withStaleDB() syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) { c.stale = true }
}

func withUsageOnlyStorage() syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) {
		c.archiveContent = config.ArchiveContentUsage
	}
}

func withVersion(version string) syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) { c.version = version }
}

func withLocalSyncRunner(r LocalSyncRunner) syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) { c.syncRunner = r }
}

func withLocalResyncRunner(r LocalResyncRunner) syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) { c.resyncRunner = r }
}

func withRemoteHosts(hosts ...config.RemoteHost) syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) { c.remoteHosts = hosts }
}

func withDisabledAgents(
	disabled []parser.AgentType,
	dirs map[parser.AgentType][]string,
) syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) {
		c.disabledAgents = append([]parser.AgentType(nil), disabled...)
		c.extraAgentDirs = dirs
	}
}

func withBroadcasterForSyncRoutes(b *Broadcaster) syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) { c.broadcaster = b }
}

func withNoTrailerScan() syncRouteFixtureOption {
	return func(c *syncRouteFixtureConfig) { c.noTrailerScan = true }
}

func newSyncRouteFixture(
	t *testing.T,
	opts ...syncRouteFixtureOption,
) *syncRouteFixture {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	claudeDir := filepath.Join(dir, "claude")

	var cfg syncRouteFixtureConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	if cfg.stale {
		dbtest.EnsureTestDBAt(t, dbPath)
		markDBStale(t, dbPath)
	}

	var database *db.DB
	var err error
	if cfg.stale {
		database, err = db.Open(t.Context(), dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { database.Close() })
	} else {
		database = dbtest.OpenTestDBAt(t, dbPath)
	}

	serverConfig := config.Config{
		Host:           "127.0.0.1",
		Port:           0,
		DataDir:        dir,
		DBPath:         dbPath,
		WriteTimeout:   30 * time.Second,
		ArchiveContent: cfg.archiveContent,
		NoSync:         cfg.noSync,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
		RemoteHosts:    cfg.remoteHosts,
		DisabledAgents: cfg.disabledAgents,
		NoTrailerScan:  cfg.noTrailerScan,
	}
	for agent, dirs := range cfg.extraAgentDirs {
		serverConfig.AgentDirs[agent] = append([]string(nil), dirs...)
	}
	serverOptions := []Option{
		WithReplicas(postgres.Backend{}, clickhouse.Backend{}),
	}
	if cfg.broadcaster != nil {
		serverOptions = append(serverOptions, WithBroadcaster(cfg.broadcaster))
	}
	if cfg.syncRunner != nil {
		serverOptions = append(serverOptions, WithLocalSyncRunner(cfg.syncRunner))
	}
	if cfg.resyncRunner != nil {
		serverOptions = append(serverOptions,
			WithLocalResyncRunner(cfg.resyncRunner))
	}
	if cfg.version != "" {
		serverOptions = append(serverOptions, WithVersion(VersionInfo{Version: cfg.version}))
	}
	srv := New(serverConfig, database, cfg.engine, serverOptions...)
	return &syncRouteFixture{
		dir:       dir,
		dbPath:    dbPath,
		claudeDir: claudeDir,
		db:        database,
		srv:       srv,
		handler:   srv.Handler(),
	}
}

func (f *syncRouteFixture) writeClaudeSession(
	t *testing.T,
	relPath string,
	firstMessage string,
) string {
	t.Helper()
	return f.writeClaudeTranscript(t, relPath, testjsonl.NewSessionBuilder().
		AddClaudeUser("2024-01-01T00:00:00Z", firstMessage).String())
}

func (f *syncRouteFixture) writeClaudeTranscript(t *testing.T, relPath, content string) string {
	t.Helper()
	path := filepath.Join(f.claudeDir, relPath)
	dbtest.WriteTestFile(t, path, []byte(content))
	return path
}

func markDBStale(t *testing.T, dbPath string) {
	t.Helper()

	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
}

type syncRouteRequestOption func(*http.Request)

func withRemoteAddr(addr string) syncRouteRequestOption {
	return func(req *http.Request) { req.RemoteAddr = addr }
}

func withAccept(value string) syncRouteRequestOption {
	return func(req *http.Request) { req.Header.Set("Accept", value) }
}

func serveJSON(
	t *testing.T,
	h http.Handler,
	method string,
	path string,
	body any,
	opts ...syncRouteRequestOption,
) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(payload)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, reader)
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://127.0.0.1:0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, opt := range opts {
		opt(req)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func postSessionSync(
	t *testing.T,
	h http.Handler,
	sessionPath string,
) *httptest.ResponseRecorder {
	t.Helper()
	return serveJSON(t, h, http.MethodPost, "/api/v1/sessions/sync",
		service.SyncInput{Path: sessionPath})
}

func postRemoteSync(
	t *testing.T,
	h http.Handler,
	hosts []config.RemoteHost,
	opts ...syncRouteRequestOption,
) *httptest.ResponseRecorder {
	t.Helper()
	return serveJSON(t, h, http.MethodPost, "/api/v1/sync/remotes",
		remoteSyncRequest{Hosts: hosts}, opts...)
}

func decodeRecorder[T any](
	t *testing.T,
	w *httptest.ResponseRecorder,
) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out
}

func assertFirstMessageContains(t *testing.T, msg *string, want string) {
	t.Helper()
	require.NotNil(t, msg)
	assert.Contains(t, *msg, want)
}

func assertOnlySessionFirstMessageContains(
	t *testing.T,
	database *db.DB,
	want string,
) {
	t.Helper()
	page, err := database.ListSessions(t.Context(), db.SessionFilter{
		Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assertFirstMessageContains(t, page.Sessions[0].FirstMessage, want)
}

func assertSessionCount(t *testing.T, database *db.DB, want int) {
	t.Helper()
	page, err := database.ListSessions(t.Context(), db.SessionFilter{
		Limit: 10,
	})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, want)
}

// Serial: callers replace a package variable every server reads.
func stubRunRemoteHostSync(
	t *testing.T,
	fn func(context.Context, config.RemoteHost, bool) (remotesync.SyncStats, error),
) {
	t.Helper()
	originalRunRemoteHostSync := runRemoteHostSync
	runRemoteHostSync = func(
		ctx context.Context,
		_ config.Config,
		_ string,
		_ *db.DB,
		rh config.RemoteHost,
		full bool,
		_ func(syncpkg.Progress),
	) (remotesync.SyncStats, error) {
		return fn(ctx, rh, full)
	}
	t.Cleanup(func() { runRemoteHostSync = originalRunRemoteHostSync })
}

type fakePreparedHTTPRebuild struct {
	options     syncpkg.RebuildOptions
	closed      int
	committed   int
	closeErrors []error
}

func (p *fakePreparedHTTPRebuild) BorrowRebuildOptions(ctx context.Context) (
	syncpkg.RebuildOptions, func(), error,
) {
	return p.options, func() {}, nil
}

func (p *fakePreparedHTTPRebuild) Close() error {
	p.closed++
	if p.closed <= len(p.closeErrors) {
		return p.closeErrors[p.closed-1]
	}
	return nil
}

func (p *fakePreparedHTTPRebuild) Commit() error {
	p.committed++
	return nil
}

func TestPreparedHTTPRebuildLeaseForwardsCommitOnce(t *testing.T) {
	t.Parallel()
	prepared := &fakePreparedHTTPRebuild{}
	lease := &preparedHTTPRebuildLease{prepared: prepared, release: func() {}}
	require.NoError(t, lease.Commit())
	require.NoError(t, lease.Commit())
	assert.Equal(t, 1, prepared.committed)
	assert.Zero(t, prepared.closed, "commit must not infer cleanup")
}

func TestHTTPCoordinatorFailurePrefersContributorOverCleanupHost(t *testing.T) {
	t.Parallel()
	contributorCause := errors.New("alpha contributor failed")
	cleanupCause := errors.New("beta cleanup failed")
	err := errors.Join(
		&syncpkg.RebuildContributorError{
			Contributor: "alpha", Err: contributorCause,
		},
		&remotesync.HostError{
			Host: "beta", Operation: "cleanup", Err: cleanupCause,
		},
	)

	failure, ok := httpCoordinatorFailure([]config.RemoteHost{
		{Host: "alpha", Transport: config.RemoteTransportHTTP},
		{Host: "beta", Transport: config.RemoteTransportHTTP},
	}, err)

	require.True(t, ok)
	assert.Equal(t, "alpha", failure.Host.Host)
	assert.Equal(t, remotesync.FailureSummary(contributorCause), failure.Err)
}

type failingRebuildCleanup struct {
	errors []error
	calls  int
}

type lockOrderCleanupError struct {
	engine       *syncpkg.Engine
	probeEntered chan struct{}
	releaseProbe chan struct{}
	calls        int
}

func (c *lockOrderCleanupError) Error() string { return "pending cleanup" }

func (c *lockOrderCleanupError) RetryCleanup() error {
	c.calls++
	if c.calls == 1 {
		return errors.New("retain pending cleanup")
	}
	return c.engine.RunExclusive(func() error {
		close(c.probeEntered)
		<-c.releaseProbe
		return nil
	})
}

func TestRunRemoteSyncRequestHTTPPathsAcquireCleanupBeforeEngine(t *testing.T) {
	t.Setenv("T3CODE_HOME", t.TempDir())
	f := newSyncRouteFixture(t)
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	owner := &lockOrderCleanupError{
		engine:       engine,
		probeEntered: make(chan struct{}),
		releaseProbe: make(chan struct{}),
	}
	_, seedErr := f.srv.httpRemoteCleanupRegistry.Run(
		func() (remotesync.SyncStats, error) {
			return remotesync.SyncStats{}, owner
		},
	)
	require.Error(t, seedErr)

	var mu stdlibsync.Mutex
	var callbacks []string
	stubRunRemoteHostSync(t, func(
		_ context.Context, rh config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		mu.Lock()
		callbacks = append(callbacks, rh.Host)
		mu.Unlock()
		return remotesync.SyncStats{}, nil
	})
	host := func(name string) config.RemoteHost {
		return config.RemoteHost{Host: name, Transport: config.RemoteTransportHTTP}
	}

	remoteOnlyDone := make(chan remoteSyncResponse, 1)
	go func() {
		remoteOnlyDone <- f.srv.runRemoteSyncRequest(
			t.Context(), f.db, engine,
			remoteSyncRequest{Hosts: []config.RemoteHost{host("remote-only")}}, nil,
		)
	}()

	select {
	case <-owner.probeEntered:
	case <-time.After(time.Second):
		require.FailNow(t, "cleanup retry could not acquire engine")
	}

	includeLocalDone := make(chan remoteSyncResponse, 1)
	go func() {
		includeLocalDone <- f.srv.runRemoteSyncRequest(
			t.Context(), f.db, engine,
			remoteSyncRequest{
				IncludeLocal: true,
				Hosts:        []config.RemoteHost{host("include-local")},
			}, nil,
		)
	}()
	close(owner.releaseProbe)

	for _, done := range []chan remoteSyncResponse{remoteOnlyDone, includeLocalDone} {
		select {
		case response := <-done:
			assert.Empty(t, response.Failures)
		case <-time.After(time.Second):
			require.FailNow(t, "HTTP request did not complete")
		}
	}
	mu.Lock()
	assert.Equal(t, []string{"remote-only", "include-local"}, callbacks)
	mu.Unlock()
}

func (c *failingRebuildCleanup) Close() error {
	c.calls++
	if c.calls <= len(c.errors) {
		return c.errors[c.calls-1]
	}
	return nil
}

func TestRebuildCleanupFailureIsRetainedByHTTPCleanupRegistry(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	cleanup := &failingRebuildCleanup{errors: []error{
		errors.New("deferred close failed"),
		errors.New("immediate retry failed"),
	}}
	registry := remotesync.CleanupRegistry{}

	_, firstErr := registry.Run(func() (remotesync.SyncStats, error) {
		_, err := engine.SyncThenRunWithRebuild(
			t.Context(), true, nil,
			func() (syncpkg.RebuildOptions, syncpkg.RebuildCleanup, error) {
				return syncpkg.RebuildOptions{}, cleanup, nil
			},
			nil,
			func(bool, bool) error { return nil },
		)
		return remotesync.SyncStats{}, err
	})
	require.Error(t, firstErr)
	assert.Equal(t, 2, cleanup.calls,
		"registry must immediately retry the failed deferred close")

	nextRan := false
	_, secondErr := registry.Run(func() (remotesync.SyncStats, error) {
		nextRan = true
		return remotesync.SyncStats{}, nil
	})
	require.NoError(t, secondErr)
	assert.True(t, nextRan)
	assert.Equal(t, 3, cleanup.calls,
		"retained cleanup must finish before the next callback")
}

// Serial: callers replace a package variable every server reads.
func stubPrepareHTTPRebuild(
	t *testing.T,
	fn func(context.Context, []remotesync.RemoteSync) (preparedHTTPRebuild, error),
) {
	t.Helper()
	original := prepareHTTPRebuild
	prepareHTTPRebuild = fn
	t.Cleanup(func() { prepareHTTPRebuild = original })
}

func TestRunRemoteSyncRequestUnifiedHTTPContributorFailurePreservesArchive(t *testing.T) {
	f := newSyncRouteFixture(t)
	f.writeClaudeSession(t, "proj/local.jsonl", "local survives contributor failure")
	assertSessionCount(t, f.db, 0)

	sentinel := errors.New("persist remote cache")
	prepared := &fakePreparedHTTPRebuild{options: syncpkg.RebuildOptions{
		Contributors: []syncpkg.RebuildContributor{{
			Name:      "alpha",
			AfterSync: func(*syncpkg.Engine, *db.DB) error { return sentinel },
		}},
	}}
	stubPrepareHTTPRebuild(t, func(
		_ context.Context, syncs []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		require.Len(t, syncs, 1)
		assert.Equal(t, "alpha", syncs[0].Host)
		assert.Equal(t, remotesync.FullImportExplicit, syncs[0].FullReason)
		return prepared, nil
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			Full: true, IncludeLocal: true,
			Hosts: []config.RemoteHost{
				{Host: "alpha", Transport: config.RemoteTransportHTTP, Token: "secret"},
			},
		}, nil,
	)

	require.Len(t, response.Failures, 1)
	assert.Equal(t, "alpha", response.Failures[0].Host.Host)
	assert.NotContains(t, response.Failures[0].Err, sentinel.Error())
	assert.Equal(t, 1, prepared.closed)
	assertSessionCount(t, f.db, 0)
}

func TestRunRemoteSyncRequestContributorFailurePrecedesRetainedCleanupHost(t *testing.T) {
	f := newSyncRouteFixture(t)
	contributorCause := &remotesync.StatusError{
		Code: http.StatusForbidden, Detail: "private contributor detail",
	}
	cleanupCause := errors.New("beta mirror cleanup failed")
	cleanupErr := &remotesync.HostError{
		Host: "beta", Operation: "cleanup", Err: cleanupCause,
	}
	prepared := &fakePreparedHTTPRebuild{
		options: syncpkg.RebuildOptions{Contributors: []syncpkg.RebuildContributor{{
			Name: "alpha",
			AfterSync: func(*syncpkg.Engine, *db.DB) error {
				return contributorCause
			},
		}}},
		closeErrors: []error{cleanupErr, cleanupErr},
	}
	stubPrepareHTTPRebuild(t, func(
		_ context.Context, syncs []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		require.Len(t, syncs, 2)
		return prepared, nil
	})
	activeCalls := 0
	stubRunRemoteHostSync(t, func(
		context.Context, config.RemoteHost, bool,
	) (remotesync.SyncStats, error) {
		activeCalls++
		return remotesync.SyncStats{}, nil
	})
	httpHost := func(host string) config.RemoteHost {
		return config.RemoteHost{
			Host: host, Transport: config.RemoteTransportHTTP, Token: "secret",
		}
	}

	first := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			Full: true, IncludeLocal: true,
			Hosts: []config.RemoteHost{httpHost("alpha"), httpHost("beta")},
		}, nil,
	)
	require.Len(t, first.Failures, 1)
	assert.Equal(t, "alpha", first.Failures[0].Host.Host)
	assert.Contains(t, first.Failures[0].Err, "403 Forbidden")
	assert.NotContains(t, first.Failures[0].Err, contributorCause.Detail)
	assert.Equal(t, 2, prepared.closed,
		"failed deferred cleanup must be retried and retained")
	assert.Zero(t, activeCalls)

	second := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{Hosts: []config.RemoteHost{httpHost("gamma")}}, nil,
	)
	assert.Empty(t, second.Failures)
	assert.Equal(t, 3, prepared.closed,
		"next request must release retained beta cleanup first")
	assert.Equal(t, 1, activeCalls)
}

func TestRunRemoteSyncRequestUnifiedHTTPUsesMirrorDeltaAndBulkRebuild(t *testing.T) {
	broadcaster := NewBroadcaster(0)
	f := newSyncRouteFixture(t, withBroadcasterForSyncRoutes(broadcaster))
	logs := captureServerLogOutput(t)
	events, unsubscribe := broadcaster.Subscribe()
	t.Cleanup(unsubscribe)
	f.writeClaudeSession(t, "proj/local.jsonl", "unified local")
	remoteDir := filepath.Join(t.TempDir(), "remote-claude")
	remotePath := filepath.Join(remoteDir, "project", "remote.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(remotePath), 0o755))
	require.NoError(t, os.WriteFile(
		remotePath,
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2024-01-01T00:00:00Z", "unified remote").
			String()),
		0o644,
	))
	targets := remotesync.TargetSet{Dirs: map[parser.AgentType][]string{
		parser.AgentClaude: {remoteDir},
	}}
	// Hosts prepare concurrently, so the handler runs on several goroutines.
	var archiveRequests atomic.Int64
	serverErrors := make(chan error, 8)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, strconv.Itoa(remotesync.ProtocolVersion),
			r.Header.Get(remotesync.ProtocolHeader))
		remotesync.SetProtocolHeader(w.Header())
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			if err := json.MarshalWrite(w, targets); err != nil {
				serverErrors <- err
			}
		case "/api/v1/remote-sync/manifest":
			manifest, err := remotesync.BuildManifest(r.Context(), targets)
			if err != nil {
				serverErrors <- err
				http.Error(w, "manifest failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.MarshalWrite(w, manifest); err != nil {
				serverErrors <- err
			}
		case "/api/v1/remote-sync/archive":
			var request remotesync.ArchiveRequest
			if err := json.UnmarshalRead(r.Body, &request); err != nil {
				serverErrors <- err
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			archiveRequests.Add(1)
			w.Header().Set("Content-Type", "application/x-tar")
			var err error
			if request.DeltaFiles == nil {
				err = remotesync.WriteArchive(r.Context(), w, request.TargetSet)
			} else {
				err = remotesync.WriteArchiveFiles(r.Context(),
					w, targets, request.DeltaFiles,
				)
			}
			if err != nil {
				serverErrors <- err
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	hostAlpha := config.RemoteHost{
		Host: "alpha", Transport: config.RemoteTransportHTTP,
		URL: ts.URL, Token: "remote-token",
	}
	hostGamma := config.RemoteHost{
		Host: "gamma", Transport: config.RemoteTransportHTTP,
		URL: ts.URL, Token: "remote-token",
	}

	for range 2 {
		response := f.srv.runRemoteSyncRequest(
			t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
			remoteSyncRequest{
				Full: true, IncludeLocal: true,
				Hosts: []config.RemoteHost{
					hostGamma,
					hostAlpha,
				},
			}, nil,
		)
		assert.Empty(t, response.Failures)
		require.NotNil(t, response.LocalStats)
		assert.False(t, response.LocalStats.Aborted)
		assert.Equal(t, 3, response.LocalStats.Synced)
		select {
		case event := <-events:
			assert.Equal(t, "sync", event.Scope)
		case <-time.After(time.Second):
			require.FailNow(t, "unified rebuild did not emit a sync event")
		}
	}

	assert.Equal(t, int64(2), archiveRequests.Load(),
		"unchanged full rebuild should reuse the prepared mirror")
	assertSessionCount(t, f.db, 3)
	output := logs.String()
	assert.Contains(t, output,
		"remote sync contributors started: hosts=2")
	assert.Contains(t, output,
		"remote sync contributors finished: hosts=2")
	for _, host := range []string{"alpha", "gamma"} {
		assert.Equal(t, 2, strings.Count(output,
			"remote sync host preparation started: host="+host))
		assert.Equal(t, 2, strings.Count(output,
			"remote sync host preparation finished: host="+host))
		assert.Regexp(t, "remote sync host preparation finished: host="+host+
			`[^\n]*duration=[^\n]*outcome=completed`,
			output,
		)
		assert.Equal(t, 2, strings.Count(output,
			"remote sync host started: host="+host+
				" transport=http full=true mode=unified_rebuild"))
		assert.Equal(t, 2, strings.Count(output,
			"remote sync host finished: host="+host+" transport=http"))
		assert.Regexp(t, "remote sync host finished: host="+host+
			` transport=http[^\n]*sessions_synced=1`+
			`[^\n]*sessions_total=1[^\n]*outcome=completed`,
			output,
		)
	}
	assert.Contains(t, output, "aggregate_synced=3")
	assert.NotContains(t, output, "local_synced=")
	select {
	case err := <-serverErrors:
		require.NoError(t, err)
	default:
	}
}

func TestRunRemoteSyncRequestHTTPPreparationFailurePreservesArchive(t *testing.T) {
	f := newSyncRouteFixture(t)
	f.writeClaudeSession(t, "proj/local.jsonl", "must remain outside active db")
	prepared := &fakePreparedHTTPRebuild{}
	remoteCause := &remotesync.StatusError{
		Code: http.StatusForbidden, Detail: "private response body",
	}
	stubPrepareHTTPRebuild(t, func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		return prepared, &remotesync.HostError{
			Host: "alpha", Operation: "prepare", Err: remoteCause,
		}
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			Full: true, IncludeLocal: true,
			Hosts: []config.RemoteHost{
				{Host: "alpha", Transport: config.RemoteTransportHTTP, Token: "secret"},
			},
		}, nil,
	)

	require.Len(t, response.Failures, 1)
	assert.Equal(t, "alpha", response.Failures[0].Host.Host)
	assert.Contains(t, response.Failures[0].Err, "403 Forbidden")
	assert.NotContains(t, response.Failures[0].Err, remoteCause.Detail)
	assert.Equal(t, 1, prepared.closed)
	assertSessionCount(t, f.db, 0)
}

func TestRunRemoteSyncRequestFullNamesUnreadableFile(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		cleanup, attached, noRetry bool
	}{
		{name: "file only"},
		{name: "no retry callback", noRetry: true},
		{name: "host cleanup fails", cleanup: true},
		{name: "attached archive fails", attached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			f := newSyncRouteFixture(t, withDisabledAgents(nil, map[parser.AgentType][]string{parser.AgentGemini: {root}}))
			f.writeClaudeSession(t, "proj/local.jsonl", "keep this session")
			path := filepath.Join(root, "tmp", "project", "chats", "session-cut.json")
			dbtest.WriteTestFile(t, path, []byte(`{"sessionId":"cut",`))
			cfg := syncpkg.EngineConfig{
				AgentDirs: f.srv.ingestionConfig().AgentDirs,
				Machine:   "local",
			}
			if !tc.noRetry {
				cfg.OnRebuildDeferred = func(syncpkg.WatchBatch) bool { return true }
			}
			engine := syncpkg.NewEngine(t.Context(), f.db, cfg)
			prepared := &fakePreparedHTTPRebuild{}
			if tc.cleanup {
				prepared.closeErrors = []error{&remotesync.HostError{Host: "alpha", Operation: "cleanup", Err: errors.New("unlock failed")}}
			}
			if tc.attached {
				f.srv.cfg.ArchiveSources = []config.ArchiveSource{{Name: "missing", Directory: filepath.Join(f.dir, "missing")}}
			}
			stubPrepareHTTPRebuild(t, func(context.Context, []remotesync.RemoteSync) (preparedHTTPRebuild, error) {
				return prepared, nil
			})

			response := f.srv.runRemoteSyncRequest(
				t.Context(), f.db, engine,
				remoteSyncRequest{
					Full: true, IncludeLocal: true,
					Hosts: []config.RemoteHost{{Host: "alpha", Transport: config.RemoteTransportHTTP, Token: "secret"}},
				}, nil,
			)

			require.NotNil(t, response.LocalStats)
			require.True(t, response.LocalStats.ArchiveRebuilt)
			require.Equal(t, !tc.noRetry, response.LocalStats.ProcessingCompleteOrRetrying())
			assert.Contains(t, response.Error, "the archive was rebuilt with 1 failure: invalid Gemini session in "+path)
			if tc.cleanup {
				require.Len(t, response.Failures, 1)
				assert.Equal(t, "alpha", response.Failures[0].Host.Host)
			} else {
				assert.Empty(t, response.Failures)
			}
			assert.Equal(t, tc.attached, strings.Contains(response.Error, "local sync failed"), response.Error)
		})
	}
}

func TestRunRemoteSyncRequestAbortedUnifiedRebuildReturnsTopLevelError(t *testing.T) {
	f := newSyncRouteFixture(t)
	missingPath := filepath.Join(f.dir, "missing.jsonl")
	require.NoError(t, f.db.UpsertSession(t.Context(), db.Session{
		ID: "preserved-old-session", Agent: "claude", Machine: "local",
		Project: "preserved", FilePath: &missingPath, MessageCount: 1,
	}))
	stubPrepareHTTPRebuild(t, func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		return &fakePreparedHTTPRebuild{}, nil
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			Full: true, IncludeLocal: true,
			Hosts: []config.RemoteHost{
				{Host: "alpha", Transport: config.RemoteTransportHTTP, Token: "secret"},
			},
		}, nil,
	)

	require.NotNil(t, response.LocalStats)
	assert.True(t, response.LocalStats.Aborted)
	assert.Equal(t, "unified local and HTTP rebuild aborted", response.Error)
	assert.Empty(t, response.Failures,
		"an aggregate rebuild abort is not a host failure")
	preserved, err := f.db.GetSession(t.Context(), "preserved-old-session")
	require.NoError(t, err)
	assert.NotNil(t, preserved)
}

func TestRemoteSyncTopLevelErrorDoesNotMislabelLocalFailure(t *testing.T) {
	stats := syncpkg.SyncStats{Failed: 1, FileFailure: "session.jsonl: permission denied"}
	cleanupErr := &remotesync.HostError{Host: "alpha", Operation: "cleanup", Err: errors.New("mirror unlock failed")}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("private local FTS failure"), "local sync failed"},
		{stats.ProcessingError(), "local sync processing incomplete (first failed file: session.jsonl: permission denied)"},
	} {
		assert.Equal(t, tc.want, remoteSyncTopLevelError(errors.Join(tc.err, cleanupErr)))
	}
}

func TestRemoteSyncTopLevelErrorReportsPendingCleanupBeforeWrappedCause(t *testing.T) {
	t.Parallel()
	err := &remotesync.PendingCleanupError{Err: &remotesync.StatusError{
		Code: http.StatusForbidden, Detail: "private retained body",
	}}

	got := remoteSyncTopLevelError(err)

	assert.Equal(t, "remote sync blocked: cleanup from an earlier sync still owns resources",
		got,
	)
	assert.NotContains(t, got, "403")
	assert.NotContains(t, got, "private")
}

func TestRunRemoteSyncRequestCanceledRebuildReportsCancellation(t *testing.T) {
	f := newSyncRouteFixture(t)
	logs := captureServerLogOutput(t)
	stubPrepareHTTPRebuild(t, func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		return &fakePreparedHTTPRebuild{}, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	response := f.srv.runRemoteSyncRequest(
		ctx, f.db, f.srv.syncEngineForLocal(ctx, f.db),
		remoteSyncRequest{
			Full: true, IncludeLocal: true,
			Hosts: []config.RemoteHost{{
				Host: "alpha", Transport: config.RemoteTransportHTTP, Token: "secret",
			}},
		}, nil,
	)

	require.NotNil(t, response.LocalStats)
	assert.True(t, response.LocalStats.Aborted)
	assert.Equal(t, context.Canceled.Error(), response.Error)
	assert.NotEqual(t, syncpkg.ErrUnifiedRebuildAborted.Error(), response.Error)
	assert.Empty(t, response.Failures)
	output := logs.String()
	assert.Contains(t, output,
		"remote sync request started: include_local=true full=true hosts=1")
	assert.Contains(t, output, "remote sync request finished: include_local=true full=true")
	assert.Contains(t, output, "duration=")
	assert.Contains(t, output, "outcome=canceled")
	assert.Contains(t, output, "error=\"context canceled\"")
	assert.NotContains(t, output, "secret")
}

func TestRunRemoteSyncRequestLogsPerHostLifecycle(t *testing.T) {
	f := newSyncRouteFixture(t)
	logs := captureServerLogOutput(t)
	privateURL := "http://example.invalid/private/archive?token=secret-token"
	// Provisioning runs first on every SSH sync. Its failures carry their own
	// summary so the user sees the remedy.
	provisionErr := &sshremote.ProvisionError{Err: errors.New(
		"no agentsview release matches this build (dev) for remote platform " +
			"linux/arm64; install agentsview on the remote or sync from a release build")}
	provisionSummary := provisionErr.FailureSummary()
	stubRunRemoteHostSync(t, func(
		_ context.Context, rh config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		switch rh.Host {
		case "alpha":
			return remotesync.SyncStats{
				SessionsSynced: 3, SessionsTotal: 5, Skipped: 1,
			}, nil
		case "beta":
			return remotesync.SyncStats{}, provisionErr
		default:
			return remotesync.SyncStats{}, &url.Error{
				Op: "Get", URL: privateURL, Err: errors.New("private response"),
			}
		}
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			Full: true,
			Hosts: []config.RemoteHost{
				{Host: "alpha", Transport: config.RemoteTransportHTTP, Token: "secret-token"},
				{Host: "beta", Transport: config.RemoteTransportSSH},
				{Host: "gamma", Transport: config.RemoteTransportHTTP, Token: "secret-token"},
			},
		}, nil,
	)

	require.Empty(t, response.Error)
	require.Len(t, response.Failures, 2)
	assert.Equal(t, "beta", response.Failures[0].Host.Host)
	assert.Equal(t, provisionSummary, response.Failures[0].Err)
	assert.Contains(t, response.Failures[0].Err, "install agentsview on the remote")
	assert.Equal(t, "gamma", response.Failures[1].Host.Host)
	assert.Equal(t, "remote sync failed", response.Failures[1].Err)
	output := logs.String()
	assert.Contains(t, output,
		"remote sync host started: host=alpha transport=http full=true")
	assert.Contains(t, output,
		"remote sync host finished: host=alpha transport=http")
	assert.Contains(t, output, "sessions_synced=3")
	assert.Contains(t, output, "outcome=completed")
	assert.Contains(t, output,
		"remote sync host started: host=beta transport=ssh full=true")
	assert.Regexp(t, `remote sync host finished: host=beta transport=ssh[^\n]*`+
		`outcome=failed error="`+regexp.QuoteMeta(provisionSummary)+`"`, output)
	assert.Regexp(t, `remote sync host finished: host=gamma transport=http[^\n]*`+
		`outcome=failed error="remote sync failed"`, output)
	assert.NotContains(t, output, "HTTP remote sync failed")
	assert.NotContains(t, output, privateURL)
	assert.NotContains(t, output, "secret-token")
}

func TestRunRemoteSyncRequestLogsRemoteOnlyAggregateStats(t *testing.T) {
	f := newSyncRouteFixture(t)
	logs := captureServerLogOutput(t)
	stubRunRemoteHostSync(t, func(
		_ context.Context, _ config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{
			SessionsSynced: 3, SessionsTotal: 5, Skipped: 1, Failed: 1,
		}, nil
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			Hosts: []config.RemoteHost{{
				Host: "alpha", Transport: config.RemoteTransportHTTP,
			}},
		}, nil,
	)

	require.Empty(t, response.Error)
	output := logs.String()
	assert.Contains(t, output,
		"aggregate_synced=3 aggregate_total=5 aggregate_skipped=1 aggregate_failed=1")
}

func TestRunRemoteSyncRequestCombinesRemoteAggregateStats(t *testing.T) {
	f := newSyncRouteFixture(t)
	logs := captureServerLogOutput(t)
	stubRunRemoteHostSync(t, func(
		_ context.Context, rh config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		if rh.Host == "alpha" {
			return remotesync.SyncStats{
				SessionsSynced: 2, SessionsTotal: 3, Skipped: 1,
			}, nil
		}
		assert.Equal(t, "beta", rh.Host)
		return remotesync.SyncStats{
			SessionsSynced: 4, SessionsTotal: 5, Skipped: 2, Failed: 1,
		}, nil
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			Hosts: []config.RemoteHost{
				{Host: "alpha", Transport: config.RemoteTransportHTTP},
				{Host: "beta"},
			},
		}, nil,
	)

	require.Empty(t, response.Error)
	output := logs.String()
	assert.Contains(t, output,
		"aggregate_synced=6 aggregate_total=8 aggregate_skipped=3 aggregate_failed=1")
}

func TestRunRemoteSyncRequestSanitizesWrappedContextErrors(t *testing.T) {
	tests := []struct {
		name  string
		cause error
	}{
		{name: "canceled", cause: context.Canceled},
		{name: "deadline", cause: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSyncRouteFixture(t)
			privateURL := "http://example.invalid/private/archive?token=secret-token"
			stubPrepareHTTPRebuild(t, func(
				context.Context, []remotesync.RemoteSync,
			) (preparedHTTPRebuild, error) {
				return nil, &url.Error{
					Op: "Get", URL: privateURL, Err: tt.cause,
				}
			})

			response := f.srv.runRemoteSyncRequest(
				t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
				remoteSyncRequest{
					Full: true, IncludeLocal: true,
					Hosts: []config.RemoteHost{{
						Host: "alpha", Transport: config.RemoteTransportHTTP,
						Token: "configured-token",
					}},
				}, nil,
			)

			assert.Equal(t, tt.cause.Error(), response.Error)
			assert.NotContains(t, response.Error, privateURL)
			assert.NotContains(t, response.Error, "secret-token")
			assert.NotContains(t, response.Error, "/private/archive")
			assert.Empty(t, response.Failures)
		})
	}
}

func TestRunRemoteSyncRequestRemoteOnlyKeepsActiveHTTPPath(t *testing.T) {
	f := newSyncRouteFixture(t)
	prepareCalls := 0
	stubPrepareHTTPRebuild(t, func(
		_ context.Context, syncs []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		require.Len(t, syncs, 1)
		assert.Equal(t, remotesync.FullImportDataRebuild, syncs[0].FullReason)
		prepareCalls++
		return &fakePreparedHTTPRebuild{}, nil
	})
	activeCalls := 0
	stubRunRemoteHostSync(t, func(
		_ context.Context, rh config.RemoteHost, full bool,
	) (remotesync.SyncStats, error) {
		activeCalls++
		assert.Equal(t, "alpha", rh.Host)
		assert.True(t, full)
		return remotesync.SyncStats{}, nil
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{Full: true, Hosts: []config.RemoteHost{{
			Host: "alpha", Transport: config.RemoteTransportHTTP,
		}}}, nil,
	)

	assert.Empty(t, response.Failures)
	assert.Zero(t, prepareCalls)
	assert.Equal(t, 1, activeCalls)
}

func TestPrepareHTTPRebuildOmitsOfflineHost(t *testing.T) {
	t.Parallel()
	var progress []syncpkg.Progress
	prepared, err := prepareHTTPRebuild(
		t.Context(), []remotesync.RemoteSync{{
			Host: "offline",
			Source: remotesync.HTTPSource{
				URL: "http://offline.invalid",
				Client: &http.Client{
					Transport: offlineRemoteTransport{},
				},
			},
			Progress: func(p syncpkg.Progress) {
				progress = append(progress, p)
			},
		}},
	)

	require.NoError(t, err)
	require.NotNil(t, prepared)
	options, release, err := prepared.BorrowRebuildOptions(t.Context())
	require.NoError(t, err)
	assert.Empty(t, options.Contributors)
	assert.Equal(t, []string{"offline~"},
		options.UnavailableContributorIDPrefixes)
	release()
	require.NoError(t, prepared.Close())
	assert.Contains(t, progress, syncpkg.Progress{
		Detail: "Skipped offline remote host offline",
	})
}

func TestRunRemoteSyncRequestRebuildContinuesAfterDNSFailure(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		name := "explicit"
		if automatic {
			name = "data-version-upgrade"
		}
		t.Run(name, func(t *testing.T) {
			var opts []syncRouteFixtureOption
			if automatic {
				opts = append(opts, withStaleDB())
			}
			f := newSyncRouteFixture(t, opts...)
			f.writeClaudeSession(t, "proj/local.jsonl", "fresh local session")
			missingPath := filepath.Join(f.dir, "offline.jsonl")
			require.NoError(t, f.db.UpsertSession(t.Context(), db.Session{
				ID: "offline~session", Agent: "claude", Machine: "offline",
				Project: "archive", FilePath: &missingPath, MessageCount: 1,
			}))

			prepare := prepareHTTPRebuild
			stubPrepareHTTPRebuild(t, func(
				ctx context.Context, syncs []remotesync.RemoteSync,
			) (preparedHTTPRebuild, error) {
				require.Len(t, syncs, 1)
				for i := range syncs {
					source, ok := syncs[i].Source.(remotesync.HTTPSource)
					require.True(t, ok, "expected an HTTP source")
					source.Client = &http.Client{Transport: offlineRemoteTransport{
						err: &net.DNSError{Err: "no such host", Name: "offline.invalid", IsNotFound: true},
					}}
					syncs[i].Source = source
				}
				return prepare(ctx, syncs)
			})
			var progress []syncpkg.Progress
			response := f.srv.runRemoteSyncRequest(
				t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
				remoteSyncRequest{
					Full: !automatic, IncludeLocal: true,
					Hosts: []config.RemoteHost{{
						Host: "offline", URL: "http://offline.invalid", Token: "token",
					}},
				}, func(p syncpkg.Progress) { progress = append(progress, p) },
			)

			require.Empty(t, response.Error)
			require.Empty(t, response.Failures)
			require.NotNil(t, response.LocalStats)
			assert.False(t, response.LocalStats.Aborted)
			assert.False(t, f.db.NeedsResync())
			local, err := f.db.GetSession(t.Context(), "local")
			require.NoError(t, err)
			require.NotNil(t, local, "local imports must proceed when the remote cannot resolve")
			assert.Equal(t, "fresh local session", *local.FirstMessage)
			preserved, err := f.db.GetSession(t.Context(), "offline~session")
			require.NoError(t, err)
			assert.NotNil(t, preserved, "offline remote history must survive the rebuild")
			assert.Contains(t, progress, syncpkg.Progress{Detail: "Skipped offline remote host offline"})
		})
	}
}

func TestRunRemoteSyncRequestMissingArchiveVault(t *testing.T) {
	f := newSyncRouteFixture(t)
	dir := t.TempDir()
	dbtest.WriteTestFile(t, filepath.Join(dir, "sessions.db"), nil)
	f.srv.cfg.ArchiveSources = []config.ArchiveSource{{Name: "retired", Directory: dir}}
	stubRunRemoteHostSync(t, func(context.Context, config.RemoteHost, bool) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{}, &remotesync.StatusError{Code: http.StatusForbidden, Detail: "private response body"}
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{IncludeLocal: true, Hosts: []config.RemoteHost{{Host: "alpha", Transport: config.RemoteTransportHTTP}}}, nil,
	)

	assert.Contains(t, response.Error, `archive source "retired"`)
	assert.Contains(t, response.Error, "agentsview archive capture")
	assert.NotContains(t, response.Error, "private response body")
	require.Len(t, response.Failures, 1)
}

func TestRunRemoteSyncRequestIncrementalKeepsActiveHTTPPath(t *testing.T) {
	f := newSyncRouteFixture(t)
	prepareCalls := 0
	stubPrepareHTTPRebuild(t, func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		prepareCalls++
		return &fakePreparedHTTPRebuild{}, nil
	})
	activeCalls := 0
	stubRunRemoteHostSync(t, func(
		_ context.Context, _ config.RemoteHost, full bool,
	) (remotesync.SyncStats, error) {
		activeCalls++
		assert.False(t, full)
		return remotesync.SyncStats{}, nil
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{IncludeLocal: true, Hosts: []config.RemoteHost{{
			Host: "alpha", Transport: config.RemoteTransportHTTP,
		}}}, nil,
	)

	assert.Empty(t, response.Failures)
	assert.Zero(t, prepareCalls)
	assert.Equal(t, 1, activeCalls)
}

func TestRunRemoteSyncRequestConfiguredSkipsOfflineHTTPHost(t *testing.T) {
	f := newSyncRouteFixture(t)
	var calls []string
	stubRunRemoteHostSync(t, func(
		_ context.Context, rh config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		calls = append(calls, rh.Host)
		if rh.Host == "offline" {
			return remotesync.SyncStats{}, syscall.ETIMEDOUT
		}
		return remotesync.SyncStats{SessionsSynced: 1}, nil
	})
	var progress []syncpkg.Progress

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			IncludeLocal: true,
			Hosts: []config.RemoteHost{
				{Host: "offline", Transport: config.RemoteTransportHTTP},
				{Host: "reachable", Transport: config.RemoteTransportHTTP},
			},
		},
		func(p syncpkg.Progress) { progress = append(progress, p) },
	)

	require.NotNil(t, response.LocalStats)
	assert.Empty(t, response.Error)
	assert.Empty(t, response.Failures)
	assert.Equal(t, []string{"offline", "reachable"}, calls)
	assert.Contains(t, progress, syncpkg.Progress{
		Detail: "Skipped offline remote host offline",
	})
}

func TestRunRemoteSyncRequestExplicitHostKeepsOfflineFailure(t *testing.T) {
	f := newSyncRouteFixture(t)
	stubRunRemoteHostSync(t, func(
		context.Context, config.RemoteHost, bool,
	) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{}, syscall.ETIMEDOUT
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{Hosts: []config.RemoteHost{{
			Host: "offline", Transport: config.RemoteTransportHTTP,
		}}}, nil,
	)

	assert.Empty(t, response.Error)
	require.Len(t, response.Failures, 1)
	assert.Equal(t, "offline", response.Failures[0].Host.Host)
	assert.Contains(t, response.Failures[0].Err, "connection timed out")
}

func TestRunRemoteSyncRequestAttributesOuterOwnedHTTPCleanup(t *testing.T) {
	for _, includeLocal := range []bool{false, true} {
		name := "remote-only"
		if includeLocal {
			name = "include-local"
		}
		t.Run(name, func(t *testing.T) {
			f := newSyncRouteFixture(t)
			owner := &serverHTTPCleanupError{
				cause: errors.New("active HTTP import failed"),
				results: []error{
					errors.New("cleanup still holds mirror"),
					nil,
				},
			}
			stubRunRemoteHostSync(t, func(
				_ context.Context, rh config.RemoteHost, _ bool,
			) (remotesync.SyncStats, error) {
				assert.Equal(t, "alpha", rh.Host)
				return remotesync.SyncStats{}, owner
			})

			response := f.srv.runRemoteSyncRequest(
				t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
				remoteSyncRequest{
					IncludeLocal: includeLocal,
					Hosts: []config.RemoteHost{{
						Host: "alpha", Transport: config.RemoteTransportHTTP,
					}},
				}, nil,
			)

			assert.Empty(t, response.Error,
				"an HTTP host cleanup failure is not a local sync failure")
			require.Len(t, response.Failures, 1,
				"the outer coordinator reports the host exactly once")
			assert.Equal(t, "alpha", response.Failures[0].Host.Host)
			assert.NotEmpty(t, response.Failures[0].Err)
			assert.Equal(t, 1, owner.retries)
		})
	}
}

func TestRunRemoteSyncRequestIncrementalRetainsActiveHTTPCleanup(t *testing.T) {
	f := newSyncRouteFixture(t)
	owner := &serverHTTPCleanupError{
		cause: errors.New("active HTTP import failed"),
		results: []error{
			errors.New("cleanup still holds mirror"),
			errors.New("cleanup still blocks next request"),
			nil,
		},
	}
	var callbacks []string
	stubRunRemoteHostSync(t, func(
		_ context.Context, rh config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		callbacks = append(callbacks, rh.Host)
		if rh.Host == "alpha" {
			return remotesync.SyncStats{}, owner
		}
		return remotesync.SyncStats{SessionsSynced: 1}, nil
	})
	httpHost := func(host string) config.RemoteHost {
		return config.RemoteHost{Host: host, Transport: config.RemoteTransportHTTP}
	}

	first := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			IncludeLocal: true, Hosts: []config.RemoteHost{httpHost("alpha"), httpHost("beta")},
		}, nil,
	)
	require.Len(t, first.Failures, 1)
	assert.Equal(t, []string{"alpha"}, callbacks)
	assert.Equal(t, 1, owner.retries)

	second := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			IncludeLocal: true, Hosts: []config.RemoteHost{httpHost("gamma")},
		}, nil,
	)
	assert.Empty(t, second.Failures)
	assert.Equal(t, "remote sync blocked: cleanup from an earlier sync still owns resources", second.Error)
	assert.Equal(t, []string{"alpha"}, callbacks)
	assert.Equal(t, 2, owner.retries)

	third := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			IncludeLocal: true, Hosts: []config.RemoteHost{httpHost("delta")},
		}, nil,
	)
	assert.Empty(t, third.Error)
	assert.Empty(t, third.Failures)
	assert.Equal(t, []string{"alpha", "delta"}, callbacks)
	assert.Equal(t, 3, owner.retries)
}

func TestRunRemoteSyncRequestAutomaticResyncUsesUnifiedHTTPPath(t *testing.T) {
	f := newSyncRouteFixture(t, withStaleDB())
	f.writeClaudeSession(t, "proj/local.jsonl", "automatic unified rebuild")
	prepareCalls := 0
	stubPrepareHTTPRebuild(t, func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		prepareCalls++
		return &fakePreparedHTTPRebuild{}, nil
	})
	activeHTTPCalls := 0
	stubRunRemoteHostSync(t, func(
		context.Context, config.RemoteHost, bool,
	) (remotesync.SyncStats, error) {
		activeHTTPCalls++
		return remotesync.SyncStats{}, nil
	})

	response := f.srv.runRemoteSyncRequest(
		t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db),
		remoteSyncRequest{
			IncludeLocal: true,
			Hosts: []config.RemoteHost{
				{Host: "alpha", Transport: config.RemoteTransportHTTP, Token: "secret"},
			},
		}, nil,
	)

	assert.Empty(t, response.Failures)
	assert.Equal(t, 1, prepareCalls)
	assert.Zero(t, activeHTTPCalls)
	assert.False(t, f.db.NeedsResync())
}

func TestSyncEngineForLocalReusesNoSyncEngineConcurrently(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)

	srv := New(config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		DBPath:       dbPath,
		WriteTimeout: 30 * time.Second,
	}, database, nil)

	const workers = 8
	engines := make([]*syncpkg.Engine, workers)
	var wg stdlibsync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func() {
			defer wg.Done()
			engines[i] = srv.syncEngineForLocal(t.Context(), database)
		}()
	}
	wg.Wait()

	require.NotNil(t, engines[0])
	for _, engine := range engines[1:] {
		assert.Same(t, engines[0], engine)
	}
}

func TestArchiveMaintenanceNoSyncSharesBarrier(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*Server, context.Context, func() error) error
	}{
		{"foreground", (*Server).tryArchiveWrite},
		{"background", (*Server).SerializeArchiveWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSyncRouteFixture(t)
			t.Cleanup(func() { require.NoError(t, f.srv.Shutdown(t.Context())) })
			started := make(chan struct{})
			unblock := make(chan struct{})
			release := stdlibsync.OnceFunc(func() { close(unblock) })
			done := make(chan error, 1)
			go func() {
				done <- tc.run(f.srv, t.Context(), func() error {
					close(started)
					<-unblock
					return nil
				})
			}()
			t.Cleanup(func() {
				release()
				require.NoError(t, <-done)
			})
			<-started

			for _, request := range []struct {
				path string
				body map[string]any
			}{
				{"/api/v1/data/compact", map[string]any{}},
				{"/api/v1/data/strip-images", map[string]any{"confirmed": true}},
			} {
				payload, err := json.Marshal(request.body)
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, request.path, bytes.NewReader(payload))
				req.Host = "127.0.0.1:0"
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("Origin", "http://127.0.0.1:0")
				req.Header.Set("Content-Type", "application/json")
				response := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					w := httptest.NewRecorder()
					f.handler.ServeHTTP(w, req)
					response <- w
				}()
				select {
				case w := <-response:
					assert.Equal(t, http.StatusConflict, w.Code, "%s: %s", request.path, w.Body.String())
				case <-time.After(5 * time.Second):
					release()
					<-response
					require.FailNow(t, request.path+" waited for maintenance instead of returning a conflict")
				}
			}
		})
	}
}

func TestSyncEngineForLocalCarriesUsageOnlyStoragePolicy(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t, withUsageOnlyStorage())
	f.writeClaudeSession(t, "proj/private.jsonl", "private prompt")

	stats := f.srv.syncEngineForLocal(t.Context(), f.db).SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)

	page, err := f.db.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Nil(t, page.Sessions[0].FirstMessage)

	messages, err := f.db.GetAllMessages(t.Context(), page.Sessions[0].ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "user", messages[0].Role)
	for _, message := range messages {
		assert.Empty(t, message.Content)
		assert.Empty(t, message.ThinkingText)
		assert.Empty(t, message.ToolCalls)
		assert.Empty(t, message.ToolResults)
	}
}

func TestChangedPathFailureInSyncStatus(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	f := newSyncRouteFixture(t, withDisabledAgents(nil, map[parser.AgentType][]string{parser.AgentGemini: {root}}))
	path := filepath.Join(root, "tmp", "project", "chats", "session-cut.json")
	dbtest.WriteTestFile(t, path, []byte(`{"sessionId":"cut",`))
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	err := engine.SyncPathsContext(t.Context(), []string{path})
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, "invalid Gemini session")
	require.ErrorContains(t, err, "1 source or archive failure (first failed file: ")
	out, err := f.srv.humaSyncStatus(t.Context(), &emptyInput{})
	require.NoError(t, err)
	require.NotNil(t, out.Body.Stats)
	require.Contains(t, out.Body.Stats.Warnings, "first failed file: "+engine.LastSyncStats().FileFailure)
}

func TestHumaSyncStatusUsesExistingOnDemandEngine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)

	srv := New(config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		DBPath:       dbPath,
		WriteTimeout: 30 * time.Second,
	}, database, nil)
	engine := srv.syncEngineForLocal(t.Context(), database)
	out, err := srv.humaSyncStatus(t.Context(), &emptyInput{})
	require.NoError(t, err)
	assert.False(t, out.Body.StartupPending)
	engine.SyncAll(t.Context(), nil)

	out, err = srv.humaSyncStatus(t.Context(), &emptyInput{})

	require.NoError(t, err)
	require.NotNil(t, out.Body.Stats)
	assert.Equal(t, engine.LastSyncStats(), *out.Body.Stats)
}

func TestScopedUpgradeQueryErrorKeepsFreshnessWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	srv := New(config.Config{
		Host:         "127.0.0.1",
		Port:         0,
		DataDir:      dir,
		DBPath:       dbPath,
		WriteTimeout: 30 * time.Second,
	}, database, nil)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	status, err := srv.humaSyncStatus(ctx, &emptyInput{})
	require.NoError(t, err)
	assert.True(t, status.Body.UpgradePending,
		"a failed marker query must not report the archive as current")

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sessions", nil)
	recorder := httptest.NewRecorder()
	srv.archiveStaleMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(recorder, req)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "true", recorder.Header().Get(apiclient.ArchiveStaleHeader))
}

type pendingRouteIngestion struct {
	engine       *syncpkg.Engine
	path         string
	refreshedIDs []string
}

func (i *pendingRouteIngestion) EnsureFresh(ctx context.Context) bool {
	return i.engine.SyncPathsContext(ctx, []string{i.path}) == nil
}

func (i *pendingRouteIngestion) RefreshSessionDuringStartupCatchup(_ context.Context, sessionID string) {
	i.refreshedIDs = append(i.refreshedIDs, sessionID)
}

func (*pendingRouteIngestion) QueueRestoredSession(context.Context, string) {}

func (i *pendingRouteIngestion) Pending() bool { return true }

func (i *pendingRouteIngestion) FlushChanges(context.Context) (bool, error) {
	return false, nil
}

func TestScopedUpgradePendingAllowsReadCatchup(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	firstPath := f.writeClaudeTranscript(t, "proj/first-session.jsonl", testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-01-01T00:00:00Z", "first session").
		AddClaudeAssistant("2026-01-01T00:00:01Z", "reply").
		AddClaudeUser("2026-01-01T00:00:02Z", "follow up").String())
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	ingestion := &pendingRouteIngestion{engine: engine, path: firstPath}
	f.srv.ingestionFreshness = ingestion
	w := serveJSON(t, f.handler, http.MethodGet, "/api/v1/sessions", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "first-session")
	page, err := f.db.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	sessionID := page.Sessions[0].ID
	w = serveJSON(t, f.handler, http.MethodGet,
		"/api/v1/sessions/"+url.PathEscape(sessionID)+"/messages", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, []string{sessionID}, ingestion.refreshedIDs)

	path := f.writeClaudeTranscript(t, "proj/new-session.jsonl", testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-01-01T00:00:00Z", "new session after idle").
		AddClaudeAssistant("2026-01-01T00:00:01Z", "reply").
		AddClaudeUser("2026-01-01T00:00:02Z", "follow up").String())
	require.NoError(t, f.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	ingestion.path = path

	w = serveJSON(t, f.handler, http.MethodGet, "/api/v1/sessions", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "true", w.Header().Get(apiclient.ArchiveStaleHeader))
	assert.Contains(t, w.Body.String(), "new-session")
}

func TestSessionSyncUnreadableFile(t *testing.T) {
	t.Parallel()
	if os.Geteuid() <= 0 {
		t.Skip("requires an unprivileged Unix reader")
	}
	f := newSyncRouteFixture(t)
	path := f.writeClaudeSession(t, "demo/example.jsonl", "hello")
	require.NoError(t, os.Chmod(path, 0))
	w := postSessionSync(t, f.handler, path)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "open "+path+": permission denied")
	require.Equal(t, 1, strings.Count(w.Body.String(), path))
}

func TestScopedUpgradeSessionSyncRejectsWriterHandoff(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	path := f.writeClaudeSession(t, "proj/session.jsonl", "session during upgrade")
	require.NoError(t, f.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	require.NoError(t, f.db.CloseWriter())
	t.Cleanup(func() { require.NoError(t, f.db.ReopenWriter()) })
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	f.srv.engine = engine
	f.srv.sessions = service.NewDirectBackend(f.db, engine)
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- engine.RunExclusive(func() error { close(locked); <-release; return nil })
	}()
	<-locked
	payload, err := json.Marshal(service.SyncInput{Path: path})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sessions/sync", bytes.NewReader(payload))
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Header.Set("Content-Type", "application/json")
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, req)
		response <- w
	}()
	var w *httptest.ResponseRecorder
	select {
	case w = <-response:
	case <-time.After(time.Second):
	}
	close(release)
	require.NoError(t, <-done)
	if w == nil {
		<-response
		require.FailNow(t, "session sync waited for the worker instead of rejecting the request")
	}
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	assert.Equal(t, writerClosedRetryAfterSeconds, w.Header().Get("Retry-After"))
}

func TestScopedUpgradeDiagnosticRejectsWriterHandoff(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	require.NoError(t, f.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	require.NoError(t, f.db.CloseWriter())
	t.Cleanup(func() {
		if f.db.WriterClosed() {
			require.NoError(t, f.db.ReopenWriter())
		}
	})
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	f.srv.engine = engine
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- engine.RunExclusive(func() error { close(locked); <-release; return nil })
	}()
	<-locked
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/diagnostics", strings.NewReader(`{"id":"123e4567-e89b-42d3-a456-426614174000","source":"worker","message":"launch failed"}`))
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Header.Set("Content-Type", "application/json")
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, req)
		response <- w
	}()
	var w *httptest.ResponseRecorder
	select {
	case w = <-response:
	case <-time.After(time.Second):
	}
	close(release)
	require.NoError(t, <-done)
	if w == nil {
		<-response
		require.FailNow(t, "diagnostic write waited for the worker instead of rejecting the request")
	}
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	assert.Equal(t, writerClosedRetryAfterSeconds, w.Header().Get("Retry-After"))
	require.NoError(t, f.db.ReopenWriter())
	w = serveJSON(t, f.handler, http.MethodPost, "/api/v1/diagnostics", map[string]any{
		"id": "123e4567-e89b-42d3-a456-426614174000", "source": "worker", "message": "launch failed",
	})
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestHumaSyncSessionLocalNoSyncUsesOnDemandEngine(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	sessionPath := f.writeClaudeSession(t, "proj/session.jsonl", "no sync route")
	w := postSessionSync(t, f.handler, sessionPath)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	detail := decodeRecorder[service.SessionDetail](t, w)
	assert.Equal(t, "claude", detail.Agent)
	assertFirstMessageContains(t, detail.FirstMessage, "no sync route")
}

func TestHumaSyncSessionRemoteID(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	const id = "devbox~codex:cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	path := "devbox:/archive/session.jsonl"
	require.NoError(t, f.db.UpsertSession(t.Context(), db.Session{ID: id, Agent: "codex", Machine: "devbox", Project: "archived", FilePath: &path}))
	ts := httptest.NewUnstartedServer(nil)
	f.srv.SetPort(ts.Listener.Addr().(*net.TCPAddr).Port)
	ts.Config.Handler = f.srv.Handler()
	ts.Start()
	t.Cleanup(ts.Close)

	_, err := servicehttp.NewHTTPBackend(ts.URL, "", false, "").Sync(t.Context(), service.SyncInput{ID: id})
	require.ErrorContains(t, err, "agentsview source sync --host devbox")
	assert.ErrorContains(t, err, "HTTP 409")
}

// Sync by an ID the archive hasn't stored leaves a --no-sync archive
// unchanged and answers 409 with code session_not_found.
func TestHumaSyncSessionUnindexedID(t *testing.T) {
	t.Parallel()
	const id = "4d5e6f7a-8b9c-4d0e-8f1a-3b4c5d6e7f80"
	f := newSyncRouteFixture(t, func(c *syncRouteFixtureConfig) { c.noSync = true })
	f.writeClaudeSession(t, "proj/"+id+".jsonl", "started minutes ago")

	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sessions/sync", service.SyncInput{ID: id})
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"`+service.SessionNotFoundCode+`"`)
	stored, err := f.db.GetSession(t.Context(), id)
	require.NoError(t, err)
	assert.Nil(t, stored)
}

func TestHumaSyncSessionRouteIsNotWriteTimeoutWrapped(t *testing.T) {
	t.Parallel()
	srv := testServer(
		t, 10*time.Millisecond, //nolint:kennlint // deadlinetest: absence check; the unwrapped sync route must outlive the configured write deadline
		withHandlerDelay(100*time.Millisecond),
	)
	w := serveJSON(t, srv.Handler(), http.MethodPost, "/api/v1/sessions/sync",
		map[string]any{})

	resp := w.Result()
	defer resp.Body.Close()
	assert.False(t, isTimeoutResponse(t, resp))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestHumaTriggerSyncLocalNoSyncResyncsStaleDB(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t, withStaleDB())
	f.writeClaudeSession(t, "proj/session.jsonl", "stale no sync route")
	require.True(t, f.db.NeedsResync())
	require.Nil(t, f.srv.engine)
	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync", nil)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.False(t, f.db.NeedsResync())
	assertOnlySessionFirstMessageContains(t, f.db, "stale no sync route")
}

// TestHumaLocalSyncReportsIncompleteArchiveRebuild covers a --no-sync daemon
// whose required rebuild aborts. The engine falls back to an incremental pass,
// so the route must report the still-stale archive instead of success.
func TestHumaLocalSyncReportsIncompleteArchiveRebuild(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/api/v1/sync", "/api/v1/resync"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := newSyncRouteFixture(t, withStaleDB())
			// An archived file-backed session whose source is gone makes the
			// rebuild find nothing to replace it with, so the swap aborts.
			first := "archived before the upgrade"
			require.NoError(t, f.db.UpsertSession(t.Context(), db.Session{
				ID: "claude:gone", Agent: "claude", Project: "proj",
				FirstMessage: &first, MessageCount: 1,
				FilePath: new(filepath.Join(f.claudeDir, "proj", "gone.jsonl")),
			}))
			require.NoError(t, os.MkdirAll(f.claudeDir, 0o755))
			require.True(t, f.db.NeedsResync())
			require.Nil(t, f.srv.engine)

			body := serveJSON(t, f.handler, http.MethodPost, path, nil).Body.String()

			assert.Contains(t, body, "event: error")
			assert.NotContains(t, body, "event: done")
			assert.Contains(t, body, "the required archive rebuild did not complete")
			assert.True(t, f.db.NeedsResync())
		})
	}
}

// TestHumaWorkerResyncReportsIncompleteArchiveRebuild covers the worker-backed
// runner, which also falls back to an incremental pass and returns complete
// stats when the rebuild safety-aborts.
func TestHumaWorkerResyncReportsIncompleteArchiveRebuild(t *testing.T) {
	t.Parallel()
	ran := false
	f := newSyncRouteFixture(t, withStaleDB(), withLocalResyncRunner(
		func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
			ran = true
			return syncpkg.SyncStats{TotalSessions: 1, Synced: 1}, nil
		},
	))
	require.True(t, f.db.NeedsResync())

	body := serveJSON(t, f.handler, http.MethodPost, "/api/v1/resync", nil).Body.String()

	require.True(t, ran)
	assert.Contains(t, body, "event: error")
	assert.NotContains(t, body, "event: done")
	assert.Contains(t, body, "the required archive rebuild did not complete")
}

func TestHumaResyncCompletesWithDeferredCodexFork(t *testing.T) {
	t.Parallel()
	const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const timestamp = "2026-09-01T10:00:00Z"
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", timestamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", timestamp),
		testjsonl.CodexMsgJSON("assistant", "child answer", timestamp),
	)), 0o600))
	f := newSyncRouteFixture(t, withDisabledAgents(nil, map[parser.AgentType][]string{parser.AgentCodex: {root}}))
	body := serveJSON(t, f.handler, http.MethodPost, "/api/v1/resync", nil).Body.String()
	assert.Contains(t, body, "event: done")
	assert.NotContains(t, body, "event: error")
	messages, err := f.db.GetAllMessages(t.Context(), "codex:"+child)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "child answer", messages[0].Content)
}

func TestHumaWorkerResyncCompletesWithDeferredFork(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t, withLocalResyncRunner(
		func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
			return syncpkg.SyncStats{ArchiveRebuilt: true, Deferred: 1}, nil
		},
	))
	body := serveJSON(t, f.handler, http.MethodPost, "/api/v1/resync", nil).Body.String()
	assert.Contains(t, body, "event: done")
	assert.NotContains(t, body, "event: error")
}

// TestHumaTriggerSyncWorkerBackedRejectsStaleArchive pins the new UX: with the
// worker-backed runner wired, /sync on a stale archive returns 409 pointing at
// /resync and never runs the runner, since the worker refuses to swap the
// archive under the live daemon.
func TestHumaTriggerSyncWorkerBackedRejectsStaleArchive(t *testing.T) {
	t.Parallel()
	ran := false
	f := newSyncRouteFixture(t, withStaleDB(), withLocalSyncRunner(
		func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
			ran = true
			return syncpkg.SyncStats{}, nil
		},
	))
	require.True(t, f.db.NeedsResync())

	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync", nil)

	require.Equal(t, http.StatusConflict, w.Code, "body: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), "resync")
	assert.Equal(t, "true", w.Header().Get(ResyncRequiredHeader),
		"the rejection must carry the machine-readable resync signal for the CLI")
	assert.False(t, ran, "the worker-backed runner must not run for a stale archive")
	assert.True(t, f.db.NeedsResync(), "a rejected sync must not resync")
}

func TestHumaForegroundSyncTerminalErrors(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/api/v1/sync", "/api/v1/resync"} {
		for _, tc := range []struct {
			name  string
			stats syncpkg.SyncStats
			err   error
			code  string
		}{
			{"complete stats", syncpkg.SyncStats{}, errors.New("worker failed"), ""},
			{"incomplete without worker error", syncpkg.SyncStats{Deferred: 1}, nil, ""},
			{"rebuild with failed source", syncpkg.SyncStats{ArchiveRebuilt: true, Deferred: 1, Failed: 1}, nil, ""},
			{"aborted rebuild", syncpkg.SyncStats{ArchiveRebuilt: true, Deferred: 1, Aborted: true}, nil, ""},
			{"busy", syncpkg.SyncStats{}, syncpkg.ErrSyncInProgress, "sync_running"},
			{"archive busy", syncpkg.SyncStats{}, fmt.Errorf("swap resync database: final wal checkpoint: %w", db.ErrWALCheckpointBusy), "archive_busy"},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				runner := func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) { return tc.stats, tc.err }
				f := newSyncRouteFixture(t, withLocalSyncRunner(runner), withLocalResyncRunner(runner))
				body := serveJSON(t, f.handler, http.MethodPost, path, nil).Body.String()
				assert.Contains(t, body, "event: error")
				assert.NotContains(t, body, "event: done")
				if tc.err == nil {
					assert.Contains(t, body, "local sync processing incomplete")
				} else {
					assert.Contains(t, body, tc.err.Error())
				}
				if tc.code == "" {
					assert.NotContains(t, body, `"code"`)
				} else {
					assert.Contains(t, body, `"code":"`+tc.code+`"`)
				}
			})
		}
	}
}

func TestHumaTriggerSyncRetryDecision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		err        error
		retry      bool
	}{
		{"busy with wait", "/api/v1/sync?wait=true", syncpkg.ErrSyncInProgress, true},
		{"busy without wait", "/api/v1/sync", syncpkg.ErrSyncInProgress, false},
		{"worker failed with wait", "/api/v1/sync?wait=true", errors.New("worker failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSyncRouteFixture(t)
			require.NoError(t, f.db.CloseWriter())
			calls := 0
			f.srv.localSyncRunner = func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
				calls++
				if calls == 1 {
					return syncpkg.SyncStats{}, tc.err
				}
				return syncpkg.SyncStats{}, f.db.ReopenWriter()
			}
			w := serveJSON(t, f.handler, http.MethodPost, tc.path, nil)
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Empty(t, w.Header().Get("X-Agentsview-Archive-Stale"))
			if tc.retry {
				assert.Contains(t, w.Body.String(), "event: done")
				assert.Equal(t, 2, calls)
				assert.False(t, f.db.WriterClosed())
			} else {
				assert.Contains(t, w.Body.String(), "event: error")
				assert.Contains(t, w.Body.String(), tc.err.Error())
				assert.Equal(t, 1, calls)
				require.NoError(t, f.db.ReopenWriter())
			}
		})
	}
}

// Serial: waits only one second for real startup maintenance.
func TestForegroundSyncReleasesDeferredStartupMaintenance(t *testing.T) {
	tests := []struct {
		name string
		run  func(*Server, *syncpkg.Engine)
	}{
		{
			name: "sync",
			run: func(srv *Server, engine *syncpkg.Engine) {
				srv.runSyncWithResyncFallback(
					t.Context(), engine, nil,
				)
			},
		},
		{
			name: "resync",
			run: func(srv *Server, engine *syncpkg.Engine) {
				srv.runResyncWithFallback(
					t.Context(), engine, nil,
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{
				Machine:                 "local",
				DeferStartupMaintenance: true,
			})
			t.Cleanup(engine.Close)
			srv := &Server{db: database}

			maintenanceStarted := make(chan struct{})
			maintenanceDone := make(chan error, 1)
			go func() {
				maintenanceDone <- engine.RunStartupMaintenance(
					t.Context(),
					func() error {
						close(maintenanceStarted)
						return nil
					},
				)
			}()
			assert.Never(t, func() bool {
				select {
				case <-maintenanceStarted:
					return true
				default:
					return false
				}
			}, 100*time.Millisecond, 10*time.Millisecond,
				"maintenance started before foreground synchronization")

			tt.run(srv, engine)
			select {
			case err := <-maintenanceDone:
				require.NoError(t, err)
			case <-time.After(time.Second):
				require.FailNow(t,
					"foreground synchronization did not release maintenance")
			}
		})
	}
}

func TestCanceledForegroundSyncLeavesStartupFallbackEligible(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{
		Machine:                 "local",
		DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)
	srv := &Server{db: database}

	requestCtx, cancelRequest := context.WithCancel(t.Context())
	cancelRequest()
	srv.runSyncWithResyncFallback(requestCtx, engine, nil)

	_, ran, err := engine.RunStartupSyncFallback(t.Context(), nil)
	require.NoError(t, err)
	assert.True(t, ran,
		"a canceled HTTP sync must leave daemon startup recovery eligible")
}

func TestHumaSyncSessionRejectsStaleDB(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t, withStaleDB())
	sessionPath := f.writeClaudeSession(t, "proj/session.jsonl",
		"stale session sync route")
	require.True(t, f.db.NeedsResync())
	require.NoError(t, f.db.CloseWriter())
	w := postSessionSync(t, f.handler, sessionPath)

	require.Equal(t, http.StatusConflict, w.Code, "body: %s", w.Body.String())
	assert.Equal(t, "true", w.Header().Get(ResyncRequiredHeader))
	assert.True(t, f.db.NeedsResync())
}

func TestHumaSyncSessionCanceledServiceSyncReturnsNil(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := f.srv.humaSyncSession(ctx, &sessionSyncInput{
		Body: service.SyncInput{Path: filepath.Join(f.dir, "missing.jsonl")},
	})

	require.NoError(t, err)
	assert.Nil(t, out)
}

func TestRunRemoteSyncRequestEmitsAfterRemoteOnlyWrites(t *testing.T) {
	broadcaster := NewBroadcaster(0)
	f := newSyncRouteFixture(t, withBroadcasterForSyncRoutes(broadcaster))
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	stubRunRemoteHostSync(t, func(
		context.Context,
		config.RemoteHost,
		bool,
	) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{SessionsSynced: 1}, nil
	})

	events, unsubscribe := broadcaster.Subscribe()
	t.Cleanup(unsubscribe)

	response := f.srv.runRemoteSyncRequest(
		t.Context(),
		f.db,
		engine,
		remoteSyncRequest{
			Hosts: []config.RemoteHost{{Host: "alpha"}},
		},
		nil,
	)

	assert.Empty(t, response.Failures)
	select {
	case ev := <-events:
		assert.Equal(t, "sessions", ev.Scope)
	case <-time.After(time.Second):
		require.FailNow(t, "remote sync did not emit")
	}
}

type serverHTTPCleanupError struct {
	cause   error
	results []error
	retries int
}

func (e *serverHTTPCleanupError) Error() string { return e.cause.Error() }

func (e *serverHTTPCleanupError) Unwrap() error { return e.cause }

func (e *serverHTTPCleanupError) RetryCleanup() error {
	result := e.results[e.retries]
	e.retries++
	return result
}

func TestHumaSyncRemotesStreamsLocalProgress(t *testing.T) {
	f := newSyncRouteFixture(t, withRemoteHosts(config.RemoteHost{
		Host: "alpha", URL: "https://alpha.example.test", Token: "remote-token",
	}))
	f.writeClaudeSession(t, "project/remote-progress.jsonl", "remote progress")
	stubPrepareHTTPRebuild(t, func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		return &fakePreparedHTTPRebuild{}, nil
	})

	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync/remotes",
		remoteSyncRequest{
			Full:         true,
			IncludeLocal: true,
			Hosts:        []config.RemoteHost{{Host: "alpha"}},
		},
		withAccept("text/event-stream"),
	)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/event-stream")
	body := w.Body.String()
	assert.Contains(t, body, "event: progress")
	assert.Contains(t, body, `"resync":true`)
	assert.Contains(t, body, "event: done")
	assert.Contains(t, body, `"local_stats"`)
	assertOnlySessionFirstMessageContains(t, f.db, "remote progress")
}

func TestHumaSyncRemotesCompletesRebuildWithDeferredFork(t *testing.T) {
	const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const timestamp = "2026-09-01T10:00:00Z"
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", timestamp),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", timestamp),
		testjsonl.CodexMsgJSON("assistant", "child answer", timestamp),
	)), 0o600))
	f := newSyncRouteFixture(t,
		withDisabledAgents(nil, map[parser.AgentType][]string{parser.AgentCodex: {root}}),
		withRemoteHosts(config.RemoteHost{Host: "alpha", URL: "https://alpha.example.test", Token: "remote-token"}),
	)
	stubPrepareHTTPRebuild(t, func(context.Context, []remotesync.RemoteSync) (preparedHTTPRebuild, error) {
		return &fakePreparedHTTPRebuild{}, nil
	})
	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync/remotes", remoteSyncRequest{
		Full: true, IncludeLocal: true, Hosts: []config.RemoteHost{{Host: "alpha"}},
	})
	require.Equal(t, http.StatusOK, w.Code)
	var response remoteSyncResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Empty(t, response.Error)
	assert.Empty(t, response.Failures)
	messages, err := f.db.GetAllMessages(t.Context(), "codex:"+child)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "child answer", messages[0].Content)
}

func TestHumaSyncRemotesStreamsRemoteProgress(t *testing.T) {
	t.Parallel()
	var mu stdlibsync.Mutex
	var paths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer remote-token", r.Header.Get("Authorization"))
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		remotesync.SetProtocolHeader(w.Header())
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v1/remote-sync/manifest":
			_, _ = w.Write([]byte(`{"files":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	f := newSyncRouteFixture(t, withRemoteHosts(config.RemoteHost{
		Host: "alpha", URL: ts.URL, Token: "remote-token",
	}))

	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync/remotes",
		remoteSyncRequest{
			Hosts: []config.RemoteHost{{
				Host: "alpha", URL: "http://unconfigured.example", Token: "wrong-token",
			}},
		},
		withAccept("text/event-stream"),
	)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/event-stream")
	body := w.Body.String()
	assert.Contains(t, body, "event: progress")
	assert.Contains(t, body, "Resolving agent directories on alpha")
	assert.Contains(t, body, "event: done")
	assert.NotContains(t, body, `"failures"`)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{
		"/api/v1/remote-sync/targets",
		"/api/v1/remote-sync/manifest",
	}, paths)
}

// A client that disconnects mid-sync, such as a CLI killed by its caller's
// timeout, must not cancel the daemon's remote import: retries would restart
// the whole download and reparse every time.
func TestHumaSyncRemotesFinishesAfterClientDisconnects(t *testing.T) {
	var mu stdlibsync.Mutex
	var paths []string
	targetsReached := make(chan struct{})
	releaseTargets := make(chan struct{})
	var reachedOnce stdlibsync.Once
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		remotesync.SetProtocolHeader(w.Header())
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			reachedOnce.Do(func() { close(targetsReached) })
			<-releaseTargets
			_, _ = w.Write([]byte(`{}`))
		case "/api/v1/remote-sync/manifest":
			_, _ = w.Write([]byte(`{"files":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	released := false
	t.Cleanup(func() {
		if !released {
			close(releaseTargets)
		}
		ts.Close()
	})
	f := newSyncRouteFixture(t, withRemoteHosts(config.RemoteHost{
		Host: "alpha", URL: ts.URL, Token: "remote-token",
	}))
	logs := captureServerLogOutput(t)
	requestCtx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	payload, err := json.Marshal(remoteSyncRequest{
		Hosts: []config.RemoteHost{{Host: "alpha"}},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(requestCtx, http.MethodPost,
		"/api/v1/sync/remotes", bytes.NewReader(payload))
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Origin", "http://127.0.0.1:0")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	w := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		f.handler.ServeHTTP(w, req)
	}()

	select {
	case <-targetsReached:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "remote sync never reached the remote host")
	}
	disconnect()
	released = true
	close(releaseTargets)
	select {
	case <-served:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "remote sync request never returned")
	}

	mu.Lock()
	assert.Equal(t, []string{
		"/api/v1/remote-sync/targets",
		"/api/v1/remote-sync/manifest",
	}, paths, "the sync continues to the manifest after the client leaves")
	mu.Unlock()
	output := logs.String()
	assert.Contains(t, output, "remote sync host finished: host=alpha")
	assert.Contains(t, output, "outcome=completed")
	assert.NotContains(t, output, "context canceled")
	assert.NotContains(t, w.Body.String(), "event: done",
		"no events are written to a client that has gone")
}

func TestRunRemoteSyncRequestSerializesNoSyncRemoteWrites(t *testing.T) {
	f := newSyncRouteFixture(t)
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)

	remoteEntered := make(chan struct{})
	releaseRemote := make(chan struct{})
	var remoteOnce stdlibsync.Once
	stubRunRemoteHostSync(t, func(
		context.Context,
		config.RemoteHost,
		bool,
	) (remotesync.SyncStats, error) {
		remoteOnce.Do(func() { close(remoteEntered) })
		<-releaseRemote
		return remotesync.SyncStats{}, nil
	})

	responseCh := make(chan remoteSyncResponse, 1)
	go func() {
		responseCh <- f.srv.runRemoteSyncRequest(
			t.Context(),
			f.db,
			engine,
			remoteSyncRequest{
				Hosts: []config.RemoteHost{{Host: "alpha"}},
			},
			nil,
		)
	}()

	select {
	case <-remoteEntered:
	case <-time.After(time.Second):
		require.FailNow(t, "remote sync did not enter")
	}

	exclusiveEntered := make(chan struct{})
	exclusiveErr := make(chan error, 1)
	go func() {
		exclusiveErr <- engine.RunExclusive(func() error {
			close(exclusiveEntered)
			return nil
		})
	}()

	select {
	case <-exclusiveEntered:
		assert.Fail(t, "exclusive operation overlapped remote sync")
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held remote sync keeps the exclusive operation out
	}

	close(releaseRemote)

	select {
	case response := <-responseCh:
		assert.Empty(t, response.Failures)
	case <-time.After(time.Second):
		require.FailNow(t, "remote sync did not finish")
	}
	select {
	case err := <-exclusiveErr:
		require.NoError(t, err)
	case <-time.After(time.Second):
		require.FailNow(t, "exclusive operation did not finish")
	}
}

func TestHumaSyncRemotesRejectsUnconfiguredHost(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"127.0.0.1:1234", "203.0.113.10:1234"} {
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			f := newSyncRouteFixture(t)
			w := postRemoteSync(t, f.handler,
				[]config.RemoteHost{{Host: "unconfigured-box"}},
				withRemoteAddr(addr))

			assert.Equal(t, http.StatusForbidden, w.Code)
			assert.Contains(t, w.Body.String(), "not configured in remote_hosts")
		})
	}
}

func TestHumaSyncRemotesAllowsNonLocalConfiguredHostByName(t *testing.T) {
	allowed := config.RemoteHost{
		Host:     "allowed-box",
		URL:      "https://allowed.example.test",
		Token:    "configured-token",
		Interval: 5 * time.Minute,
	}
	requested := config.RemoteHost{
		Host: "allowed-box",
	}
	f := newSyncRouteFixture(t, withRemoteHosts(allowed))

	var got config.RemoteHost
	stubRunRemoteHostSync(t, func(
		_ context.Context,
		rh config.RemoteHost,
		_ bool,
	) (remotesync.SyncStats, error) {
		got = rh
		return remotesync.SyncStats{SessionsSynced: 1, SessionsTotal: 1}, nil
	})
	w := postRemoteSync(t, f.handler, []config.RemoteHost{requested},
		withRemoteAddr("192.168.1.50:1234"))

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Equal(t, allowed, got)
}

func TestSyncRemotesUsesStoredConfigForConfiguredHost(t *testing.T) {
	stored := config.RemoteHost{
		Host:      "devbox",
		Transport: config.RemoteTransportHTTP,
		URL:       "http://stored.example",
		Token:     "stored-token",
	}
	f := newSyncRouteFixture(t, withRemoteHosts(stored))
	var got config.RemoteHost
	stubRunRemoteHostSync(t, func(
		_ context.Context,
		rh config.RemoteHost,
		_ bool,
	) (remotesync.SyncStats, error) {
		got = rh
		return remotesync.SyncStats{}, nil
	})

	w := postRemoteSync(t, f.handler, []config.RemoteHost{{
		Host:      "devbox",
		Transport: config.RemoteTransportHTTP,
		URL:       "http://169.254.169.254",
		Token:     "evil",
	}}, withRemoteAddr("203.0.113.10:9999"))

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Equal(t, stored.URL, got.URL)
	assert.Equal(t, stored.Token, got.Token)
}

func TestSyncRemotesUsesStoredSSHHost(t *testing.T) {
	stored := config.RemoteHost{
		Host:        "devbox",
		Transport:   config.RemoteTransportSSH,
		Destination: "user@devbox.example.test",
	}
	f := newSyncRouteFixture(t, withRemoteHosts(stored), withVersion("0.45.0"))
	var got config.RemoteHost
	var gotVersion string
	original := runRemoteHostSync
	runRemoteHostSync = func(
		_ context.Context, _ config.Config, version string, _ *db.DB,
		rh config.RemoteHost, _ bool, _ func(syncpkg.Progress),
	) (remotesync.SyncStats, error) {
		got, gotVersion = rh, version
		return remotesync.SyncStats{}, nil
	}
	t.Cleanup(func() { runRemoteHostSync = original })

	// The CLI sends only the host name; the daemon supplies the rest.
	w := postRemoteSync(t, f.handler, []config.RemoteHost{{Host: "devbox"}})

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Equal(t, stored, got)
	assert.Equal(t, "0.45.0", gotVersion)
}

func TestPrepareRemoteHostsBuildsSourcePerTransport(t *testing.T) {
	sshHost := config.RemoteHost{Host: "ssh-box", Transport: config.RemoteTransportSSH}
	httpHost := config.RemoteHost{Host: "http-box", URL: "https://http-box.example.test", Token: "token"}
	var prepared []remotesync.RemoteSync
	stubPrepareHTTPRebuild(t, func(
		_ context.Context, syncs []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		prepared = syncs
		return nil, nil
	})

	_, err := prepareRemoteHosts(
		t.Context(), config.Config{DataDir: t.TempDir()}, "dev", nil,
		[]config.RemoteHost{sshHost, httpHost}, remotesync.FullImportExplicit, nil,
	)

	require.NoError(t, err)
	require.Len(t, prepared, 2)
	assert.IsType(t, &sshremote.Source{}, prepared[0].Source)
	assert.Equal(t, remotesync.HTTPSource{URL: httpHost.URL, Token: httpHost.Token}, prepared[1].Source)
}

func TestPrepareRemoteHostsRejectsHTTPHostWithoutToken(t *testing.T) {
	prepareCalled := false
	stubPrepareHTTPRebuild(t, func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuild, error) {
		prepareCalled = true
		return nil, nil
	})

	_, err := prepareRemoteHosts(
		t.Context(), config.Config{DataDir: t.TempDir()}, "dev", nil,
		[]config.RemoteHost{{Host: "http-box", URL: "https://http-box.example.test"}},
		remotesync.FullImportExplicit, nil,
	)

	hostErr, ok := errors.AsType[*remotesync.HostError](err)
	require.True(t, ok, "error %v is not a HostError", err)
	assert.Equal(t, "http-box", hostErr.Host)
	assert.Equal(t, "configure", hostErr.Operation)
	require.ErrorContains(t, err, "token is required")
	assert.False(t, prepareCalled)
}

func TestSyncRemotesRedactsStoredHTTPConfigOnFailure(t *testing.T) {
	stored := config.RemoteHost{
		Host:      "devbox",
		Transport: config.RemoteTransportHTTP,
		URL:       "http://stored.example",
		Token:     "stored.example-secret",
	}
	f := newSyncRouteFixture(t, withRemoteHosts(stored))
	stubRunRemoteHostSync(t, func(
		_ context.Context,
		_ config.RemoteHost,
		_ bool,
	) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{}, errors.New(
			`Get "http://stored.example/api/v1/remote-sync/targets": lookup stored.example: bearer stored.example-secret rejected`,
		)
	})

	w := postRemoteSync(t, f.handler,
		[]config.RemoteHost{{Host: "devbox"}},
		withRemoteAddr("203.0.113.10:9999"))

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.NotContains(t, w.Body.String(), "stored.example-secret")
	assert.NotContains(t, w.Body.String(), "secret")
	assert.NotContains(t, w.Body.String(), "stored.example")
	resp := decodeRecorder[remoteSyncResponse](t, w)
	require.Len(t, resp.Failures, 1)
	assert.Equal(t, config.RemoteHost{Host: "devbox"}, resp.Failures[0].Host)
	assert.NotContains(t, resp.Failures[0].Err, "stored.example")
	assert.NotContains(t, resp.Failures[0].Err, "secret")
	assert.Equal(t, "remote sync failed", resp.Failures[0].Err)
}

func TestSyncRemotesClassifiesHTTPFailures(t *testing.T) {
	stored := config.RemoteHost{
		Host:      "devbox",
		Transport: config.RemoteTransportHTTP,
		URL:       "http://stored.example",
		Token:     "stored.example-secret",
	}
	f := newSyncRouteFixture(t, withRemoteHosts(stored))
	stubRunRemoteHostSync(t, func(
		_ context.Context,
		_ config.RemoteHost,
		_ bool,
	) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{}, fmt.Errorf(
			"fetch targets: %w", &remotesync.StatusError{
				Code:   401,
				Status: "401 Unauthorized",
				Detail: "bearer stored.example-secret rejected",
			},
		)
	})

	w := postRemoteSync(t, f.handler,
		[]config.RemoteHost{{Host: "devbox"}},
		withRemoteAddr("203.0.113.10:9999"))

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	resp := decodeRecorder[remoteSyncResponse](t, w)
	require.Len(t, resp.Failures, 1)
	assert.Contains(t, resp.Failures[0].Err,
		"rejected the sync token (401 Unauthorized)")
	assert.Contains(t, resp.Failures[0].Err,
		"must match the remote daemon's auth_token")
	assert.NotContains(t, resp.Failures[0].Err, "stored.example",
		"response body detail must not leak")
}

func TestRunRemoteHostSyncHTTPRequiresExplicitHTTPToken(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))
	t.Cleanup(ts.Close)

	_, err := runRemoteHostSync(
		t.Context(),
		config.Config{AuthToken: "collector-token"},
		"dev",
		nil,
		config.RemoteHost{
			Host:      "devbox",
			Transport: config.RemoteTransportHTTP,
			URL:       ts.URL,
		},
		false,
		nil,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "token is required")
	assert.False(t, called, "collector auth_token must not be sent to remote")
}

func TestSyncRemotesRejectsAdHocHTTP(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	w := postRemoteSync(t, f.handler, []config.RemoteHost{{
		Host:      "devbox",
		Transport: config.RemoteTransportHTTP,
		URL:       "http://devbox:8080",
	}})

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestRunRemoteHostSyncHTTPReachesMirrorPath(t *testing.T) {
	t.Parallel()
	manifestRequests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, strconv.Itoa(remotesync.ProtocolVersion),
			r.Header.Get(remotesync.ProtocolHeader))
		remotesync.SetProtocolHeader(w.Header())
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		case "/api/v1/remote-sync/manifest":
			manifestRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"files":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	database := dbtest.OpenTestDB(t)

	_, err := runRemoteHostSync(
		t.Context(),
		config.Config{DataDir: t.TempDir()},
		"dev",
		database,
		config.RemoteHost{
			Host:      "devbox",
			Transport: config.RemoteTransportHTTP,
			URL:       ts.URL,
			Token:     "remote-token",
		},
		false,
		nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, manifestRequests,
		"configured DataDir must route HTTP sync through the manifest/mirror path")
}

func TestRunRemoteHostSyncHTTPImportsLocallyDisabledProvider(t *testing.T) {
	t.Parallel()
	remoteRoot := t.TempDir()
	remoteSession := filepath.Join(
		remoteRoot, "tmp", "project", "chats", "session-remote.json",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(remoteSession), 0o755))
	require.NoError(t, os.WriteFile(remoteSession, []byte(testjsonl.GeminiSessionJSON(
		"remote-gemini", "project",
		"2026-08-09T10:00:00Z", "2026-08-09T10:01:00Z",
		[]map[string]any{testjsonl.GeminiUserMsg(
			"user", "2026-08-09T10:00:00Z", "import remote session",
		)},
	)), 0o644))
	targets := remotesync.TargetSet{Dirs: map[parser.AgentType][]string{
		parser.AgentGemini: {remoteRoot},
	}}
	manifest, err := remotesync.BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	serverErrors := make(chan error, 4)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remotesync.SetProtocolHeader(w.Header())
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			serverErrors <- json.MarshalWrite(w, targets)
		case "/api/v1/remote-sync/manifest":
			w.Header().Set("Content-Type", "application/json")
			serverErrors <- json.MarshalWrite(w, manifest)
		case "/api/v1/remote-sync/archive":
			w.Header().Set("Content-Type", "application/x-tar")
			serverErrors <- remotesync.WriteArchive(r.Context(), w, targets)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	database := dbtest.OpenTestDB(t)

	stats, err := runRemoteHostSync(
		t.Context(),
		config.Config{
			DataDir:        t.TempDir(),
			DisabledAgents: []parser.AgentType{parser.AgentGemini},
		},
		"dev",
		database,
		config.RemoteHost{
			Host: "devbox", Transport: config.RemoteTransportHTTP,
			URL: ts.URL, Token: "remote-token",
		},
		false,
		nil,
	)

	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	close(serverErrors)
	for serverErr := range serverErrors {
		require.NoError(t, serverErr)
	}
	stored, err := database.GetSession(
		t.Context(), "devbox~gemini:remote-gemini",
	)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, string(parser.AgentGemini), stored.Agent)
}

func TestOnDemandSyncEngineExcludesDisabledProvider(t *testing.T) {
	t.Parallel()
	geminiDir := filepath.Join(t.TempDir(), "gemini")
	f := newSyncRouteFixture(t, withDisabledAgents(
		[]parser.AgentType{parser.AgentGemini},
		map[parser.AgentType][]string{parser.AgentGemini: {geminiDir}},
	))

	engine := f.srv.syncEngineForLocal(t.Context(), f.db)

	assert.Empty(t, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
	assert.Equal(t, []string{f.claudeDir},
		engine.ReconciliationRootsForAgent(string(parser.AgentClaude)))
}

func TestOnDemandSyncEngineKeepsStartupProvidersUntilRestart(t *testing.T) {
	t.Parallel()
	geminiDir := filepath.Join(t.TempDir(), "gemini")
	f := newSyncRouteFixture(t, withDisabledAgents(nil,
		map[parser.AgentType][]string{parser.AgentGemini: {geminiDir}},
	))
	f.srv.mu.Lock()
	f.srv.cfg.DisabledAgents = []parser.AgentType{parser.AgentGemini}
	f.srv.mu.Unlock()

	engine := f.srv.syncEngineForLocal(t.Context(), f.db)

	assert.Equal(t, []string{geminiDir},
		engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
}

func TestStartupRebuildWriteGate(t *testing.T) {
	t.Setenv("AGENTSVIEW_GITHUB_TOKEN", "")
	t.Setenv("PATH", t.TempDir())
	originalTokenLookup := ghAuthTokenOutput
	ghAuthTokenOutput = func(context.Context) ([]byte, error) { return nil, errors.New("test has no credentials") }
	t.Cleanup(func() { ghAuthTokenOutput = originalTokenLookup })
	f := newSyncRouteFixture(t, withStaleDB())
	dbtest.SeedSessionWithMessages(t, f.db, "retained", "project", []db.Message{dbtest.UserMsg("retained", 0, "retained transcript"), dbtest.UserMsg("retained", 1, "follow-up")}, dbtest.WithMessageCounts(2, 2), func(session *db.Session) { session.Cwd = "/work/branch" })
	syncCalls := 0
	f.srv.localSyncRunner = func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
		syncCalls++
		return syncpkg.SyncStats{}, errors.New("startup rebuild must not ingest")
	}
	require.NoError(t, f.db.CloseWriter())
	engine := f.srv.syncEngineForLocal(t.Context(), f.db)
	f.srv.engine = engine
	require.False(t, engine.StartupReconciled())
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- engine.RunExclusive(func() error { close(locked); <-release; return nil })
	}()
	t.Cleanup(func() { close(release); require.NoError(t, <-done) })
	<-locked
	direct := serveJSON(t, f.srv.mux, http.MethodPatch, "/api/v1/sessions/retained/rename", map[string]any{"display_name": "renamed"})
	require.Equal(t, http.StatusServiceUnavailable, direct.Code, direct.Body.String())
	assert.Equal(t, writerClosedRetryAfterSeconds, direct.Header().Get("Retry-After"))
	assert.Contains(t, direct.Body.String(), "archive is read-only while it rebuilds")
	for _, tc := range []struct {
		method, path, body string
		blocked, probe     bool
		status             int
		response           string
	}{
		{http.MethodPost, "/api/v1/sync?wait=true", "", true, false, http.StatusServiceUnavailable, ""},
		{http.MethodPost, "/api/v1/sync?startup_only=true", "", false, false, http.StatusOK, ""},
		{http.MethodPost, "/api/v1/sync?startup_only", "", false, false, http.StatusOK, ""},
		{http.MethodPost, "/api/v1/recall/import?dry_run=true", `{"candidate_id":"dry-run","type":"debugging_method","scope":"repository","title":"Check transcript","body":"Read the retained transcript.","project":"project","agent":"claude","session_id":"retained","label":"correct","transferable":true,"provenance_ok":true,"evidence":{"ordinal_start":0,"ordinal_end":1}}`, false, false, http.StatusOK, ""},
		{http.MethodPatch, "/api/v1/sessions/retained/rename", `{"display_name":"renamed"}`, true, false, http.StatusServiceUnavailable, ""},
		{http.MethodPost, "/api/v1/config/github", `{"token":" "}`, false, false, http.StatusBadRequest, "token required"},
		{http.MethodPost, "/api/v1/sessions/retained/publish", `{}`, false, false, http.StatusUnauthorized, "GitHub token not configured"},
		{http.MethodPost, "/api/v1/sessions/retained/resume", `{"command_only":true}`, false, false, http.StatusOK, "command"},
		{http.MethodPost, "/api/v1/sessions/retained/open", `{}`, false, false, http.StatusBadRequest, "opener"},
		{http.MethodPost, "/api/v1/settings/worktree-mappings/preview", `{"machine":"local","path_prefix":"/work","project":"new-project","enabled":true}`, false, false, http.StatusOK, ""},
		{http.MethodGet, "/api/v1/sessions", "", false, false, http.StatusOK, ""},
		{http.MethodPost, "/api/v1/sessions/retained/messages/changes", `{"known":[]}`, false, false, http.StatusOK, `"retained transcript"`},
		{http.MethodPost, "/api/v1/commits/sessions", `{"shas":["abc1234"]}`, false, false, http.StatusOK, `"sha":"abc1234"`},
		{http.MethodGet, "/api/v1/sync/status", "", false, true, http.StatusOK, ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			var body any
			if tc.body != "" {
				require.NoError(t, json.Unmarshal([]byte(tc.body), &body))
			}
			w := serveJSON(t, f.handler, tc.method, tc.path, body)
			if strings.HasPrefix(tc.path, "/api/v1/sync?startup_only") {
				assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.Zero(t, syncCalls)
			}
			if tc.path == "/api/v1/recall/import?dry_run=true" {
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.Contains(t, w.Body.String(), `"would_import":1`)
				assert.Contains(t, w.Body.String(), `"imported":0`)
			}
			if tc.path == "/api/v1/sessions" {
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var page service.SessionList
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
				require.Len(t, page.Sessions, 1)
				assert.Equal(t, "retained", page.Sessions[0].ID)
			}
			if tc.path == "/api/v1/settings/worktree-mappings/preview" {
				assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.Equal(t, "true", w.Header().Get("X-Agentsview-Archive-Stale"))
				return
			}
			if tc.path == "/api/v1/sync/status" {
				var status map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
				assert.Equal(t, true, status["archive_stale"])
			}
			if tc.probe {
				assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.Empty(t, w.Header().Get("X-Agentsview-Archive-Stale"))
			} else if tc.blocked {
				assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
				assert.Equal(t, writerClosedRetryAfterSeconds, w.Header().Get("Retry-After"))
				assert.Equal(t, "true", w.Header().Get("X-Agentsview-Archive-Stale"))
				assert.Contains(t, w.Body.String(), "archive is read-only while it rebuilds")
			} else {
				assert.Equal(t, tc.status, w.Code, w.Body.String())
				assert.Contains(t, w.Body.String(), tc.response)
				assert.Equal(t, "true", w.Header().Get("X-Agentsview-Archive-Stale"))
				assert.NotContains(t, w.Body.String(), "archive is read-only")
			}
		})
	}
}

func TestHandlerErrorsPreserveOnlyWriterClosedCause(t *testing.T) {
	t.Parallel()
	for _, convert := range []func(error) error{
		serverError,
		func(err error) error { return internalError("test", err) },
	} {
		wrappedStatus := fmt.Errorf("write failed: %w", apiError(http.StatusConflict, "conflict"))
		status, ok := errors.AsType[huma.StatusError](convert(wrappedStatus))
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, status.GetStatus())
		assert.ErrorIs(t, convert(fmt.Errorf("write failed: %w", db.ErrWriterClosed)), db.ErrWriterClosed)
	}
}

func TestUsageRefreshRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "nil engine allows refresh when startup sync is disabled",
			run: func(t *testing.T) {
				t.Helper()
				t.Parallel()
				f := newSyncRouteFixture(t)
				require.Nil(t, f.srv.engine)
				content := testjsonl.NewSessionBuilder().
					AddClaudeUserWithSessionID("2026-01-01T10:00:00Z", "start", "fresh").
					AddClaudeAssistantUsage("2026-01-01T10:00:05Z", "done",
						testjsonl.ClaudeAssistantUsage{MessageID: "msg-fresh", OutputTokens: 42}).
					String()
				f.writeClaudeTranscript(t, "project/fresh.jsonl", content)
				engine := f.srv.syncEngineForLocal(t.Context(), f.db)
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "fresh"))
				w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sessions/sync", map[string]any{
					"id": "fresh", "subagents": true, "usage_refresh": true,
				})
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			},
		},
		{
			name: "defers a known session until startup finishes",
			run: func(t *testing.T) {
				t.Helper()
				t.Parallel()
				f := newSyncRouteFixture(t)
				content := testjsonl.NewSessionBuilder().
					AddClaudeUserWithSessionID("2026-01-01T10:00:00Z", "start", "parent").
					AddClaudeAssistantUsage("2026-01-01T10:00:05Z", "done",
						testjsonl.ClaudeAssistantUsage{MessageID: "msg-parent", OutputTokens: 20}).
					String()
				f.writeClaudeTranscript(t, "project/parent.jsonl", content)
				engine := f.srv.syncEngineForLocal(t.Context(), f.db)
				f.srv.engine = engine
				f.srv.sessions = service.NewDirectBackend(f.db, engine)
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "parent"))
				f.writeClaudeTranscript(t, "project/parent.jsonl",
					strings.ReplaceAll(content, `"output_tokens":20`, `"output_tokens":30`))

				body := map[string]any{"id": "parent", "subagents": true, "usage_refresh": true}
				w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sessions/sync", body)
				require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
				usage, err := service.SessionUsageWithSubagents(t.Context(), f.db, "parent", false)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, 20, usage.TotalOutputTokens)

				w = serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync?wait=true", nil)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				w = serveJSON(t, f.handler, http.MethodPost, "/api/v1/sessions/sync", body)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				usage, err = service.SessionUsageWithSubagents(t.Context(), f.db, "parent", false)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, 30, usage.TotalOutputTokens)
			},
		},
		{
			name: "returns conflict while another sync owns the engine",
			run: func(t *testing.T) {
				t.Helper()
				t.Parallel()
				f := newSyncRouteFixture(t)
				dbtest.SeedSessionWithMessages(t, f.db, "retained", "project",
					[]db.Message{dbtest.UserMsg("retained", 0, "stored transcript")})
				engine := f.srv.syncEngineForLocal(t.Context(), f.db)
				f.srv.engine = engine
				f.srv.sessions = service.NewDirectBackend(f.db, engine)
				engine.RecordStartupReconciled(syncpkg.SyncStats{}, nil)
				locked, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				go func() {
					done <- engine.RunExclusive(func() error {
						close(locked)
						<-release
						return nil
					})
				}()
				<-locked
				t.Cleanup(func() {
					close(release)
					require.NoError(t, <-done)
				})

				w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sessions/sync", map[string]any{
					"id": "retained", "subagents": true, "usage_refresh": true,
				})
				require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
				assert.Contains(t, w.Body.String(), `"code":"session_refresh_not_started"`)
			},
		},
	} {
		t.Run(tc.name, tc.run)
	}
}

func TestUsageRefreshValidationPrecedesStartupGate(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	engine := syncpkg.NewEngine(t.Context(), f.db, syncpkg.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	f.srv.engine = engine
	f.srv.sessions = service.NewDirectBackend(f.db, engine)

	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sessions/sync", map[string]any{
		"path": "session.jsonl", "usage_refresh": true,
	})
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
}

func TestSyncStatusRemoteHosts(t *testing.T) {
	f := newSyncRouteFixture(t, withRemoteHosts(config.RemoteHost{Host: "alpha"}, config.RemoteHost{Host: "beta"}, config.RemoteHost{Host: "alpha"}, config.RemoteHost{Host: ""}))
	last := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, f.db.RecordRemoteSyncOutcome(t.Context(), "alpha", last, ""))
	require.NoError(t, f.db.RecordRemoteSyncOutcome(t.Context(), "alpha", last, "failed"))
	require.NoError(t, f.db.RecordRemoteSyncOutcome(t.Context(), "removed", last, "failed"))
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:0/api/v1/sync/status", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var status syncStatusResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	require.Equal(t, []remoteHostStatus{{Host: "alpha", LastSync: last.Format(time.RFC3339), LastError: "failed"}, {Host: "beta"}}, status.RemoteHosts)

	for _, tc := range []struct {
		name  string
		hosts []config.RemoteHost
		want  int
	}{
		{name: "no remote hosts", want: http.StatusOK},
		{name: "remote host", hosts: []config.RemoteHost{{Host: "host-a"}}, want: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSyncRouteFixture(t, withRemoteHosts(tc.hosts...))
			require.NoError(t, f.db.CloseConnections(t.Context()))
			response := httptest.NewRecorder()
			f.handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:0/api/v1/sync/status", nil))
			require.Equal(t, tc.want, response.Code, response.Body.String())
		})
	}
}

func TestCollectionOffStatusAndHeaders(t *testing.T) {
	for _, off := range []bool{false, true} {
		t.Run(strconv.FormatBool(off), func(t *testing.T) {
			f := newSyncRouteFixture(t, func(c *syncRouteFixtureConfig) { c.noSync = off })
			requests := []struct {
				method, path string
				body         any
			}{
				{http.MethodGet, "/api/v1/sessions", nil},
				{http.MethodGet, "/api/v1/usage/summary", nil},
				{http.MethodGet, "/api/v1/usage/summary/stream", nil},
				{http.MethodGet, "/api/v1/usage/pairwise-comparison?from=2024-06-01&to=2024-06-03&left_dimension=model&left_value=sonnet&right_dimension=model&right_value=opus", nil},
				{http.MethodGet, "/api/v1/activity/report", nil},
				{http.MethodGet, "/api/v1/activity/report/example/sessions", nil},
			}
			if off {
				requests = append(requests,
					struct {
						method, path string
						body         any
					}{http.MethodGet, "/api/v1/sessions/missing", nil},
					struct {
						method, path string
						body         any
					}{http.MethodGet, "/api/v1/session-stats", nil},
					struct {
						method, path string
						body         any
					}{http.MethodGet, "/api/v1/search/content?q=example", nil},
					struct {
						method, path string
						body         any
					}{http.MethodGet, "/api/v1/recent-edits", nil},
					struct {
						method, path string
						body         any
					}{http.MethodGet, "/api/v1/session-ids/resolve?partial=example", nil},
					struct {
						method, path string
						body         any
					}{http.MethodPost, "/api/v1/sessions/example/messages/changes", map[string]any{"known": []string{}}},
					struct {
						method, path string
						body         any
					}{http.MethodPost, "/api/v1/commits/sessions", map[string]any{"shas": []string{"abc1234"}}})
			}
			for _, req := range requests {
				w := serveJSON(t, f.handler, req.method, req.path, req.body)
				if off {
					assert.Equal(t, "true", w.Header().Get(apiclient.NotCollectingHeader))
				} else {
					assert.Empty(t, w.Header().Get(apiclient.NotCollectingHeader))
				}
			}
			checkStatus := func() {
				w := serveJSON(t, f.handler, http.MethodGet, "/api/v1/sync/status", nil)
				require.Equal(t, http.StatusOK, w.Code)
				assert.Empty(t, w.Header().Get(apiclient.NotCollectingHeader))
				var status map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
				assert.Equal(t, off, status["collection_off"])
			}
			checkStatus()
			if off {
				for _, req := range []struct{ method, path string }{{http.MethodPost, "/api/v1/sync"}, {http.MethodGet, "/api/v1/settings"}, {http.MethodGet, "/api/v1/codex-cloud/status"}, {http.MethodPost, "/api/v1/sessions/sync"}} {
					w := serveJSON(t, f.handler, req.method, req.path, nil)
					assert.Empty(t, w.Header().Get(apiclient.NotCollectingHeader))
				}
				_, err := f.srv.syncEngineForRequest(t.Context())
				require.NoError(t, err)
				checkStatus()
			}
		})
	}
	t.Run("read only", func(t *testing.T) {
		database := dbtest.OpenTestDB(t)
		reader, err := db.OpenReadOnly(t.Context(), database.Path())
		require.NoError(t, err)
		t.Cleanup(func() { _ = reader.Close() })
		srv := New(config.Config{Host: "127.0.0.1", NoSync: true}, reader, nil)
		w := serveJSON(t, srv.Handler(), http.MethodGet, "/api/v1/session-ids/resolve?partial=example", nil)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Empty(t, w.Header().Get(apiclient.NotCollectingHeader))
	})
}

func TestOnDemandSyncDone(t *testing.T) {
	for _, path := range []string{"/api/v1/sync", "/api/v1/resync", "/api/v1/sync/remotes"} {
		t.Run(path, func(t *testing.T) {
			f := newSyncRouteFixture(t, func(c *syncRouteFixtureConfig) { c.noSync = true })
			var calls atomic.Int32
			f.srv.onDemandSyncDone = func() { calls.Add(1) }
			if path == "/api/v1/sync/remotes" {
				engine := f.srv.syncEngineForLocal(t.Context(), f.db)
				response := f.srv.runRemoteSyncRequest(t.Context(), f.db, engine, remoteSyncRequest{IncludeLocal: true}, nil)
				require.Empty(t, response.Error)
			} else {
				w := serveJSON(t, f.handler, http.MethodPost, path, nil)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			}
			assert.Positive(t, calls.Load())
			if path == "/api/v1/sync" {
				before := calls.Load()
				w := serveJSON(t, f.handler, http.MethodPost, path, nil)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.Greater(t, calls.Load(), before)
			}
		})
	}
}

func TestOnDemandSyncDoneFailures(t *testing.T) {
	for _, path := range []string{"/api/v1/sync", "/api/v1/resync"} {
		for _, tc := range []struct {
			name  string
			stats syncpkg.SyncStats
			want  bool
		}{
			{"no writes", syncpkg.SyncStats{}, false}, {"partial writes", syncpkg.SyncStats{Synced: 1, Aborted: true}, true},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				runner := func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
					return tc.stats, errors.New("sync failed")
				}
				f := newSyncRouteFixture(t, func(c *syncRouteFixtureConfig) { c.noSync = true }, withLocalSyncRunner(runner), withLocalResyncRunner(runner))
				var calls atomic.Int32
				f.srv.onDemandSyncDone = func() { calls.Add(1) }
				w := serveJSON(t, f.handler, http.MethodPost, path, nil)
				require.Contains(t, w.Body.String(), "sync failed")
				assert.Equal(t, tc.want, calls.Load() > 0)
			})
		}
	}
}

func TestOnDemandSyncDoneSession(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t, func(c *syncRouteFixtureConfig) { c.noSync = true })
	var calls atomic.Int32
	f.srv.onDemandSyncDone = func() { calls.Add(1) }
	path := f.writeClaudeSession(t, "proj/session.jsonl", "selected session")
	w := postSessionSync(t, f.handler, path)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Positive(t, calls.Load())
	before := calls.Load()
	w = postSessionSync(t, f.handler, path)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Greater(t, calls.Load(), before)
}

func TestOnDemandSyncDoneAfterAttachedSourceFailure(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t, func(c *syncRouteFixtureConfig) { c.noSync = true })
	f.srv.cfg.ArchiveSources = []config.ArchiveSource{{Name: "missing", Directory: filepath.Join(f.dir, "missing")}}
	var calls atomic.Int32
	f.srv.onDemandSyncDone = func() { calls.Add(1) }
	f.writeClaudeSession(t, "proj/session.jsonl", "local session")
	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync", nil)
	require.Contains(t, w.Body.String(), "error")
	sessions, err := f.db.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, sessions.Sessions, 1)
	assert.Positive(t, calls.Load())
}

func TestOnDemandSyncDoneRemoteCancellation(t *testing.T) {
	for _, synced := range []int{0, 1} {
		t.Run(fmt.Sprintf("synced=%d", synced), func(t *testing.T) {
			f := newSyncRouteFixture(t, func(c *syncRouteFixtureConfig) { c.noSync = true })
			var calls atomic.Int32
			f.srv.onDemandSyncDone = func() { calls.Add(1) }
			engine := f.srv.syncEngineForLocal(t.Context(), f.db)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stubRunRemoteHostSync(t, func(context.Context, config.RemoteHost, bool) (remotesync.SyncStats, error) {
				cancel()
				return remotesync.SyncStats{SessionsSynced: synced}, context.Canceled
			})
			response := f.srv.runRemoteSyncRequest(ctx, f.db, engine, remoteSyncRequest{Hosts: []config.RemoteHost{{Host: "alpha"}}}, nil)
			require.NotEmpty(t, response.Failures)
			assert.Equal(t, synced > 0, calls.Load() > 0)
		})
	}
}

func TestOnDemandSyncDoneAfterIncompleteRebuild(t *testing.T) {
	t.Parallel()
	runner := func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
		return syncpkg.SyncStats{Synced: 1}, nil
	}
	f := newSyncRouteFixture(t, withStaleDB(), func(c *syncRouteFixtureConfig) { c.noSync = true }, withLocalResyncRunner(runner))
	var calls atomic.Int32
	f.srv.onDemandSyncDone = func() { calls.Add(1) }
	w := serveJSON(t, f.handler, http.MethodPost, "/api/v1/resync", nil)
	require.Contains(t, w.Body.String(), "error")
	assert.Positive(t, calls.Load())
}

func TestHumaLocalSyncReportsFailedS3Listing(t *testing.T) {
	t.Setenv("AWS_S3_ENDPOINT", "invalid://example.com")
	const root = "s3://bucket/laptop/raw/claude"
	f := newSyncRouteFixture(t, withDisabledAgents(nil, map[parser.AgentType][]string{
		parser.AgentClaude: {t.TempDir(), root},
	}))

	body := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync", nil).Body.String()
	assert.Contains(t, body, "event: error")
	assert.NotContains(t, body, "event: done")
	assert.Contains(t, body, root)
	assert.NotContains(t, body, "disabled_agents")
	assert.Contains(t, body, S3ListingFailedCode)
	stats := f.srv.syncEngineForLocal(t.Context(), f.db).LastSyncStats()
	assert.Contains(t, strings.Join(stats.Warnings, " "), root)
}

func TestManualSyncReportsArchiveAndS3ListingErrors(t *testing.T) {
	t.Setenv("AWS_S3_ENDPOINT", "invalid://example.com")
	const root = "s3://bucket/laptop/raw/claude"
	for _, path := range []string{"/api/v1/sync", "/api/v1/resync"} {
		t.Run(path, func(t *testing.T) {
			f := newSyncRouteFixture(t, withDisabledAgents(nil, map[parser.AgentType][]string{
				parser.AgentClaude: {t.TempDir(), root},
			}), func(c *syncRouteFixtureConfig) { c.noSync = true })
			f.srv.cfg.ArchiveSources = []config.ArchiveSource{{Name: "missing", Directory: filepath.Join(f.dir, "missing")}}
			body := serveJSON(t, f.handler, http.MethodPost, path, nil).Body.String()
			assert.Contains(t, body, "event: error")
			assert.Contains(t, body, "missing")
			assert.Contains(t, body, root)
			assert.Contains(t, body, "unsupported S3 endpoint scheme")
		})
	}
}

func TestRemoteSyncS3ListingFailure(t *testing.T) {
	t.Setenv("AWS_S3_ENDPOINT", "invalid://example.com")
	const root = "s3://bucket/laptop/raw/claude"
	for _, mode := range []string{"listing", "missing archive"} {
		t.Run(mode, func(t *testing.T) {
			f := newSyncRouteFixture(t, withDisabledAgents(nil, map[parser.AgentType][]string{
				parser.AgentClaude: {t.TempDir(), root},
			}), func(c *syncRouteFixtureConfig) { c.noSync = true })
			if mode == "missing archive" {
				f.srv.cfg.ArchiveSources = []config.ArchiveSource{{Name: "missing", Directory: filepath.Join(f.dir, "missing")}}
			}
			response := f.srv.runRemoteSyncRequest(t.Context(), f.db, f.srv.syncEngineForLocal(t.Context(), f.db), remoteSyncRequest{IncludeLocal: true}, nil)
			assert.Contains(t, response.Error, root)
			if mode == "missing archive" {
				assert.Empty(t, response.ErrorCode)
				assert.Contains(t, response.Error, "local sync failed")
				assert.NotContains(t, response.Error, f.dir)
				assert.ErrorContains(t, response.cause, "missing")
			} else {
				assert.Equal(t, S3ListingFailedCode, response.ErrorCode)
			}
		})
	}
}

type readyWatcher struct{ pendingRouteIngestion }

func (*readyWatcher) FlushChanges(context.Context) (bool, error) { return true, nil }

func TestWatcherFlushWithS3(t *testing.T) {
	t.Setenv("AWS_S3_ENDPOINT", "invalid://example.com")
	f := newSyncRouteFixture(t, withDisabledAgents(nil, map[parser.AgentType][]string{
		parser.AgentClaude: {"s3://bucket/sessions"},
	}))
	f.srv.ingestionFreshness = &readyWatcher{}
	body := serveJSON(t, f.handler, http.MethodPost, "/api/v1/sync?changes_only=true", nil).Body.String()
	require.Contains(t, body, S3ListingFailedCode)
}

func TestHumaSyncSessionUnknownPath(t *testing.T) {
	f := newSyncRouteFixture(t)
	w := postSessionSync(t, f.handler, filepath.Join(t.TempDir(), "unknown.jsonl"))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "configured agent folder")
}

func TestResyncRouteReportsRefusalAndFallbackFailure(t *testing.T) {
	t.Parallel()
	f := newSyncRouteFixture(t)
	f.srv.localResyncRunner = func(context.Context, func(syncpkg.Progress)) (syncpkg.SyncStats, error) {
		return syncpkg.SyncStats{RebuildRefused: "missing originals"}, errors.New("attachment unavailable")
	}
	_, err := f.srv.runResyncRoute(t.Context(), nil, nil)
	require.ErrorContains(t, err, "full rebuild refused: missing originals")
	require.ErrorContains(t, err, "attachment unavailable")
}

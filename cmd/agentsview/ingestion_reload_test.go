package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/server"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

func writeReloadGeminiSession(t *testing.T, root, id string) {
	t.Helper()
	path := reloadGeminiSessionPath(root, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON(
		id, "project", "2026-08-09T10:00:00Z", "2026-08-09T10:01:00Z",
		[]map[string]any{testjsonl.GeminiUserMsg(
			"user", "2026-08-09T10:00:00Z", "hello from "+id,
		)},
	)), 0o644))
}

func reloadGeminiSessionPath(root, id string) string {
	return filepath.Join(root, "tmp", "project", "chats", "session-"+id+".json")
}

// pauseAfterStartup puts ingestion in the state of an idle daemon: startup
// opened watcher dispatch, then client inactivity paused collection.
func pauseAfterStartup(t *testing.T, ingestion *daemonIngestion) {
	t.Helper()
	ingestion.OpenWatcherDispatch()
	ingestion.Suspend()
	require.False(t, ingestion.Active())
}

// collectWhilePaused hands the watcher the paths a native change event would
// report, so a test does not wait out the platform's delivery latency.
func collectWhilePaused(ingestion *daemonIngestion, paths ...string) {
	ingestion.QueueWatchRetry(agentsync.WatchBatch{Paths: paths})
}

func sessionImported(t *testing.T, database *db.DB, id string) bool {
	t.Helper()
	stored, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	return stored != nil && stored.DeletedAt == nil
}

func searchIngestionArchive(t *testing.T, endpoint, query string) (http.Header, string) {
	t.Helper()
	client, err := apiclient.NewHTTPClient(endpoint, "", http.DefaultClient)
	require.NoError(t, err)
	response, err := client.GetAPIV1SearchWithResponse(t.Context(), &apiclient.GetAPIV1SearchRequestOptions{Query: &apiclient.GetAPIV1SearchQuery{Q: query}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(response.Body))
	return response.HTTPResponse.Header, string(response.Body)
}

func serveIngestionArchive(t *testing.T, cfg config.Config, database *db.DB, engine *agentsync.Engine, ingestion *daemonIngestion, options ...server.Option) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	cfg.Port = ts.Listener.Addr().(*net.TCPAddr).Port
	options = append(options, server.WithBaseContext(t.Context()))
	if ingestion != nil {
		options = append(options, server.WithIngestionFreshness(ingestion))
	}
	ts.Config.Handler = server.New(cfg, database, engine, options...).Handler()
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

func TestDaemonIngestionReloadAppliesProviderSettings(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	base := t.TempDir()
	primary := filepath.Join(base, "gemini")
	alternate := filepath.Join(base, "gemini-work")
	writeReloadGeminiSession(t, primary, "primary")
	writeReloadGeminiSession(t, alternate, "alternate")

	startup := config.Config{
		AgentDirs:      map[parser.AgentType][]string{parser.AgentGemini: {primary}},
		DisabledAgents: []parser.AgentType{parser.AgentGemini},
	}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs:      startup.AgentDirs,
		DisabledAgents: startup.DisabledAgents,
		Machine:        "test-machine",
	})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	require.False(t, sessionImported(t, database, "gemini:primary"))

	var mu sync.Mutex
	saved := startup
	load := func() (config.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		return saved, nil
	}
	ingestion := newDaemonIngestion(
		t.Context(), startup, engine, database, nil, load,
	)
	t.Cleanup(ingestion.Stop)
	ingestion.OpenWatcherDispatch()

	// The user enables Gemini and adds a second home in one saved change.
	mu.Lock()
	saved = config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini: {primary, alternate},
		},
	}
	mu.Unlock()
	reloaded, err := ingestion.ReloadProviders(t.Context())
	require.NoError(t, err)
	assert.Empty(t, reloaded.DisabledAgents)
	ingestion.applying.Wait()

	require.Equal(t, []string{primary, alternate}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
	assert.Eventually(t, func() bool {
		return sessionImported(t, database, "gemini:primary") && sessionImported(t, database, "gemini:alternate")
	}, 20*time.Second, 50*time.Millisecond, "existing sessions are discovered without a file change")
	writeReloadGeminiSession(t, alternate, "after-reload")
	require.Eventually(t, func() bool {
		return sessionImported(t, database, "gemini:after-reload")
	}, 20*time.Second, 50*time.Millisecond, "the replacement watcher imports new sessions")
}

type ingestionLifecycleFixture struct {
	cfg       config.Config
	database  *db.DB
	root      string
	engine    *agentsync.Engine
	tracker   *server.IdleTracker
	ingestion *daemonIngestion
}

func newIngestionLifecycleFixture(t *testing.T) ingestionLifecycleFixture {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	writeReloadGeminiSession(t, root, "retained")
	cfg := config.Config{Host: "127.0.0.1", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	saved := cfg
	saved.DisabledAgents = []parser.AgentType{parser.AgentGemini}
	tracker := server.NewIdleTracker(0, func() {})
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, tracker, func() (config.Config, error) { return saved, nil })
	t.Cleanup(ingestion.Stop)
	return ingestionLifecycleFixture{cfg, database, root, engine, tracker, ingestion}
}

func TestDaemonIngestionSharedCatchupPreservesLifecycle(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	f.ingestion.OpenWatcherDispatch()
	suspended := make(chan bool, 4)
	f.tracker.SetSyncIdle(time.Second, func() {
		f.ingestion.Suspend()
		suspended <- f.ingestion.Active()
	})
	trackerCtx, cancel := context.WithCancel(t.Context())
	trackerDone := make(chan struct{})
	go func() { defer close(trackerDone); f.tracker.Run(trackerCtx) }()
	stopTracker := sync.OnceFunc(func() { cancel(); <-trackerDone })
	defer stopTracker()
	waitForSuspension := func(wantActive bool) {
		timeout := time.NewTimer(20 * time.Second)
		defer timeout.Stop()
		for {
			select {
			case active := <-suspended:
				if active == wantActive {
					return
				}
			case <-timeout.C:
				require.FailNow(t, "idle tracker did not reach the expected collection state")
			}
		}
	}
	waitForSuspension(false)
	f.ingestion.applying.Wait()

	lastSync := time.Now().Add(-time.Minute)
	require.NoError(t, f.database.SetSyncState(t.Context(), "last_sync_started_at", lastSync.Format(time.RFC3339Nano)))
	writeReloadGeminiSession(t, f.root, "overnight")
	writeReloadGeminiSession(t, f.root, "old")
	oldPath := filepath.Join(f.root, "tmp", "project", "chats", "session-old.json")
	oldTime := lastSync.Add(-time.Hour)
	require.NoError(t, os.Chtimes(oldPath, oldTime, oldTime))
	assert.Never(t, func() bool { return sessionImported(t, f.database, "gemini:overnight") }, time.Second, 50*time.Millisecond, "quiet ingestion leaves the new session on disk")
	require.False(t, f.ingestion.Active(), "the idle tracker suspends collection")

	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer func() { releaseOnce(); <-finished }()
	go func() {
		defer close(finished)
		_ = f.engine.RunExclusive(func() error { close(entered); <-release; return nil })
	}()
	<-entered
	ts := serveIngestionArchive(t, f.cfg, f.database, f.engine, f.ingestion, server.WithIdleTracker(f.tracker))
	headers, _ := searchIngestionArchive(t, ts.URL, "overnight")
	assert.Equal(t, "true", headers.Get(apiclient.ArchiveStaleHeader))
	require.True(t, f.ingestion.Active(), "watching resumes before catch-up finishes")
	start := time.Now()
	headers, _ = searchIngestionArchive(t, ts.URL, "overnight")
	assert.Equal(t, "true", headers.Get(apiclient.ArchiveStaleHeader))
	assert.Less(t, time.Since(start), ingestionWaitBudget, "later readers reuse the expired budget instead of starting another wait")
	waitForSuspension(true)
	assert.True(t, f.ingestion.Active(), "an idle deadline during catch-up keeps collection alive")
	assert.True(t, f.ingestion.Pending(), "the blocked catch-up still owes an archive refresh")
	releaseOnce()
	<-finished
	waitForSuspension(false)
	stopTracker()
	f.ingestion.applying.Wait()
	require.False(t, f.ingestion.Active(), "catch-up completed after the idle deadline, so collection must stop without needing another request")
	require.True(t, sessionImported(t, f.database, "gemini:overnight"))
	assert.True(t, sessionImported(t, f.database, "gemini:old"), "wake imports copied files with preserved old modification times")
}

func TestIdleWakePreservesImportCounts(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	pauseAfterStartup(t, f.ingestion)
	writeReloadGeminiSession(t, f.root, "overnight")
	collectWhilePaused(f.ingestion, reloadGeminiSessionPath(f.root, "overnight"))
	ts := serveIngestionArchive(t, f.cfg, f.database, f.engine, f.ingestion)

	_, body := searchIngestionArchive(t, ts.URL, "overnight")
	require.Contains(t, body, "hello from overnight")
	f.ingestion.applying.Wait()

	client, err := apiclient.NewHTTPClient(ts.URL, "", http.DefaultClient)
	require.NoError(t, err)
	response, err := client.GetAPIV1SyncStatusWithResponse(t.Context())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(response.Body))
	require.NotNil(t, response.JSON200)
	assert.EqualValues(t, 1, response.JSON200.Stats.Synced)
}

func TestCatchUpPollsLiveActivity(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	cfg := f.cfg
	cfg.SyncInterval, cfg.BackgroundSyncInterval = time.Hour, 2*time.Hour
	f.ingestion.cfg.Store(&cfg)
	var polls atomic.Int64
	f.ingestion.mu.Lock()
	f.ingestion.live = &liveActivity{
		stop:    func() {},
		pollNow: func(context.Context) { polls.Add(1) },
	}
	f.ingestion.mu.Unlock()
	f.ingestion.OpenWatcherDispatch()

	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.Equal(t, int64(1), polls.Load(),
		"a background read looks for growth that no file event reported")

	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.Equal(t, int64(1), polls.Load(), "reads inside one live interval share a catch-up")

	f.ingestion.Suspend()
	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.Equal(t, int64(2), polls.Load(), "a wake after an idle pause polls too")
}

func TestReadHoldsLiveIntervalSoLaterReadsSkipCatchUp(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	cfg := f.cfg
	cfg.SyncInterval, cfg.BackgroundSyncInterval = time.Second, time.Hour
	f.ingestion.cfg.Store(&cfg)
	var polls atomic.Int64
	f.ingestion.mu.Lock()
	f.ingestion.readHold = 2 * time.Second
	f.ingestion.live = &liveActivity{
		stop:    func() {},
		pollNow: func(context.Context) { polls.Add(1) },
	}
	f.ingestion.mu.Unlock()
	f.ingestion.OpenWatcherDispatch()
	override := f.ingestion.SyncIntervalOverride()
	require.Zero(t, override.Value(), "nothing holds the live interval before a read")

	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	require.Equal(t, int64(1), polls.Load(), "the first read catches up on the changes the background interval held")
	assert.Equal(t, agentsync.LiveInterval, override.Value(), "the read holds the live interval")

	// Without the hold, a read this long after the last catch-up would start
	// another one.
	f.ingestion.mu.Lock()
	f.ingestion.lastCatchup = time.Now().Add(-time.Hour)
	f.ingestion.mu.Unlock()
	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.Equal(t, int64(1), polls.Load(), "a read during the hold leaves syncing to the live watcher")

	require.Eventually(t, func() bool { return override.Value() == 0 }, 20*time.Second, 50*time.Millisecond,
		"the hold lapses once reads stop")
	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.Equal(t, int64(2), polls.Load(), "the first read after the hold lapses catches up again")
}

func TestIdleWakeRunsPeriodicPassSkippedDuringPause(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	var passes atomic.Int64
	f.ingestion.setScheduled(func(context.Context) { passes.Add(1) })
	require.True(t, f.ingestion.AdmitScheduled(), "a running daemon admits its periodic pass")

	pauseAfterStartup(t, f.ingestion)
	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.Zero(t, passes.Load(), "a pause that skipped no pass owes none")

	f.ingestion.Suspend()
	require.False(t, f.ingestion.AdmitScheduled(), "a paused daemon turns its periodic pass away")
	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.Equal(t, int64(1), passes.Load(), "the wake runs the pass the pause skipped")
	assert.True(t, f.ingestion.AdmitScheduled())
}

func TestDaemonIngestionReloadWhileSuspended(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	f.ingestion.OpenWatcherDispatch()
	f.ingestion.Suspend()
	f.ingestion.applying.Wait()
	writeReloadGeminiSession(t, f.root, "overnight")
	_, err := f.ingestion.ReloadProviders(t.Context())
	require.NoError(t, err)
	f.ingestion.applying.Wait()
	assert.Equal(t, []parser.AgentType{parser.AgentGemini}, f.ingestion.Config().DisabledAgents)
	assert.False(t, f.ingestion.Active(), "reloading settings while suspended leaves collection suspended")
	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()
	assert.False(t, sessionImported(t, f.database, "gemini:overnight"), "catch-up uses the newly disabled provider settings")
}

func TestDaemonIngestionStopWaitsForCatchup(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	pauseAfterStartup(t, f.ingestion)
	writeReloadGeminiSession(t, f.root, "overnight")
	collectWhilePaused(f.ingestion, reloadGeminiSessionPath(f.root, "overnight"))
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer func() { releaseOnce(); <-finished }()
	go func() {
		defer close(finished)
		_ = f.engine.RunExclusive(func() error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	readerDone := make(chan struct{})
	go func() { f.ingestion.EnsureFresh(ctx); close(readerDone) }()
	require.Eventually(t, f.ingestion.Active, time.Second, time.Millisecond, "catch-up has resumed collection and is waiting for the engine")
	stop()
	<-readerDone
	stopped := make(chan struct{})
	go func() { f.ingestion.Stop(); close(stopped) }()
	assert.Never(t, func() bool {
		select {
		case <-stopped:
			return true
		default:
			return false
		}
	}, 100*time.Millisecond, time.Millisecond, "Stop must retain the archive until catch-up leaves the engine")
	releaseOnce()
	<-finished
	<-stopped
	require.Eventually(t, func() bool { return !f.ingestion.Pending() }, 5*time.Second, time.Millisecond)
}

func TestDaemonIngestionWakeKeepsStartupDispatchClosed(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	writeReloadGeminiSession(t, root, "before")
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)
	ingestion.Suspend()
	ingestion.applying.Wait()
	require.True(t, ingestion.EnsureFresh(t.Context()))
	writeReloadGeminiSession(t, root, "before-startup-ack")
	assert.Never(t, func() bool { return sessionImported(t, database, "gemini:before-startup-ack") }, time.Second, 20*time.Millisecond, "watch events wait for startup acknowledgment after wake too")
	ingestion.OpenWatcherDispatch()
	require.Eventually(t, func() bool { return sessionImported(t, database, "gemini:before-startup-ack") }, 5*time.Second, 20*time.Millisecond)
}

func TestActiveManualSyncDoesNotWaitForReloadOrReconcile(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	require.True(t, f.ingestion.Active())
	// Dispatch stays closed so only an unwanted reconcile could mark this source missing.
	require.NoError(t, os.Remove(filepath.Join(f.root, "tmp", "project", "chats", "session-retained.json")))
	var calls atomic.Int64
	runner := f.ingestion.foregroundSync(func(context.Context, func(agentsync.Progress)) (agentsync.SyncStats, error) {
		calls.Add(1)
		return agentsync.SyncStats{}, nil
	})
	f.ingestion.applyMu.Lock()
	done := make(chan struct{})
	defer func() {
		f.ingestion.applyMu.Unlock()
		<-done
	}()
	var runErr error
	go func() {
		defer close(done)
		_, runErr = runner(t.Context(), nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "active manual sync waited for the provider reload lock")
	}
	require.NoError(t, runErr)
	assert.Equal(t, int64(1), calls.Load())
	after, err := f.database.GetSessionFull(t.Context(), "gemini:retained")
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Nil(t, after.SourceMissingAt, "active manual sync leaves source reconciliation to the runner")
}

func TestArchiveWriteRoutesHandleIdleCollection(t *testing.T) {
	for _, tc := range []struct{ name, route string }{{"resync", "/resync"}, {"startup-only", "/sync?startup_only=true"}, {"nil receiver pass-through", "/sync"}} {
		t.Run(tc.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			writeReloadGeminiSession(t, root, "before")
			cfg := config.Config{Host: "127.0.0.1", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "test-machine"})
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			var ingestion *daemonIngestion
			if tc.name != "nil receiver pass-through" {
				ingestion = newDaemonIngestion(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
				t.Cleanup(ingestion.Stop)
				pauseAfterStartup(t, ingestion)
			}
			writeReloadGeminiSession(t, root, "overnight")
			if ingestion != nil {
				collectWhilePaused(ingestion, reloadGeminiSessionPath(root, "overnight"))
			}
			var syncCalls, resyncCalls atomic.Int64
			syncRunner := newForegroundSyncRunner(t.Context(), cfg, engine, database, nil)
			resyncRunner := newForegroundResyncRunner(t.Context(), cfg, engine, database)
			ts := serveIngestionArchive(t, cfg, database, engine, ingestion,
				server.WithLocalSyncRunner(ingestion.foregroundSync(withAttachedSources(nil, func(ctx context.Context, progress func(agentsync.Progress)) (agentsync.SyncStats, error) {
					syncCalls.Add(1)
					return syncRunner(ctx, progress)
				}))),
				server.WithLocalResyncRunner(server.LocalResyncRunner(ingestion.foregroundSync(withAttachedSources(nil, func(ctx context.Context, progress func(agentsync.Progress)) (agentsync.SyncStats, error) {
					resyncCalls.Add(1)
					return resyncRunner(ctx, progress)
				})))),
			)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1"+tc.route, nil)
			require.NoError(t, err)
			request.Header.Set("Origin", ts.URL)
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, response.Body.Close())
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode, string(body))
			if tc.name == "nil receiver pass-through" {
				assert.Equal(t, int64(1), syncCalls.Load())
				return
			}
			assert.True(t, sessionImported(t, database, "gemini:overnight"))
			assert.True(t, ingestion.Active(), "archive requests resume collection")
			assert.Zero(t, syncCalls.Load(), "startup-only reads use middleware catch-up")
			if tc.name == "resync" {
				assert.Equal(t, int64(1), resyncCalls.Load())
			} else {
				assert.Zero(t, resyncCalls.Load())
			}
			assert.False(t, ingestion.Pending())
		})
	}
}

// agentsview sync asks a running daemon for the changes its watchers
// collected. Until startup opens their delivery the watchers cannot vouch for
// the archive, so the daemon runs a discovery pass instead.
func TestDaemonSyncChangesOnly(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	root := filepath.Join(t.TempDir(), "gemini")
	writeReloadGeminiSession(t, root, "first")
	remote := httptest.NewServer(server.New(config.Config{
		Host: "127.0.0.1", DataDir: t.TempDir(), AuthToken: "remote-token",
	}, dbtest.OpenTestDB(t), nil).Handler())
	t.Cleanup(remote.Close)
	cfg := config.Config{
		Host:      "127.0.0.1",
		AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}},
		// The collected changes wait for this interval unless a sync asks.
		SyncInterval: time.Hour, BackgroundSyncInterval: time.Hour,
		RemoteHosts: []config.RemoteHost{
			{Host: "remote", Transport: config.RemoteTransportHTTP, URL: remote.URL, Token: "remote-token"},
			// A name that cannot resolve reads as offline on every platform.
			{Host: "offline", Transport: config.RemoteTransportHTTP, URL: "http://offline.invalid", Token: "remote-token"},
		},
	}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs, Machine: "test-machine",
	})
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, nil, nil)
	t.Cleanup(ingestion.Stop)
	tr := transport{URL: serveIngestionArchive(t, cfg, database, engine, ingestion).URL}

	stats, err := runDaemonSync(t.Context(), tr, "", false, true, nil)
	require.NoError(t, err)
	assert.False(t, stats.ChangesOnly, "before startup the daemon runs a discovery pass")
	assert.True(t, sessionImported(t, database, "gemini:first"))

	ingestion.OpenWatcherDispatch()
	writeReloadGeminiSession(t, root, "second")
	ingestion.QueueWatchRetry(agentsync.WatchBatch{Paths: []string{reloadGeminiSessionPath(root, "second")}})
	stats, err = runDaemonSync(t.Context(), tr, "", false, true, nil)
	require.NoError(t, err)
	assert.True(t, stats.ChangesOnly)
	assert.True(t, sessionImported(t, database, "gemini:second"))

	writeReloadGeminiSession(t, root, "third")
	ingestion.QueueWatchRetry(agentsync.WatchBatch{Paths: []string{reloadGeminiSessionPath(root, "third")}})
	failures, err := runDaemonRemoteSync(t.Context(), tr, "", cfg.RemoteHosts, false, true, true, nil)
	require.NoError(t, err)
	assert.Empty(t, failures, "an offline host is skipped as it is after a discovery pass")
	assert.True(t, sessionImported(t, database, "gemini:third"))
}

// A replacement watcher sees only later changes, so after Settings enables a
// provider its existing history needs a full pass before a sync can apply
// collected changes alone.
func TestDaemonSyncChangesOnlyAfterSettingsChange(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	root := filepath.Join(t.TempDir(), "gemini")
	writeReloadGeminiSession(t, root, "existing")
	startup := config.Config{
		Host:           "127.0.0.1",
		AgentDirs:      map[parser.AgentType][]string{parser.AgentGemini: {root}},
		DisabledAgents: []parser.AgentType{parser.AgentGemini},
		SyncInterval:   time.Hour, BackgroundSyncInterval: time.Hour,
	}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: startup.AgentDirs, DisabledAgents: startup.DisabledAgents, Machine: "test-machine",
	})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	enabled := startup
	enabled.DisabledAgents = nil
	ingestion := newDaemonIngestion(t.Context(), startup, engine, database, nil,
		func() (config.Config, error) { return enabled, nil })
	t.Cleanup(ingestion.Stop)
	ingestion.OpenWatcherDispatch()
	tr := transport{URL: serveIngestionArchive(t, startup, database, engine, ingestion).URL}
	_, err := ingestion.ReloadProviders(t.Context())
	require.NoError(t, err)
	ingestion.applying.Wait()

	stats, err := runDaemonSync(t.Context(), tr, "", false, true, nil)
	require.NoError(t, err)
	assert.False(t, stats.ChangesOnly, "new roots need a full pass")

	stats, err = runDaemonSync(t.Context(), tr, "", false, true, nil)
	require.NoError(t, err)
	assert.True(t, stats.ChangesOnly, "the full pass covered the new roots")
}

func TestToolIndexUpgradeWaitsForCatchup(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "gemini")
	path := filepath.Join(dir, "archive.db")
	cfg := config.Config{Host: "127.0.0.1", DBPath: path, DataDir: dir, ArchiveContent: config.ArchiveContentFull, AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	database, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	dbtest.SeedSession(t, database, "existing", "project", func(s *db.Session) { s.UserMessageCount = 2 })
	require.NoError(t, database.Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	for _, table := range []string{"tool_input_trigram_fts", "tool_result_trigram_fts", "tool_event_trigram_fts"} {
		for _, suffix := range []string{"_ai", "_ad", "_au"} {
			_, err = raw.ExecContext(t.Context(), "DROP TRIGGER IF EXISTS "+table+suffix)
			require.NoError(t, err)
		}
		_, err = raw.ExecContext(t.Context(), "DROP TABLE IF EXISTS "+table)
		require.NoError(t, err)
	}
	_, err = raw.ExecContext(t.Context(), "DELETE FROM stats WHERE key='tool_substring_index_ready'")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.True(t, database.SearchRepairPending())
	require.False(t, database.BlockingSearchRepairPending())
	writeReloadGeminiSession(t, root, "existing-file")
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{ArchiveContent: config.ArchiveContentFull, AgentDirs: cfg.AgentDirs})
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, nil, nil)
	t.Cleanup(ingestion.Stop)
	pauseAfterStartup(t, ingestion)
	writeReloadGeminiSession(t, root, "changed")
	collectWhilePaused(ingestion, reloadGeminiSessionPath(root, "changed"))
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer func() {
		releaseOnce()
		select {
		case <-finished:
		case <-time.After(20 * time.Second):
			assert.Fail(t, "exclusive engine work did not finish")
		}
	}()
	go func() {
		defer close(finished)
		_ = engine.RunExclusive(func() error { close(entered); <-release; return nil })
	}()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "exclusive engine work did not start")
	}
	result := make(chan bool, 1)
	go func() { result <- ingestion.EnsureFresh(t.Context()) }()
	require.Eventually(t, func() bool { ingestion.mu.Lock(); defer ingestion.mu.Unlock(); return ingestion.catchup != nil }, 20*time.Second, 50*time.Millisecond)
	releaseOnce()
	select {
	case fresh := <-result:
		require.True(t, fresh)
	case <-time.After(20 * time.Second):
		require.FailNow(t, "freshness wait did not finish")
	}
	require.True(t, sessionImported(t, database, "gemini:changed"))
}

func blockReloadEngine(t *testing.T, engine *agentsync.Engine) (func(), <-chan struct{}) {
	t.Helper()
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() { releaseOnce(); <-finished })
	go func() {
		defer close(finished)
		_ = engine.RunExclusive(func() error { close(entered); <-release; return nil })
	}()
	<-entered
	return releaseOnce, finished
}

func TestReloadProvidersAppliesAfterRunningSync(t *testing.T) {
	t.Run("retries a failed watcher drain", func(t *testing.T) {
		f := newIngestionLifecycleFixture(t)
		f.ingestion.OpenWatcherDispatch()
		old := f.ingestion.watchers
		flush := old.flushRetry
		var calls atomic.Int32
		attempted := make(chan struct{})
		var saved atomic.Pointer[config.Config]
		first := f.cfg
		first.DisabledAgents = []parser.AgentType{parser.AgentGemini}
		saved.Store(&first)
		f.ingestion.load = func() (config.Config, error) { return *saved.Load(), nil }
		old.flushRetry = func(ctx context.Context) error {
			if calls.Add(1) == 1 {
				close(attempted)
				return errors.New("temporary drain failure")
			}
			return flush(ctx)
		}
		_, err := f.ingestion.ReloadProviders(t.Context())
		require.NoError(t, err)
		<-attempted
		assert.Empty(t, f.ingestion.Config().DisabledAgents)
		latest := f.cfg
		root := t.TempDir()
		latest.AgentDirs = map[parser.AgentType][]string{parser.AgentGemini: {root}}
		saved.Store(&latest)
		_, err = f.ingestion.ReloadProviders(t.Context())
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return calls.Load() >= 2 && slices.Equal(f.engine.ReconciliationRootsForAgent(string(parser.AgentGemini)), []string{root})
		}, 10*time.Second, 20*time.Millisecond)
		assert.Equal(t, []string{root}, f.ingestion.Config().AgentDirs[parser.AgentGemini])
	})
	t.Run("applies removal after persistent drain failure", func(t *testing.T) {
		database := dbtest.OpenTestDB(t)
		removed, retained := t.TempDir(), t.TempDir()
		startup := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {removed, retained}}}
		engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: startup.AgentDirs, Machine: "test-machine"})
		t.Cleanup(engine.Close)
		engine.SyncAll(t.Context(), nil)
		next := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {retained}}}
		ingestion := newDaemonIngestion(t.Context(), startup, engine, database, nil, func() (config.Config, error) { return next, nil })
		t.Cleanup(ingestion.Stop)
		ingestion.OpenWatcherDispatch()
		ingestion.watchers.pauseDispatch()
		writeReloadGeminiSession(t, retained, "retained")
		require.False(t, sessionImported(t, database, "gemini:retained"))
		var calls atomic.Int32
		ingestion.watchers.flushRetry = func(context.Context) error {
			calls.Add(1)
			return errors.New("permanent drain failure")
		}
		recovery := make(chan agentsync.WatchBatch, 1)
		ingestion.onWatchersStarted = func(w *ingestionWatchers) {
			queue := w.queueRetry
			w.queueRetry = func(batch agentsync.WatchBatch) {
				queue(batch)
				if batch.FullSync {
					recovery <- batch
				}
			}
		}
		_, err := ingestion.ReloadProviders(t.Context())
		require.NoError(t, err)
		done := make(chan struct{})
		go func() { ingestion.applying.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "apply worker did not finish")
		}
		assert.EqualValues(t, 4, calls.Load())
		assert.Equal(t, []string{retained}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
		select {
		case batch := <-recovery:
			assert.True(t, batch.FullSync)
		default:
			require.FailNow(t, "replacement watcher did not receive a full sync")
		}
		require.Eventually(t, func() bool { return sessionImported(t, database, "gemini:retained") }, 20*time.Second, 50*time.Millisecond)
	})
	t.Run("shutdown stops retrying", func(t *testing.T) {
		f := newIngestionLifecycleFixture(t)
		f.ingestion.OpenWatcherDispatch()
		attempted := make(chan struct{})
		var calls atomic.Int32
		f.ingestion.watchers.flushRetry = func(context.Context) error {
			if calls.Add(1) == 1 {
				close(attempted)
			}
			return errors.New("temporary drain failure")
		}
		_, err := f.ingestion.ReloadProviders(t.Context())
		require.NoError(t, err)
		<-attempted
		// Wait until the failed drain returns and the apply worker releases its lock.
		f.ingestion.applyMu.Lock()
		assert.EqualValues(t, 1, calls.Load())
		f.ingestion.applyMu.Unlock()
		stopped := make(chan struct{})
		go func() { f.ingestion.Stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "shutdown waited for retry backoff")
		}
		assert.EqualValues(t, 1, calls.Load())
		assert.Empty(t, f.ingestion.Config().DisabledAgents)
		assert.Equal(t, []string{f.root}, f.engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
	})
	t.Run("returns without waiting for sync", func(t *testing.T) {
		f := newIngestionLifecycleFixture(t)
		releaseOnce, _ := blockReloadEngine(t, f.engine)
		result := make(chan error, 1)
		go func() { _, err := f.ingestion.ReloadProviders(t.Context()); result <- err }()
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			require.FailNow(t, "provider reload waited for a sync")
		}
		require.NotEmpty(t, f.engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
		releaseOnce()
		f.ingestion.applying.Wait()
		require.Empty(t, f.engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
	})
	t.Run("applies accepted config", func(t *testing.T) {
		f := newIngestionLifecycleFixture(t)
		f.ingestion.applyMu.Lock()
		release := sync.OnceFunc(f.ingestion.applyMu.Unlock)
		t.Cleanup(release)
		accepted := f.cfg
		accepted.DisabledAgents = []parser.AgentType{parser.AgentGemini}
		var saved atomic.Pointer[config.Config]
		saved.Store(&accepted)
		f.ingestion.load = func() (config.Config, error) { return *saved.Load(), nil }
		_, err := f.ingestion.ReloadProviders(t.Context())
		require.NoError(t, err)
		tentative := accepted
		tentative.DisabledAgents = nil
		tentative.SyncInterval = time.Minute
		saved.Store(&tentative)
		release()
		f.ingestion.applying.Wait()
		assert.Empty(t, f.engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
		assert.Equal(t, accepted.SyncInterval, f.ingestion.Config().SyncInterval)
	})
}

func TestStartupIntervalReloadKeepsCollectedChanges(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	next := f.cfg
	next.SyncInterval = 2 * time.Second
	f.ingestion.load = func() (config.Config, error) { return next, nil }
	writeReloadGeminiSession(t, f.root, "startup")
	f.ingestion.QueueWatchRetry(agentsync.WatchBatch{Paths: []string{reloadGeminiSessionPath(f.root, "startup")}})
	require.False(t, sessionImported(t, f.database, "gemini:startup"))

	_, err := f.ingestion.ReloadProviders(t.Context())
	require.NoError(t, err)
	f.ingestion.applying.Wait()
	f.ingestion.OpenWatcherDispatch()
	require.Eventually(t, func() bool { return sessionImported(t, f.database, "gemini:startup") }, 5*time.Second, 50*time.Millisecond, "startup changes must survive an interval save")
}

func TestIntervalReload(t *testing.T) {
	setup := func(t *testing.T) (*db.DB, string, *agentsync.Engine, *daemonIngestion, config.Config) {
		t.Helper()
		database := dbtest.OpenTestDB(t)
		root := t.TempDir()
		startup := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}, SyncInterval: time.Second}
		engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: startup.AgentDirs, Machine: "test-machine"})
		t.Cleanup(engine.Close)
		engine.SyncAll(t.Context(), nil)
		next := startup
		next.SyncInterval = 30 * time.Second
		ingestion := newDaemonIngestion(t.Context(), startup, engine, database, server.NewIdleTracker(0, func() {}), func() (config.Config, error) { return next, nil })
		t.Cleanup(ingestion.Stop)
		ingestion.OpenWatcherDispatch()
		return database, root, engine, ingestion, next
	}
	t.Run("replaces watcher", func(t *testing.T) {
		_, _, _, ingestion, _ := setup(t)
		old := ingestion.watchers
		_, err := ingestion.ReloadProviders(t.Context())
		require.NoError(t, err)
		ingestion.applying.Wait()
		require.NotSame(t, old, ingestion.watchers)
	})
	t.Run("does not wait for old poller", func(t *testing.T) {
		f := newIngestionLifecycleFixture(t)
		f.ingestion.OpenWatcherDispatch()
		releaseOnce, _ := blockReloadEngine(t, f.engine)
		old := f.ingestion.watchers
		require.NoError(t, old.poller.AddObligation(pollingObligation{Key: "test", Scopes: []pollingScope{{Agent: parser.AgentGemini, Root: f.root}}}))
		old.poller.requestPoll()
		require.Eventually(t, func() bool { return testutil.GoroutineBlockedOnMutexIn("PendingSubagentLinks") }, 10*time.Second, 5*time.Millisecond)
		old.flushRetry = func(context.Context) error { return nil }
		next := f.ingestion.Config()
		next.SyncInterval = time.Minute
		f.ingestion.load = func() (config.Config, error) { return next, nil }
		result := make(chan error, 1)
		go func() { _, err := f.ingestion.ReloadProviders(t.Context()); result <- err }()
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "reload waited for old poller")
		}
		require.Eventually(t, func() bool { return f.ingestion.Config().SyncInterval == time.Minute }, 5*time.Second, 20*time.Millisecond)
		next.SyncInterval = 2 * time.Minute
		go func() { _, err := f.ingestion.ReloadProviders(t.Context()); result <- err }()
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "second reload waited for old poller")
		}
		require.Eventually(t, func() bool { return f.ingestion.Config().SyncInterval == 2*time.Minute }, 5*time.Second, 20*time.Millisecond)
		releaseOnce()
		f.ingestion.applying.Wait()
	})
}

func TestReloadDrainsRemovedRoot(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	writeReloadGeminiSession(t, root, "pending")
	startup := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: startup.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	require.True(t, sessionImported(t, database, "gemini:pending"))
	next := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {}}}
	ingestion := newDaemonIngestion(t.Context(), startup, engine, database, nil, func() (config.Config, error) { return next, nil })
	t.Cleanup(ingestion.Stop)
	ingestion.OpenWatcherDispatch()
	old := ingestion.watchers
	old.pauseDispatch()
	path := reloadGeminiSessionPath(root, "pending")
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(contents), "hello from pending", "updated session")), 0o644))
	old.queueRetry(agentsync.WatchBatch{Paths: []string{reloadGeminiSessionPath(root, "pending")}})
	flush := old.flushRetry
	old.flushRetry = func(ctx context.Context) error {
		old.openDispatch()
		return flush(ctx)
	}
	_, err = ingestion.ReloadProviders(t.Context())
	require.NoError(t, err)
	ingestion.applying.Wait()
	stored, err := database.GetSessionFull(t.Context(), "gemini:pending")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.FirstMessage)
	assert.Equal(t, "updated session", *stored.FirstMessage)
	assert.Empty(t, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
}

func TestAddedSourceRootsExcludesS3(t *testing.T) {
	prev := config.Config{}
	next := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {"s3://bucket/sessions", "/local"}}}
	assert.Equal(t, []string{"/local"}, addedSourceRoots(prev, next))
}

func TestReviewRemovedRootRetriesMustPreservePendingChanges(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	removed, retained := t.TempDir(), t.TempDir()
	writeReloadGeminiSession(t, removed, "pending")
	writeReloadGeminiSession(t, retained, "retained")
	startup := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {removed, retained}}}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: startup.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	next := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {retained}}}
	ingestion := newDaemonIngestion(t.Context(), startup, engine, database, nil, func() (config.Config, error) { return next, nil })
	t.Cleanup(ingestion.Stop)
	ingestion.OpenWatcherDispatch()
	old := ingestion.watchers
	old.pauseDispatch()
	path := reloadGeminiSessionPath(removed, "pending")
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(contents), "hello from pending", "unsynced latest")), 0o600))
	old.queueRetry(agentsync.WatchBatch{Paths: []string{path}})
	var calls atomic.Int32
	flush := old.flushRetry
	old.flushRetry = func(ctx context.Context) error {
		if calls.Add(1) <= 3 {
			return errors.New("temporary archive failure")
		}
		old.openDispatch()
		return flush(ctx)
	}
	_, err = ingestion.ReloadProviders(t.Context())
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return slices.Equal(engine.ReconciliationRootsForAgent(string(parser.AgentGemini)), []string{retained})
	}, 10*time.Second, 20*time.Millisecond)
	stored, err := database.GetSessionFull(t.Context(), "gemini:pending")
	require.NoError(t, err)
	require.NotNil(t, stored.FirstMessage)
	require.Equal(t, "unsynced latest", *stored.FirstMessage)
	assert.GreaterOrEqual(t, calls.Load(), int32(4))
}

func TestReviewRemovedRootWriteBetweenDrains(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	removed, retained := t.TempDir(), t.TempDir()
	writeReloadGeminiSession(t, removed, "gap")
	writeReloadGeminiSession(t, retained, "gap-retained")
	startup := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {removed, retained}}}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: startup.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	next := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {retained}}}
	ingestion := newDaemonIngestion(t.Context(), startup, engine, database, nil, func() (config.Config, error) { return next, nil })
	t.Cleanup(ingestion.Stop)
	ingestion.OpenWatcherDispatch()
	old := ingestion.watchers
	old.pauseDispatch()
	flush := old.flushRetry
	calls := 0
	old.flushRetry = func(ctx context.Context) error {
		old.openDispatch()
		err := flush(ctx)
		calls++
		if calls == 1 && err == nil {
			old.pauseDispatch()
			path := reloadGeminiSessionPath(removed, "gap")
			contents, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			if e = os.WriteFile(path, []byte(strings.ReplaceAll(string(contents), "hello from gap", "gap latest")), 0o600); e != nil {
				return e
			}
			old.queueRetry(agentsync.WatchBatch{Paths: []string{path}})
		}
		return err
	}
	_, err := ingestion.ReloadProviders(t.Context())
	require.NoError(t, err)
	ingestion.applying.Wait()
	stored, err := database.GetSessionFull(t.Context(), "gemini:gap")
	require.NoError(t, err)
	require.NotNil(t, stored.FirstMessage)
	require.Equal(t, "gap latest", *stored.FirstMessage)
}

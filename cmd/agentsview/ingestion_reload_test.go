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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/artifact"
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

func TestQueueWatchRetryTransfersAfterWatcherReplacement(t *testing.T) {
	t.Parallel()
	batch := agentsync.WatchBatch{Paths: []string{"session.json"}}
	var received []agentsync.WatchBatch
	replacement := &ingestionWatchers{queueRetry: func(batch agentsync.WatchBatch) {
		received = append(received, batch)
	}}
	ingestion := &daemonIngestion{}
	ingestion.watchers = &ingestionWatchers{queueRetry: func(agentsync.WatchBatch) {
		ingestion.mu.Lock()
		ingestion.watchers = replacement
		ingestion.mu.Unlock()
	}}

	assert.True(t, ingestion.QueueWatchRetry(batch))
	assert.Equal(t, []agentsync.WatchBatch{batch}, received)
}

func TestQueueWatchRetryStopsDuringEnqueue(t *testing.T) {
	t.Parallel()
	ingestion := &daemonIngestion{}
	ingestion.watchers = &ingestionWatchers{queueRetry: func(agentsync.WatchBatch) {
		ingestion.mu.Lock()
		ingestion.stopped = true
		ingestion.mu.Unlock()
	}}

	assert.False(t, ingestion.QueueWatchRetry(agentsync.WatchBatch{FullSync: true}))
}

func TestQueueWatchRetryWhenWatcherCollectionFails(t *testing.T) {
	t.Setenv("T3CODE_HOME", t.TempDir())
	original := startFileWatcherCollection
	t.Cleanup(func() { startFileWatcherCollection = original })
	startFileWatcherCollection = func(*agentsync.Watcher) error { return errors.New("collection failed") }

	watcher := startFileWatcher(config.Config{}, time.Second, nil, func(context.Context, agentsync.WatchBatch) error { return nil }, agentsync.WatcherOptions{})
	t.Cleanup(watcher.stop)
	ingestion := &daemonIngestion{watchers: &ingestionWatchers{queueRetry: watcher.queueRetry}}
	assert.False(t, ingestion.QueueWatchRetry(agentsync.WatchBatch{FullSync: true}))
}

func TestDaemonIngestionReloadAppliesProviderSettings(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	f := newIngestionLifecycleFixture(t)
	f.ingestion.mu.Lock()
	f.ingestion.catchupBudget = 300 * time.Millisecond //nolint:kennlint // deadlinetest: the held engine keeps catch-up blocked, so the budget always runs out
	f.ingestion.mu.Unlock()
	f.ingestion.OpenWatcherDispatch()
	suspended := make(chan bool, 4)
	f.tracker.SetSyncIdle(200*time.Millisecond, func() { //nolint:kennlint // deadlinetest: the test waits for each suspension and checks its state, not its timing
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
	// A later reader that started its own wait would now wait an hour; one
	// that reuses the expired shared deadline returns at once.
	f.ingestion.mu.Lock()
	f.ingestion.catchupBudget = time.Hour
	f.ingestion.mu.Unlock()
	client, err := apiclient.NewHTTPClient(ts.URL, "", http.DefaultClient)
	require.NoError(t, err)
	var later *apiclient.GetAPIV1SearchResp
	requireReturns(t, "a later reader during the blocked catch-up", func() {
		later, err = client.GetAPIV1SearchWithResponse(t.Context(), &apiclient.GetAPIV1SearchRequestOptions{Query: &apiclient.GetAPIV1SearchQuery{Q: "overnight"}})
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, later.StatusCode, string(later.Body))
	assert.Equal(t, "true", later.HTTPResponse.Header.Get(apiclient.ArchiveStaleHeader))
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestFolderExchangeAfterForegroundSync(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		remote    bool
		stats     agentsync.SyncStats
		err       error
		wantStale bool
	}{
		{name: "complete"},
		{name: "complete with remote", remote: true},
		{name: "incomplete", stats: agentsync.SyncStats{Deferred: 1}, wantStale: true},
		{name: "failed during repair", err: os.ErrPermission, wantStale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newIngestionLifecycleFixture(t)
			f.cfg.AuthToken = "test-token"
			f.cfg.SyncInterval, f.cfg.BackgroundSyncInterval = time.Hour, 2*time.Hour
			if tc.remote {
				remote := httptest.NewServer(server.New(config.Config{
					Host: "127.0.0.1", DataDir: t.TempDir(), AuthToken: "remote-token",
				}, dbtest.OpenTestDB(t), nil).Handler())
				t.Cleanup(remote.Close)
				f.cfg.RemoteHosts = []config.RemoteHost{{Host: "remote", Transport: config.RemoteTransportHTTP, URL: remote.URL, Token: "remote-token"}}
			}
			d := f.ingestion
			d.cfg.Store(&f.cfg)
			exchange := func(context.Context, server.ArtifactExchangeRequest) (artifact.SyncResult, error) {
				return artifact.SyncResult{}, nil
			}
			ts := serveIngestionArchive(t, f.cfg, f.database, f.engine, d, server.WithArtifactExchangeRunner(exchange))
			tr := transport{URL: ts.URL}
			if tc.remote {
				failures, err := runDaemonRemoteSync(t.Context(), tr, f.cfg.AuthToken, f.cfg.RemoteHosts, false, true, true, nil)
				require.NoError(t, err)
				require.Empty(t, failures)
				// The request's read hold can expire during a long remote sync.
				d.mu.Lock()
				d.releaseReadHoldLocked()
				d.mu.Unlock()
			} else {
				run := d.foregroundSync(func(context.Context, func(agentsync.Progress)) (agentsync.SyncStats, error) {
					return tc.stats, tc.err
				})
				_, err := run(t.Context(), nil)
				require.ErrorIs(t, err, tc.err)
			}

			// The watcher's startup pass won't finish within the reader budget.
			release := make(chan struct{})
			defer close(release)
			var flushed atomic.Bool
			d.watchers.flushPending = func(context.Context) error {
				flushed.Store(true)
				<-release
				return tc.err
			}
			d.OpenWatcherDispatch()
			if tc.err != nil {
				require.NoError(t, f.database.ResumeImportIndexes(t.Context()))
				require.True(t, f.database.BlockingSearchRepairPending())
			}
			ctx, stale := apiclient.TrackArchiveFreshness(t.Context(), nil)
			_, err := runDaemonArtifactExchange(ctx, tr, f.cfg.AuthToken, t.TempDir(), false)
			require.NoError(t, err)
			assert.Equal(t, tc.wantStale, stale())
			if !tc.wantStale {
				assert.False(t, flushed.Load())
			}
		})
	}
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

func TestDaemonWatchBatchClearsEmptiedJunieIndexMetadata(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	events := filepath.Join(root, "session-one", "events.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(events), 0o755))
	require.NoError(t, os.WriteFile(events, []byte(`{"kind":"UserPromptEvent","prompt":"Keep me","timestampMs":1704067201000}`+"\n"), 0o600))
	index := filepath.Join(root, "index.jsonl")
	require.NoError(t, os.WriteFile(index, []byte(`{"sessionId":"session-one","taskName":"Old title","projectDir":"/work/demo"}`+"\n"), 0o600))
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentJunie: {root}}}
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	session, err := database.GetSessionFull(t.Context(), "junie:session-one")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.Equal(t, "demo", session.Project)

	require.NoError(t, os.Truncate(index, 0))
	require.NoError(t, ingestion.syncWatchBatch(t.Context(), agentsync.WatchBatch{Paths: []string{index}}))
	session, err = database.GetSessionFull(t.Context(), "junie:session-one")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SessionName)
	assert.Equal(t, "junie", session.Project)
}

func TestDaemonWatchBatchSkipsOpenCodeSHMDuringSync(t *testing.T) {
	t.Parallel()
	openCode, gemini := t.TempDir(), t.TempDir()
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentOpenCode: {openCode},
		parser.AgentGemini:   {gemini},
	}}
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)

	release, finished := blockReloadEngine(t, engine)
	shm := filepath.Join(openCode, "opencode.db-shm")
	result := make(chan error, 1)
	go func() {
		result <- ingestion.syncWatchBatch(t.Context(), agentsync.WatchBatch{Paths: []string{shm}})
	}()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		release()
		<-result
		require.FailNow(t, "OpenCode shared memory change waited for the running sync")
	}
	release()
	<-finished

	writeReloadGeminiSession(t, gemini, "new")
	require.NoError(t, ingestion.syncWatchBatch(t.Context(), agentsync.WatchBatch{
		Paths: []string{shm, reloadGeminiSessionPath(gemini, "new")},
	}))
	assert.True(t, sessionImported(t, database, "gemini:new"))
}

func TestReloadProvidersAppliesAfterRunningSync(t *testing.T) {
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
}

func TestStartupIntervalReloadKeepsCollectedChanges(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	prev := config.Config{}
	next := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {"s3://bucket/sessions", "/local"}}}
	assert.Equal(t, []string{"/local"}, addedSourceRoots(prev, next))
}

func TestReloadKeepsSessionsWhenEnabledRootIsUnavailable(t *testing.T) {
	for _, missing := range []string{"root", "session subtree"} {
		t.Run(missing, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			root := filepath.Join(t.TempDir(), "gemini")
			writeReloadGeminiSession(t, root, "retained")
			enabled := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: enabled.AgentDirs})
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			stored, err := database.GetSessionFull(t.Context(), "gemini:retained")
			require.NoError(t, err)
			require.NotNil(t, stored)
			disabled := enabled
			disabled.DisabledAgents = []parser.AgentType{parser.AgentGemini}
			engine.ReconfigureSources(engineSourceConfig(disabled))
			path := root
			if missing == "session subtree" {
				path = filepath.Join(root, "tmp")
			}
			require.NoError(t, os.Rename(path, path+"-offline"))
			ingestion := newDaemonIngestion(t.Context(), disabled, engine, database, nil, func() (config.Config, error) { return enabled, nil })
			t.Cleanup(ingestion.Stop)
			ingestion.OpenWatcherDispatch()
			_, err = ingestion.ReloadProviders(t.Context())
			require.NoError(t, err)
			ingestion.applying.Wait()
			require.NoError(t, ingestion.watchers.flushRetry(t.Context()))
			stored, err = database.GetSessionFull(t.Context(), "gemini:retained")
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Nil(t, stored.SourceMissingAt)
		})
	}
}

func TestCollectionGapFollowsSyncInterval(t *testing.T) {
	for _, tc := range []struct {
		name         string
		syncInterval time.Duration
		hold         time.Duration
		paused       bool
		want         time.Duration
	}{
		{"background", time.Hour, 0, false, 2 * time.Hour},
		{"read hold keeps a long sync interval", time.Hour, agentsync.LiveInterval, false, time.Hour},
		{"read hold with default sync interval", 5 * time.Second, agentsync.LiveInterval, false, 5 * time.Second},
		{"shorter held interval", time.Hour, time.Second, false, time.Second},
		{"paused", time.Hour, agentsync.LiveInterval, true, collectionPaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{SyncInterval: tc.syncInterval, BackgroundSyncInterval: 2 * time.Hour}
			d := &daemonIngestion{paused: tc.paused}
			d.cfg.Store(&cfg)
			release := d.syncInterval.Hold(tc.hold)
			t.Cleanup(release)
			assert.Equal(t, tc.want, d.collectionGap())
		})
	}
}

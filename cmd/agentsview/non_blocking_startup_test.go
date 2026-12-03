package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/embedlocal"
)

func TestDeferredLiveVectorServingDoesNotBlockStartup(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))

	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(inspectRelease) }) }
	t.Cleanup(release)

	oldInspect := inspectLocalEmbeddings
	t.Cleanup(func() { inspectLocalEmbeddings = oldInspect })
	inspectLocalEmbeddings = func(ctx context.Context, _ embedlocal.Options) (embedlocal.Status, error) {
		enteredOnce.Do(func() { close(inspectEntered) })
		select {
		case <-inspectRelease:
			return embedlocal.Status{DownloadBytes: 1024}, nil
		case <-ctx.Done():
			return embedlocal.Status{}, ctx.Err()
		}
	}

	// Constructor returns immediately without touching local embeddings or vectors.db.
	owner, err := newDeferredLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	status, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.True(t, status.Busy, "deferred vector serving must report Busy before startup finishes")

	owner.Start()
	select {
	case <-inspectEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred vector startup did not begin in background")
	}

	// Early notifications received during startup must be buffered and cleared once Start completes.
	owner.Notify(false)
	owner.Notify(true)
	owner.mu.Lock()
	assert.True(t, owner.pendingSyncNotify)
	assert.True(t, owner.pendingRecallNotify)
	owner.mu.Unlock()

	// Status remains responsive and non-blocking while background init is blocked.
	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.True(t, status.Busy)

	release()
	owner.waitStartup()

	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy)
	owner.mu.Lock()
	assert.False(t, owner.pendingSyncNotify)
	assert.False(t, owner.pendingRecallNotify)
	owner.mu.Unlock()
}

func TestDeferredLiveVectorServingRejectsInvalidBackstopInterval(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	cfg := config.Config{DataDir: dir}
	cfg.Vector.Enabled = true
	cfg.Vector.Embed.BackstopInterval = "not-a-duration"

	_, err := newDeferredLiveVectorServing(t.Context(), cfg, database, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backstop_interval")
}

func TestDeferredLiveVectorServingCloseBeforeStartAndStartFailure(t *testing.T) {
	t.Run("close before start returns cleanly", func(t *testing.T) {
		dir := t.TempDir()
		database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
		cfg := config.Config{DataDir: dir}

		owner, err := newDeferredLiveVectorServing(t.Context(), cfg, database, nil, nil)
		require.NoError(t, err)
		require.NoError(t, owner.Close())
		// Starting after Close must be a safe no-op.
		owner.Start()
		owner.waitStartup()
	})

	t.Run("background start failure records error and unavailable reason", func(t *testing.T) {
		dir := t.TempDir()
		database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
		cfg := config.Config{DataDir: dir}
		cfg.Vector.Enabled = true
		cfg.Vector.Embed.BackstopInterval = "1h"
		// An invalid embeddings config (no server configured) triggers a setupVectorServing error in background.
		cfg.Vector.Embeddings.Model = "test-model"

		owner, err := newDeferredLiveVectorServing(t.Context(), cfg, database, nil, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, owner.Close()) }()

		assert.Contains(t, owner.UnavailableReason(), "initializing")
		owner.Start()
		owner.waitStartup()

		status, err := owner.SetupStatus(t.Context())
		require.NoError(t, err)
		assert.False(t, status.Busy)
		assert.NotEmpty(t, status.Error)
		assert.Contains(t, owner.UnavailableReason(), "initialization failed")
	})
}

func TestDeferredWatcherInstallCatchesFilesWrittenAfterStartupSync(t *testing.T) {
	dir := t.TempDir()
	geminiDir := filepath.Join(dir, "gemini")
	cfg := config.Config{
		DataDir:                dir,
		DBPath:                 filepath.Join(dir, "sessions.db"),
		SyncInterval:           10 * time.Millisecond,
		BackgroundSyncInterval: 10 * time.Millisecond,
		AgentDirs:              map[parser.AgentType][]string{parser.AgentGemini: {geminiDir}},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
	})
	t.Cleanup(engine.Close)

	ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	defer ingestion.Stop()

	watchEntered := make(chan struct{})
	watchRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseWatch := func() { releaseOnce.Do(func() { close(watchRelease) }) }
	t.Cleanup(releaseWatch)

	ingestion.startWatchersFn = func(c config.Config) *ingestionWatchers {
		close(watchEntered)
		<-watchRelease
		return ingestion.startWatchers(c)
	}

	// Start watcher registration in the background and block it before watches attach.
	ingestion.StartWatchers()
	select {
	case <-watchEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred watcher registration did not start")
	}

	// Simulate startup sync finishing and opening dispatch before watchers finish installing.
	_ = engine.SyncAll(t.Context(), nil)
	ingestion.OpenWatcherDispatch()

	// Write a session file in the gap after startup sync completed and before
	// recursive watch registration finished.
	writeReloadGeminiSession(t, geminiDir, "gap-session")
	require.False(t, sessionImported(t, database, "gemini:gap-session"))

	// Release watcher installation: StartWatchers must queue a catch-up pass
	// so the gap-window session is imported without waiting on a periodic timer.
	releaseWatch()
	require.Eventually(t, func() bool {
		return sessionImported(t, database, "gemini:gap-session")
	}, 10*time.Second, 50*time.Millisecond, "deferred watcher installation must catch files written after startup sync")
}

func TestReplicaServeReachesReadinessBeforeStartBackgroundCompletes(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	ln, port := listenLoopback(t)
	cfg := config.Config{
		DataDir: dir,
		Host:    "127.0.0.1",
		Port:    port,
	}
	srv := server.New(cfg, database, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	bgStarted := make(chan struct{})
	bgRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(bgRelease) }) }
	t.Cleanup(release)

	// startStoreBackground blocks synchronously until bgRelease closes. If
	// runPreparedReplicaServe invoked startStoreBackground before starting the
	// HTTP server on ln, the /api/ping request below would block forever
	// because http.Serve would never run while startStoreBackground is blocked.
	startup := replicaServeStartup{
		cfg:    cfg,
		ctx:    ctx,
		rtOpts: serveRuntimeOptions{Mode: "pg-serve", Listener: ln},
		srv:    srv,
		cleanup: func() {
			cancel()
		},
		startStoreBackground: func() {
			close(bgStarted)
			select {
			case <-bgRelease:
			case <-ctx.Done():
			}
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- runPreparedReplicaServe("pg", startup)
	}()

	select {
	case <-bgStarted:
	case err := <-errCh:
		require.FailNowf(t, "replica serve exited early", "err=%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "replica serve did not reach readiness and invoke startStoreBackground")
	}

	// HTTP /api/ping must answer 200 OK while startStoreBackground is still
	// synchronously blocked, proving HTTP serving started before it.
	reqCtx, reqCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer reqCancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+ln.Addr().String()+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	release()
	cancel()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			require.NoError(t, err)
		}
	case <-time.After(10 * time.Second):
		require.FailNow(t, "replica serve did not shut down cleanly")
	}
}

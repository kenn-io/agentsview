package main

import (
	"context"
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
	owner := newDeferredLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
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

	// Status remains responsive and non-blocking while background init is blocked.
	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.True(t, status.Busy)

	release()
	owner.WaitStartup()

	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy)
}

func TestDeferredIngestionHandlesPreWatcherOperations(t *testing.T) {
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude")
	cfg := config.Config{
		DataDir:                dir,
		DBPath:                 filepath.Join(dir, "sessions.db"),
		SyncInterval:           time.Second,
		BackgroundSyncInterval: 5 * time.Second,
		AgentDirs:              map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
	})
	t.Cleanup(engine.Close)

	ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	defer ingestion.Stop()

	// Pre-watcher calls must not block or panic while recursive watch walks have not started.
	ingestion.QueueWatchRetry(agentsync.WatchBatch{FullSync: true})
	ingestion.OpenWatcherDispatch()
	require.NoError(t, ingestion.FlushPending(t.Context()))
	ingestion.Suspend()

	// Starting watchers asynchronously installs them and Stop joins cleanly.
	ingestion.StartWatchers()
	require.Eventually(t, func() bool {
		ingestion.mu.Lock()
		defer ingestion.mu.Unlock()
		return ingestion.watchers != nil && len(ingestion.pendingRetries) == 0
	}, 10*time.Second, time.Second)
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
			go func() {
				select {
				case <-bgRelease:
				case <-ctx.Done():
				}
			}()
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- runPreparedReplicaServe("pg", startup)
	}()

	// Wait until StartBackground fires — which only happens AFTER HTTP listen + readiness.
	select {
	case <-bgStarted:
	case err := <-errCh:
		require.FailNowf(t, "replica serve exited early", "err=%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "replica serve did not reach readiness and start background work")
	}

	// HTTP /api/ping must already answer while background maintenance is still blocked.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	release()
	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "replica serve did not shut down cleanly")
	}
}

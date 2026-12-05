package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/vector"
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

	// Disabled vector serving must NOT report Busy before startup finishes so
	// EmbeddingsSettings renders Disabled instead of spinning.
	status, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy, "disabled vector serving must not report Busy before startup finishes")

	owner.Start()
	select {
	case <-inspectEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred vector startup did not begin in background")
	}

	// Status remains responsive and non-blocking while background init is blocked.
	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy)

	release()
	owner.waitStartup()

	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy)
}

type startupReadFactory struct {
	parser.ProviderFactory
	liveEntered, oldEntered chan struct{}
	liveRelease, oldRelease <-chan struct{}
	liveParsed              chan struct{}
	batchGate               *startupBatchGate
}

func (f startupReadFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return startupReadProvider{Provider: f.ProviderFactory.NewProvider(cfg), liveEntered: f.liveEntered, oldEntered: f.oldEntered, liveRelease: f.liveRelease, oldRelease: f.oldRelease, liveParsed: f.liveParsed, batchGate: f.batchGate}
}

// startupBatchGate leaves later reads pending after the live handoff.
type startupBatchGate struct {
	firstRelease <-chan struct{}
	firstEntered chan struct{}
	laterRelease <-chan struct{}
	laterEntered chan struct{}
	liveReads    atomic.Int32
}

type startupReadProvider struct {
	parser.Provider
	liveEntered, oldEntered chan struct{}
	liveRelease, oldRelease <-chan struct{}
	liveParsed              chan struct{}
	batchGate               *startupBatchGate
}

func (p startupReadProvider) DiscoverEach(ctx context.Context, visit func(parser.SourceRef) error) error {
	discover := p.Provider.(parser.StreamingDiscoverer).DiscoverEach
	if p.batchGate == nil {
		return discover(ctx, visit)
	}
	var rest []parser.SourceRef
	if err := discover(ctx, func(src parser.SourceRef) error {
		if filepath.Base(src.DisplayPath) == "session-aaa.json" {
			return visit(src)
		}
		rest = append(rest, src)
		return nil
	}); err != nil {
		return err
	}
	for _, src := range rest {
		if err := visit(src); err != nil {
			return err
		}
	}
	return nil
}

func (p startupReadProvider) SourceForReconciliation(ctx context.Context, path, project string) (parser.SourceRef, bool, error) {
	return p.Provider.(parser.ReconciliationSourceResolver).SourceForReconciliation(ctx, path, project)
}

func (p startupReadProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	var entered chan struct{}
	var release <-chan struct{}
	switch filepath.Base(req.Source.DisplayPath) {
	case "session-live.json", "session-aaa.json", "live.jsonl":
		entered, release = p.liveEntered, p.liveRelease
	case "session-old.json":
		entered, release = p.oldEntered, p.oldRelease
	default:
		if p.batchGate != nil && strings.HasPrefix(filepath.Base(req.Source.DisplayPath), "session-batch-") {
			select {
			case p.batchGate.firstEntered <- struct{}{}:
			default:
			}
			select {
			case <-p.batchGate.firstRelease:
			case <-ctx.Done():
			}
			if p.batchGate.liveReads.Load() > 1 {
				select {
				case p.batchGate.laterEntered <- struct{}{}:
				default:
				}
				select {
				case <-p.batchGate.laterRelease:
				case <-ctx.Done():
				}
			}
		}
		return p.Provider.Parse(ctx, req)
	}
	select {
	case entered <- struct{}{}:
	default:
	}
	select {
	case <-release:
	case <-ctx.Done():
	}
	outcome, err := p.Provider.Parse(ctx, req)
	if entered == p.liveEntered {
		if p.batchGate != nil {
			p.batchGate.liveReads.Add(1)
		}
		select {
		case p.liveParsed <- struct{}{}:
		default:
		}
	}
	return outcome, err
}

func TestIncrementalStartupReadsLiveWrite(t *testing.T) {
	isolateServeTestHome(t)
	cfg := testConfigWithClaudeFixture(t)
	root := filepath.Join(t.TempDir(), "gemini")
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentGemini: {root}}
	cfg.Host = "127.0.0.1"
	cfg.SyncInterval = 10 * time.Millisecond
	cfg.BackgroundSyncInterval = 10 * time.Millisecond
	writeReloadGeminiSession(t, root, "aaa")
	var seed bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
	seedDB, err := db.OpenDaemonWithProgress(t.Context(), cfg.DBPath, cfg.ArchiveContent, nil)
	require.NoError(t, err)
	require.NoError(t, seedDB.RepairMessageFTS(t.Context()))
	require.NoError(t, seedDB.Close())
	for i := range 12 {
		writeReloadGeminiSession(t, root, fmt.Sprintf("batch-%02d", i))
	}
	writeReloadGeminiSession(t, root, "old")
	// Make the archived live session eligible for a startup read.
	writeReloadGeminiSession(t, root, "aaa")
	now := time.Now()
	require.NoError(t, os.Chtimes(reloadGeminiSessionPath(root, "aaa"), now, now.Add(time.Minute)))
	liveEntered, oldEntered := make(chan struct{}, 1), make(chan struct{}, 1)
	liveRelease, oldRelease := make(chan struct{}), make(chan struct{})
	releaseLive := sync.OnceFunc(func() { close(liveRelease) })
	t.Cleanup(releaseLive)
	releaseOld := sync.OnceFunc(func() { close(oldRelease) })
	t.Cleanup(releaseOld)
	factory, ok := parser.ProviderFactoryByType(parser.AgentGemini)
	require.True(t, ok)
	liveParsed := make(chan struct{}, 1)
	laterRelease := make(chan struct{})
	releaseLater := sync.OnceFunc(func() { close(laterRelease) })
	t.Cleanup(releaseLater)
	gate := &startupBatchGate{firstRelease: oldRelease, firstEntered: make(chan struct{}, 1), laterRelease: laterRelease, laterEntered: make(chan struct{}, 1)}
	var ingestion *daemonIngestion
	path := reloadGeminiSessionPath(root, "aaa")
	watcherEvent := make(chan struct{})
	var eventOnce sync.Once
	base := startRestartServe(t, cfg, serveOptions{
		providerFactories: []parser.ProviderFactory{startupReadFactory{factory, liveEntered, oldEntered, liveRelease, oldRelease, liveParsed, gate}},
		configureIngestion: func(d *daemonIngestion) {
			ingestion = d
			d.startWatchersFn = func(c config.Config) *ingestionWatchers {
				poller := newUnwatchedPollCoordinator(d.ctx, d.engine, d.idleTracker, d.collectionGap)
				watcher := startFileWatcher(c, c.BackgroundSyncFloor(), d.engine, func(ctx context.Context, batch agentsync.WatchBatch) error {
					for _, changed := range batch.Paths {
						if changed == path {
							eventOnce.Do(func() { close(watcherEvent) })
						}
					}
					return d.syncWatchBatch(ctx, batch)
				}, agentsync.WatcherOptions{MinIntervalOverride: &d.syncInterval, LiveInterval: c.SyncInterval})
				return &ingestionWatchers{stopWatcher: watcher.stop, openDispatch: watcher.openDispatch, pauseDispatch: watcher.pauseDispatch, queueRetry: watcher.queueRetry, flushPending: watcher.flushPending, flushRetry: watcher.flushRetry, poller: poller}
			}
		},
	})
	select {
	case <-liveEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup did not start reading the live session")
	}
	releaseLive()
	select {
	case <-liveParsed:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup did not finish reading the live session")
	}
	select {
	case <-gate.firstEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup did not start reading another session")
	}
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON("aaa", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:02:00Z", []map[string]any{
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "hello from live"),
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:02:00Z", "new live message"),
	})), 0o644))
	select {
	case <-watcherEvent:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watcher did not start the live change")
	}
	// Keep the request waiting while the test controls the parser handoff.
	ingestion.mu.Lock()
	ingestion.catchupBudget = 30 * time.Second
	ingestion.mu.Unlock()
	ingestion.Suspend()
	require.True(t, ingestion.Pending())
	require.False(t, ingestion.database.BlockingSearchRepairPending())
	page := make(chan string, 1)
	pageErr := make(chan error, 1)
	go func() {
		resp, err := http.Get(base + "/api/v1/sessions/gemini:aaa/messages")
		if err != nil {
			pageErr <- err
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			pageErr <- err
			return
		}
		page <- string(body)
	}()
	require.Eventually(t, func() bool {
		ingestion.mu.Lock()
		defer ingestion.mu.Unlock()
		return ingestion.catchup != nil
	}, 10*time.Second, 10*time.Millisecond, "page did not start its fresh read")
	releaseOld()
	select {
	case <-gate.laterEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup did not resume with later reads pending")
	}
	select {
	case contents := <-page:
		require.Contains(t, contents, "new live message")
	case err := <-pageErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "page did not return the live message")
	}
	require.Contains(t, restartGet(t, base+"/api/v1/sync/status"), `"startup_pending":true`)
	releaseLater()
}

func TestSessionReadDuringWatcherSetup(t *testing.T) {
	isolateServeTestHome(t)
	cfg := testConfigWithClaudeFixture(t)
	root := filepath.Join(t.TempDir(), "gemini")
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentGemini: {root}}
	cfg.Host = "127.0.0.1"
	writeReloadGeminiSession(t, root, "live")
	var seed bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
	for i := range 12 {
		writeReloadGeminiSession(t, root, fmt.Sprintf("other-%02d", i))
	}
	entered, release := make(chan struct{}), make(chan struct{})
	releaseWatchers := sync.OnceFunc(func() { close(release) })
	base := startRestartServe(t, cfg, serveOptions{configureIngestion: func(d *daemonIngestion) {
		d.startWatchersFn = func(c config.Config) *ingestionWatchers {
			close(entered)
			<-release
			return d.startWatchers(c)
		}
	}})
	t.Cleanup(releaseWatchers)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watcher setup did not start")
	}
	path := reloadGeminiSessionPath(root, "live")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON("live", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:02:00Z", []map[string]any{
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "hello from live"),
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:02:00Z", "new live message"),
	})), 0o644))
	require.Contains(t, restartGet(t, base+"/api/v1/sessions/gemini:live/messages"), "new live message")
	require.Contains(t, restartGet(t, base+"/api/v1/sync/status"), `"startup_pending":true`)
}

func TestIncrementalStartupWaitsForWatcherSetup(t *testing.T) {
	isolateServeTestHome(t)
	cfg := testConfigWithClaudeFixture(t)
	root := filepath.Join(t.TempDir(), "gemini")
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentGemini: {root}}
	cfg.Host = "127.0.0.1"
	writeReloadGeminiSession(t, root, "live")
	var seed bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
	path := reloadGeminiSessionPath(root, "live")

	// Fill one startup write batch while the unrelated old session remains
	// blocked. The live session must be in that saved batch before catch-up ends.
	for i := range 99 {
		writeReloadGeminiSession(t, root, fmt.Sprintf("batch-%02d", i))
	}
	writeReloadGeminiSession(t, root, "old")

	liveEntered, oldEntered := make(chan struct{}, 1), make(chan struct{}, 1)
	liveRelease, oldRelease := make(chan struct{}), make(chan struct{})
	watchersEntered := make(chan struct{})
	watchersRelease := make(chan struct{})
	releaseLive := sync.OnceFunc(func() { close(liveRelease) })
	releaseWatchers := sync.OnceFunc(func() { close(watchersRelease) })
	releaseOld := sync.OnceFunc(func() { close(oldRelease) })
	t.Cleanup(releaseLive)
	t.Cleanup(releaseOld)
	factory, ok := parser.ProviderFactoryByType(parser.AgentGemini)
	require.True(t, ok)
	var watchersEnteredOnce sync.Once
	base := startRestartServe(t, cfg, serveOptions{
		providerFactories: []parser.ProviderFactory{startupReadFactory{factory, liveEntered, oldEntered, liveRelease, oldRelease, nil, nil}},
		configureIngestion: func(ingestion *daemonIngestion) {
			ingestion.startWatchersFn = func(c config.Config) *ingestionWatchers {
				watchersEnteredOnce.Do(func() { close(watchersEntered) })
				<-watchersRelease
				return ingestion.startWatchers(c)
			}
		},
	})
	t.Cleanup(releaseWatchers)
	select {
	case <-watchersEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watcher setup did not start")
	}
	select {
	case <-liveEntered:
		require.FailNow(t, "startup read a session before watcher setup finished")
	//nolint:kennlint // deadlinetest: assert the session is not read while watcher registration is blocked.
	case <-time.After(200 * time.Millisecond):
	}
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON("live", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:02:00Z", []map[string]any{
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "hello from live"),
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:02:00Z", "new live message"),
	})), 0o644))
	now := time.Now()
	require.NoError(t, os.Chtimes(path, now, now.Add(time.Minute)))
	releaseWatchers()
	select {
	case <-liveEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup did not read the live session after watcher setup")
	}
	select {
	case <-oldEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup catch-up did not continue to another session")
	}
	releaseLive()
	require.Contains(t, restartGet(t, base+"/api/v1/sync/status"), `"startup_pending":true`)
	require.Eventually(t, func() bool {
		return strings.Contains(strings.Join(restartContents(t, base+"/api/v1/sessions/gemini:live/messages"), "\n"), "new live message")
	}, 10*time.Second, 50*time.Millisecond)
	releaseOld()
	require.Eventually(t, func() bool {
		return strings.Contains(restartGet(t, base+"/api/v1/sessions/gemini:live/messages"), "new live message")
	}, 10*time.Second, 50*time.Millisecond)
}

func TestIncrementalStartupCompletesOrdinaryRestart(t *testing.T) {
	isolateServeTestHome(t)
	cfg := testConfigWithClaudeFixture(t)
	root := t.TempDir()
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentGemini: {root}}
	cfg.Host = "127.0.0.1"
	writeReloadGeminiSession(t, root, "live")
	var seed bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
	path := reloadGeminiSessionPath(root, "live")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON("live", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:02:00Z", []map[string]any{
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "hello from live"),
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:02:00Z", "new live message"),
	})), 0o644))
	now := time.Now()
	require.NoError(t, os.Chtimes(path, now, now.Add(time.Minute)))
	liveEntered, oldEntered := make(chan struct{}, 1), make(chan struct{}, 1)
	liveRelease, oldRelease := make(chan struct{}), make(chan struct{})
	releaseLive := sync.OnceFunc(func() { close(liveRelease) })
	t.Cleanup(releaseLive)
	t.Cleanup(func() { close(oldRelease) })
	factory, ok := parser.ProviderFactoryByType(parser.AgentGemini)
	require.True(t, ok)
	var workerStarted atomic.Bool
	restore := stubLaunchSyncWorker(t, func(context.Context, config.Config, syncWorkerRequest, func(workerLine)) (workerResult, error) {
		workerStarted.Store(true)
		return workerResult{}, nil
	})
	t.Cleanup(restore)
	base := startRestartServe(t, cfg, serveOptions{
		providerFactories: []parser.ProviderFactory{startupReadFactory{factory, liveEntered, oldEntered, liveRelease, oldRelease, nil, nil}},
	})
	select {
	case <-liveEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "ordinary restart did not start reading the changed session")
	}
	releaseLive()
	require.Eventually(t, func() bool {
		status := restartGet(t, base+"/api/v1/sync/status")
		contents := restartContents(t, base+"/api/v1/sessions/gemini:live/messages")
		return strings.Contains(status, `"startup_pending":false`) && strings.Contains(strings.Join(contents, "\n"), "new live message")
	}, 30*time.Second, 100*time.Millisecond)
	require.False(t, workerStarted.Load(), "ordinary incremental restart should stay in the daemon")
}

func TestDeferredLiveVectorServingSerializesPauseAndSetupWithStartup(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))

	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseInspect := func() { releaseOnce.Do(func() { close(inspectRelease) }) }
	t.Cleanup(releaseInspect)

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

	owner, err := newDeferredLiveVectorServing(t.Context(), cfg, database, server.NewIdleTracker(0, func() {}), config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	// Calling Setup before Start runs must not race or overwrite startupDone.
	require.ErrorIs(t, owner.Setup(0), vector.ErrBuildRunning)

	owner.Start()
	select {
	case <-inspectEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred vector startup did not begin")
	}

	// PauseBuilds must wait for deferred startup to finish before acquiring locks.
	waited := make(chan struct{})
	paused := make(chan func(), 1)
	pauseErr := make(chan error, 1)
	go func() {
		rel, _, pErr := owner.PauseBuilds(t.Context(), func() {
			select {
			case <-waited:
			default:
				close(waited)
			}
		})
		if pErr != nil {
			pauseErr <- pErr
			return
		}
		paused <- rel
	}()

	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "PauseBuilds did not wait on pending deferred startup")
	}

	releaseInspect()
	select {
	case rel := <-paused:
		rel()
	case pErr := <-pauseErr:
		require.NoError(t, pErr)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "PauseBuilds did not resume after deferred startup finished")
	}
}

func TestDeferredLiveVectorServingSetupSucceedsWhenStartupEnablesSearch(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))

	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseInspect := func() { releaseOnce.Do(func() { close(inspectRelease) }) }
	t.Cleanup(releaseInspect)

	oldInspect := inspectLocalEmbeddings
	t.Cleanup(func() { inspectLocalEmbeddings = oldInspect })
	inspectLocalEmbeddings = func(ctx context.Context, _ embedlocal.Options) (embedlocal.Status, error) {
		enteredOnce.Do(func() { close(inspectEntered) })
		select {
		case <-inspectRelease:
			return embedlocal.Status{DownloadBytes: 0}, nil
		case <-ctx.Done():
			return embedlocal.Status{}, ctx.Err()
		}
	}

	owner, err := newDeferredLiveVectorServing(t.Context(), cfg, database, server.NewIdleTracker(0, func() {}), config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	owner.Start()
	select {
	case <-inspectEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred vector startup did not begin")
	}

	// Setup called while deferred startup is auto-enabling shared local embeddings
	// must wait for startup and return nil rather than failing with 400.
	waited := make(chan struct{})
	setupErr := make(chan error, 1)
	go func() {
		setupErr <- owner.setupWithWait(0, func() { close(waited) })
	}()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "Setup did not wait on pending deferred startup")
	}

	releaseInspect()
	select {
	case err := <-setupErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "Setup did not return after deferred startup auto-enabled search")
	}
	assert.NotNil(t, owner.Manager(""))
}

func TestDeferredLiveVectorServingReplaysEarlyNotifyToScheduler(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID:      "embed-replay-1",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, database.ReplaceSessionMessages(ctx, "embed-replay-1", []db.Message{
		{SessionID: "embed-replay-1", Ordinal: 0, Role: "user", Content: "early notification must wake the embedding scheduler"},
	}))

	var embedRequests atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedRequests.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.UnmarshalRead(r.Body, &req)
		data := make([]map[string]any, max(len(req.Input), 1))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.1, 0.2, 0.3}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{"data": data})
	}))
	t.Cleanup(stub.Close)

	oldDebounce := embedDebounceInterval
	embedDebounceInterval = 10 * time.Millisecond
	t.Cleanup(func() { embedDebounceInterval = oldDebounce })

	cfg := vectorTestConfig(dataDir)
	runAfterSync := true
	cfg.Vector.Embed.RunAfterSync = &runAfterSync
	cfg.Vector.Embed.BackstopInterval = "-1s"
	srvCfg := cfg.Vector.Embeddings.Servers["local"]
	srvCfg.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = srvCfg

	owner, err := newDeferredLiveVectorServing(ctx, cfg, database, nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	// Enabled vector serving reports Busy and retryable ErrSemanticTransient until Start finishes.
	status, err := owner.SetupStatus(ctx)
	require.NoError(t, err)
	assert.True(t, status.Busy)
	_, searchErr := database.SearchContent(ctx, db.ContentSearchFilter{Pattern: "early", Mode: "semantic"})
	require.ErrorIs(t, searchErr, db.ErrSemanticTransient)

	// Buffer a sync notification before Start runs.
	owner.Notify(false)
	owner.Start()
	owner.waitStartup()

	// The replayed Notify must trigger an embedding HTTP request without waiting on the 24h backstop.
	require.Eventually(t, func() bool {
		return embedRequests.Load() > 0
	}, 10*time.Second, 50*time.Millisecond, "replayed Notify must wake the scheduler and hit the embeddings endpoint")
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

		assert.Contains(t, owner.UnavailableReason(), "still starting")
		_, err = database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
		require.ErrorIs(t, err, db.ErrSemanticTransient)

		owner.Start()
		owner.waitStartup()

		status, err := owner.SetupStatus(t.Context())
		require.NoError(t, err)
		assert.False(t, status.Busy)
		assert.NotEmpty(t, status.Error)
		assert.Contains(t, owner.UnavailableReason(), "could not start")

		_, err = database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not start")
	})
}

func TestDeferredWatcherInstallCatchesFilesWrittenAfterStartupSync(t *testing.T) {
	for _, tc := range []struct {
		name               string
		openDispatchBefore bool
		sessionID          string
	}{
		{name: "dispatch opened before watcher install finishes", openDispatchBefore: true, sessionID: "gap-session-open"},
		{name: "dispatch opened after watcher install finishes", openDispatchBefore: false, sessionID: "gap-session-closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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

			ingestion.StartWatchers()
			select {
			case <-watchEntered:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "deferred watcher registration did not start")
			}

			_ = engine.SyncAll(t.Context(), nil)
			if tc.openDispatchBefore {
				ingestion.OpenWatcherDispatch()
				// While watcher installation has not finished, FlushChanges
				// must report incomplete coverage so CLI sync falls back to a
				// full pass instead of returning success with missed files.
				flushed, flushErr := ingestion.FlushChanges(t.Context())
				require.NoError(t, flushErr)
				assert.False(t, flushed, "FlushChanges must return false before deferred watchers are installed")
			}

			// Write a session file in the gap after startup sync completed and before
			// recursive watch registration finished.
			writeReloadGeminiSession(t, geminiDir, tc.sessionID)
			require.False(t, sessionImported(t, database, "gemini:"+tc.sessionID))

			releaseWatch()
			ingestion.applying.Wait()
			if !tc.openDispatchBefore {
				ingestion.OpenWatcherDispatch()
			}

			require.Eventually(t, func() bool {
				return sessionImported(t, database, "gemini:"+tc.sessionID)
			}, 10*time.Second, 50*time.Millisecond, "deferred watcher installation must catch files written after startup sync")
		})
	}
}

func TestDeferredStartupHoldsIdleTrackerUntilInitCompletes(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	geminiDir := filepath.Join(dir, "gemini")
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentGemini: {geminiDir}}
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
	})
	t.Cleanup(engine.Close)

	tests := []struct {
		name        string
		blockWatch  bool
		blockVector bool
	}{
		{name: "watcher_init_blocks_idle", blockWatch: true},
		{name: "vector_init_blocks_idle", blockVector: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				idleFired := make(chan struct{})
				var idleOnce sync.Once
				idleTracker := server.NewIdleTracker(time.Minute, func() {
					idleOnce.Do(func() { close(idleFired) })
				})
				idleTracker.Touch()

				inspectEntered := make(chan struct{})
				inspectRelease := make(chan struct{})
				var inspectEnteredOnce, inspectReleaseOnce sync.Once
				releaseInspect := func() { inspectReleaseOnce.Do(func() { close(inspectRelease) }) }
				defer releaseInspect()
				if !tc.blockVector {
					releaseInspect()
				}

				oldInspect := inspectLocalEmbeddings
				defer func() { inspectLocalEmbeddings = oldInspect }()
				inspectLocalEmbeddings = func(ctx context.Context, _ embedlocal.Options) (embedlocal.Status, error) {
					inspectEnteredOnce.Do(func() { close(inspectEntered) })
					select {
					case <-inspectRelease:
						return embedlocal.Status{DownloadBytes: 1024}, nil
					case <-ctx.Done():
						return embedlocal.Status{}, ctx.Err()
					}
				}

				vectorServe, err := newDeferredLiveVectorServing(t.Context(), cfg, database, idleTracker, config.LoadReadOnly)
				require.NoError(t, err)
				defer func() { require.NoError(t, vectorServe.Close()) }()

				ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, idleTracker, nil)
				defer ingestion.Stop()

				watchEntered := make(chan struct{})
				watchRelease := make(chan struct{})
				var watchReleaseOnce sync.Once
				releaseWatch := func() { watchReleaseOnce.Do(func() { close(watchRelease) }) }
				defer releaseWatch()
				if !tc.blockWatch {
					releaseWatch()
				}

				ingestion.startWatchersFn = func(config.Config) *ingestionWatchers {
					close(watchEntered)
					<-watchRelease
					return &ingestionWatchers{
						stopWatcher:   func() {},
						openDispatch:  func() {},
						pauseDispatch: func() {},
						queueRetry:    func(agentsync.WatchBatch) {},
						flushPending:  func(context.Context) error { return nil },
						flushRetry:    func(context.Context) error { return nil },
						poller:        newUnwatchedPollCoordinator(t.Context(), engine, idleTracker, nil),
					}
				}

				// Start both deferred initializers before launching idleTracker.Run, matching main.go.
				vectorServe.Start()
				ingestion.StartWatchers()

				runCtx, cancelRun := context.WithCancel(t.Context())
				runDone := make(chan struct{})
				go func() {
					defer close(runDone)
					idleTracker.Run(runCtx)
				}()
				defer func() {
					cancelRun()
					<-runDone
				}()

				<-inspectEntered
				<-watchEntered
				if !tc.blockVector {
					vectorServe.waitStartup()
				}
				if !tc.blockWatch {
					ingestion.applying.Wait()
				}
				synctest.Wait()

				// Advance past the idle timeout while only the selected initializer holds its lease.
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				select {
				case <-idleFired:
					require.FailNow(t, "idle tracker fired while deferred initialization was still active")
				default:
				}

				// Once the blocked initializer completes, advancing the idle window fires shutdown.
				if tc.blockWatch {
					releaseWatch()
					ingestion.applying.Wait()
				}
				if tc.blockVector {
					releaseInspect()
					vectorServe.waitStartup()
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				select {
				case <-idleFired:
				default:
					require.FailNow(t, "idle tracker did not fire after deferred initialization completed")
				}
			})
		})
	}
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

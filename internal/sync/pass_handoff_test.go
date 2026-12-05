package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

type hookedProviderFactory struct {
	parser.ProviderFactory
	parse    func(context.Context, parser.ParseRequest)
	discover func(context.Context, parser.Provider) ([]parser.SourceRef, error)
	classify func(context.Context, parser.ChangedPathRequest)
	find     func(context.Context, parser.FindSourceRequest)
}

func (f hookedProviderFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return hookedProvider{Provider: f.ProviderFactory.NewProvider(cfg), hookedProviderFactory: f}
}

type hookedProvider struct {
	parser.Provider
	hookedProviderFactory
}

func (p hookedProvider) DiscoverEach(ctx context.Context, visit func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, visit)
}

func (p hookedProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	if p.discover != nil {
		return p.discover(ctx, p.Provider)
	}
	return p.Provider.Discover(ctx)
}

func (p hookedProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if p.parse != nil {
		p.parse(ctx, req)
	}
	return p.Provider.Parse(ctx, req)
}

func (p hookedProvider) SourcesForChangedPath(ctx context.Context, req parser.ChangedPathRequest) ([]parser.SourceRef, error) {
	if p.classify != nil {
		p.classify(ctx, req)
	}
	return p.Provider.SourcesForChangedPath(ctx, req)
}

func (p hookedProvider) FindSource(ctx context.Context, req parser.FindSourceRequest) (parser.SourceRef, bool, error) {
	if p.find != nil {
		p.find(ctx, req)
	}
	return p.Provider.FindSource(ctx, req)
}

func parkedFactory(factory parser.ProviderFactory, started chan string, first, later <-chan struct{}, count *atomic.Int32) hookedProviderFactory {
	return hookedProviderFactory{ProviderFactory: factory, parse: func(ctx context.Context, req parser.ParseRequest) {
		if filepath.Base(req.Source.DisplayPath) == "live.jsonl" || filepath.Base(req.Source.DisplayPath) == "missing.jsonl" {
			return
		}
		n := count.Add(1)
		started <- req.Source.DisplayPath
		wait := later
		if n <= 2 {
			wait = first
		}
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}}
}

func TestGatedPassReportsFinalSessionWrites(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	const total = 2
	results := make(chan syncJob, total)
	for i := range total {
		name := fmt.Sprintf("session-%d", i)
		writeGroupedClaudeFixture(t, root, name)
		path := filepath.Join(root, "project", name+".jsonl")
		job := engine.processFile(t.Context(), parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path})
		require.NoError(t, job.err)
		require.NotEmpty(t, job.results)
		results <- syncJob{processResult: job, agent: parser.AgentClaude, path: path, machine: "local", retentionLease: job.retentionLease}
	}
	close(results)
	var batchSizes []int
	var details []string
	engine.writeBatchOverride = func(batch []pendingWrite, mode syncWriteMode, force bool) (int, int, int, int) {
		batchSizes = append(batchSizes, len(batch))
		assert.Contains(t, details, finalizingSessionWritesDetail)
		return engine.writeBatch(batch, mode, force)
	}
	// Gates currently use default writes; bulk mode makes finalizing progress observable.
	ctx := engine.withPassGate(t.Context(), syncWriteDefault)
	engine.collectAndBatchWithOptions(ctx, results, total, total, func(p Progress) {
		details = append(details, p.Detail)
	}, syncWriteBulk, collectAndBatchOptions{})
	assert.Contains(t, details, finalizingSessionWritesDetail)
	assert.Equal(t, []int{2}, batchSizes)
}

func TestHandoffPreservesPassAnomalies(t *testing.T) {
	var engine Engine
	engine.syncMu.Lock()
	engine.anomalies.recordMalformedLines("claude", "outer", 2)
	engine.anomalies.recordUnsupportedSourceLayout("claude", "outer")
	liveStats := make(chan SyncStats, 1)
	go func() {
		engine.syncMu.LockLive()
		defer engine.syncMu.Unlock()
		engine.anomalies.recordMalformedLines("codex", "inner", 3)
		var stats SyncStats
		engine.anomalies.applyTo(&stats)
		liveStats <- stats
	}()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(t.Context()))
	engine.syncMu.Unlock()
	inner := requireReceiveWithin(t, liveStats, 10*time.Second)
	assert.Equal(t, 3, inner.Anomalies.MalformedLinesTotal)
	assert.Zero(t, inner.Anomalies.UnsupportedSourceLayoutsTotal)
	var outer SyncStats
	engine.anomalies.applyTo(&outer)
	assert.Equal(t, 2, outer.Anomalies.MalformedLinesTotal)
	assert.Equal(t, 1, outer.Anomalies.UnsupportedSourceLayoutsTotal)
}

func TestHandoffRefreshesClaudeSubagentContinuations(t *testing.T) {
	root := t.TempDir()
	write := func(parent, stamp, message string) string {
		path := filepath.Join(root, "project", parent, "subagents", "agent-worker.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		content := fmt.Sprintf(`{"type":"user","uuid":%q,"sessionId":"agent-worker","timestamp":%q,"message":{"content":%q}}`+"\n", parent, stamp, message)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		return path
	}
	first := write("parent-a", "2026-08-05T03:40:00Z", "first")
	second := write("parent-b", "2026-08-05T03:42:00Z", "second")
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{first, second}))
	ctx := parser.WithClaudeSubagentIndex(t.Context(), parser.NewLazyClaudeSubagentIndex())
	paths, err := parser.ClaudeSubagentMetaPaths(ctx, first)
	require.NoError(t, err)
	require.Len(t, paths, 2)
	third := write("parent-c", "2026-08-05T03:44:00Z", "third")
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- engine.SyncPathsContext(t.Context(), []string{third}) }()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
	messages, err := archive.GetAllMessages(t.Context(), "agent-worker")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	files := []parser.DiscoveredFile{{Agent: parser.AgentClaude, Path: first, ForceFullParse: true}}
	engine.collectAndBatchWithOptions(ctx, engine.startWorkers(ctx, files), 1, 1, nil, syncWriteDefault, collectAndBatchOptions{})
	messages, err = archive.GetAllMessages(t.Context(), "agent-worker")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "third", messages[2].Content)
}

func TestHandoffRefreshesUnparsedWindsurfMember(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Windsurf", "User")
	dbPath := filepath.Join(root, "workspaceStorage", "workspace", "state.vscdb")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	writeSyncWindsurfStateDB(t, dbPath, windsurfSyncPayload("handoff", "old reply"))
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentWindsurf: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	ctx, cleanup, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	provider, ok := parser.NewProvider(parser.AgentWindsurf, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var sources []parser.SourceRef
	err = provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		sources = append(sources, source)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	updateSyncWindsurfStateDB(t, dbPath, windsurfSyncPayload("handoff", "live reply"))
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- engine.SyncPathsContext(t.Context(), []string{dbPath}) }()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
	messages, err := archive.GetAllMessages(t.Context(), "windsurf:handoff")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "live reply", messages[1].Content)
	files := []parser.DiscoveredFile{{Agent: parser.AgentWindsurf, Path: sources[0].DisplayPath, ProviderSource: &sources[0], ProviderProcess: true, ForceFullParse: true}}
	engine.collectAndBatchWithOptions(ctx, engine.startWorkers(ctx, files), 1, 1, nil, syncWriteDefault, collectAndBatchOptions{})
	messages, err = archive.GetAllMessages(t.Context(), "windsurf:handoff")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "live reply", messages[1].Content)
}

func TestHandoffDrainedWindsurfChangeRefreshesCache(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Windsurf", "User")
	dbPath := filepath.Join(root, "workspaceStorage", "workspace", "state.vscdb")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	writeSyncWindsurfStateDB(t, dbPath, windsurfSyncPayload("handoff", "old reply"))
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentWindsurf: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))
	ctx, cleanup, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	provider, ok := parser.NewProvider(parser.AgentWindsurf, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var sources []parser.SourceRef
	err = provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		sources = append(sources, source)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	updateSyncWindsurfStateDB(t, dbPath, windsurfSyncPayload("handoff", "live reply"))
	sink := newWatchEventSink(64, 1<<16)
	sink.Add(backendEvent{Path: dbPath, Op: backendOpWrite})
	drain := &liveDrain{sink: sink}
	ctx = context.WithValue(ctx, liveDrainKey{}, drain)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, drain.err)
	messages, err := archive.GetAllMessages(t.Context(), "windsurf:handoff")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "live reply", messages[1].Content)
	files := []parser.DiscoveredFile{{Agent: parser.AgentWindsurf, Path: sources[0].DisplayPath, ProviderSource: &sources[0], ProviderProcess: true, ForceFullParse: true}}
	engine.collectAndBatchWithOptions(ctx, engine.startWorkers(ctx, files), 1, 1, nil, syncWriteDefault, collectAndBatchOptions{})
	messages, err = archive.GetAllMessages(t.Context(), "windsurf:handoff")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "live reply", messages[1].Content)
}

func TestLiveSyncYieldsToLiveRequests(t *testing.T) {
	t.Run("sync-all", liveSyncDuringSyncAll)
	t.Run("changed-path-plan", liveSyncDuringChangedPathPlan)
}

func liveSyncDuringSyncAll(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "live")
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	first, later := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(first) })
	releaseLater := sync.OnceFunc(func() { close(later) })
	started := make(chan string, 4)
	var count atomic.Int32
	var armed atomic.Bool
	liveStarted := sync.OnceFunc(func() { started <- "live.jsonl" })
	parked := parkedFactory(factory, started, first, later, &count)
	parked.classify = func(_ context.Context, req parser.ChangedPathRequest) {
		if armed.Load() && filepath.Base(req.Path) == "live.jsonl" {
			liveStarted()
		}
	}
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parked}})
	engine.workerCountOverride = 1
	t.Cleanup(engine.Close)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseFirst)
	livePath := filepath.Join(root, "project", "live.jsonl")
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{livePath}))
	for _, id := range []string{"old-a", "old-b", "old-c"} {
		writeGroupedClaudeFixture(t, root, id)
	}
	passDone := make(chan SyncStats, 1)
	go func() { passDone <- engine.SyncAll(t.Context(), nil) }()
	requireReceiveWithin(t, started, 10*time.Second)
	requireReceiveWithin(t, started, 10*time.Second)
	armed.Store(true)
	live := make(chan error, 1)
	go func() { live <- engine.SyncPathsContext(t.Context(), []string{livePath}) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releaseFirst()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	assert.Equal(t, "live.jsonl", filepath.Base(requireReceiveWithin(t, started, 10*time.Second)))
	releaseLater()
	assert.Zero(t, requireReceiveWithin(t, passDone, 10*time.Second).Failed)
}

func liveSyncDuringChangedPathPlan(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	first, later := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(first) })
	releaseLater := sync.OnceFunc(func() { close(later) })
	started := make(chan string, 4)
	var count atomic.Int32
	parked := parkedFactory(factory, started, first, later, &count)
	parked.classify = func(_ context.Context, req parser.ChangedPathRequest) {
		if filepath.Base(req.Path) == "live.jsonl" {
			started <- req.Path
		}
	}
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parked}})
	engine.workerCountOverride = 1
	t.Cleanup(engine.Close)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseFirst)
	var files []parser.DiscoveredFile
	for _, id := range []string{"old-a", "old-b", "old-c"} {
		writeGroupedClaudeFixture(t, root, id)
		path := filepath.Join(root, "project", id+".jsonl")
		source := &parser.SourceRef{Provider: parser.AgentClaude, Key: path, DisplayPath: path, FingerprintKey: path}
		files = append(files, parser.DiscoveredFile{Path: path, Agent: parser.AgentClaude, ProviderProcess: true, ProviderSource: source})
	}
	plan := ChangedPathPlan{Files: files}
	options := ChangedPathSyncOptions{}
	done := make(chan error, 1)
	go func() {
		_, err := engine.SyncChangedPathPlanWithOptionsContext(t.Context(), plan, options, nil)
		done <- err
	}()
	requireReceiveWithin(t, started, 10*time.Second)
	requireReceiveWithin(t, started, 10*time.Second)
	writeGroupedClaudeFixture(t, root, "live")
	live := make(chan error, 1)
	go func() {
		live <- engine.SyncPathsContext(t.Context(), []string{filepath.Join(root, "project", "live.jsonl")})
	}()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releaseFirst()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	assert.Equal(t, "live.jsonl", filepath.Base(requireReceiveWithin(t, started, 10*time.Second)))
	releaseLater()
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
}

func TestReconcileRetriesAfterLiveHandoff(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "live")
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	first, later := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(first) })
	releaseLater := sync.OnceFunc(func() { close(later) })
	started := make(chan string, 4)
	var count atomic.Int32
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parkedFactory(factory, started, first, later, &count)}})
	engine.workerCountOverride = 1
	t.Cleanup(engine.Close)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseFirst)
	livePath := filepath.Join(root, "project", "live.jsonl")
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{livePath}))
	writeGroupedClaudeFixture(t, root, "missing")
	missingPath := filepath.Join(root, "project", "missing.jsonl")
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentClaude, []string{root}))
	require.NoError(t, os.Remove(missingPath))
	defaultFactory := engine.reconciliationSpoolFactory
	var passes atomic.Int32
	var preservedBeforeRetry bool
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		if passes.Add(1) == 2 {
			session, err := archive.GetSessionFull(ctx, "missing")
			preservedBeforeRetry = err == nil && session != nil && session.SourceMissingAt == nil
		}
		return defaultFactory(ctx, path)
	}
	for _, id := range []string{"old-a", "old-b", "old-c"} {
		writeGroupedClaudeFixture(t, root, id)
	}
	done := make(chan error, 1)
	go func() { done <- engine.ReconcileProviderRoots(t.Context(), parser.AgentClaude, []string{root}) }()
	requireReceiveWithin(t, started, 10*time.Second)
	live := make(chan error, 1)
	go func() { live <- engine.SyncPathsContext(t.Context(), []string{livePath}) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releaseFirst()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	releaseLater()
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
	assert.EqualValues(t, 2, passes.Load())
	assert.True(t, preservedBeforeRetry, "the handed-off pass must not mark missing sources")
	session, err := archive.GetSessionFull(t.Context(), "missing")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.NotNil(t, session.SourceMissingAt, "the retry marks missing sources")
}

func TestReconcileStopsAfterTwoLiveHandoffs(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "missing")
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentClaude, []string{root}))
	require.NoError(t, os.Remove(filepath.Join(root, "project", "missing.jsonl")))

	defaultFactory := engine.reconciliationSpoolFactory
	var passes atomic.Int32
	started := make(chan struct{}, 2)
	resume := make(chan struct{}, 2)
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		if passes.Add(1) <= 2 {
			started <- struct{}{}
			select {
			case <-resume:
				engine.handoffLive(ctx)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return defaultFactory(ctx, path)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- engine.ReconcileProviderRoots(ctx, parser.AgentClaude, []string{root}) }()
	for range 2 {
		requireReceiveWithin(t, started, 10*time.Second)
		liveDone := make(chan struct{})
		go func() {
			engine.syncMu.LockLive()
			engine.syncMu.Unlock()
			close(liveDone)
		}()
		require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
		resume <- struct{}{}
		requireReceiveWithin(t, liveDone, 10*time.Second)
	}
	err := requireReceiveWithin(t, done, 10*time.Second)
	var incomplete *incompleteReconciliationError
	require.ErrorAs(t, err, &incomplete)
	assert.Equal(t, []string{root}, incomplete.ReconciliationRetryRoots())
	assert.False(t, engine.LastReconciliationResult().Complete)
	assert.EqualValues(t, 2, passes.Load())
	session, err := archive.GetSessionFull(t.Context(), "missing")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt, "handed-off passes must not mark missing sources")
}

func TestHandoffDrainsPendingPathsBeforeQueuedLiveSync(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "pending")
	path := filepath.Join(root, "project", "pending.jsonl")
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	sink := newWatchEventSink(64, 1<<16)
	sink.Add(backendEvent{Path: path, Op: backendOpWrite})
	ctx := context.WithValue(t.Context(), liveDrainKey{}, &liveDrain{sink: sink})
	engine.syncMu.Lock()
	done := make(chan bool, 1)
	go func() {
		engine.syncMu.LockLive()
		session, err := archive.GetSession(t.Context(), "pending")
		done <- err == nil && session != nil
		engine.syncMu.Unlock()
	}()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(ctx))
	engine.syncMu.Unlock()
	assert.True(t, requireReceiveWithin(t, done, 10*time.Second))
}

func TestHandoffLiveImportKeepsIndependentOwnership(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "pending")
	path := filepath.Join(root, "project", "pending.jsonl")
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	sink := newWatchEventSink(64, 1<<16)
	sink.Add(backendEvent{Path: path, Op: backendOpWrite})
	ctx := context.WithValue(t.Context(), liveDrainKey{}, &liveDrain{sink: sink})
	ctx = context.WithValue(ctx, reconciliationBaselineContextKey{}, newReconciliationBaselineTracker())
	ctx = context.WithValue(ctx, reconciliationMetricsContextKey{}, &reconciliationRuntimeMetrics{})
	engine.syncMu.Lock()
	require.True(t, engine.handoffLive(ctx))
	engine.syncMu.Unlock()
	require.NoError(t, os.Remove(path))
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentClaude, []string{root}))
	session, err := archive.GetSessionFull(t.Context(), "pending")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.NotNil(t, session.SourceMissingAt)
}

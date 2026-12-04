package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testutil"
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
		if filepath.Base(req.Source.DisplayPath) == "live.jsonl" {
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

func TestCollectorPublishesFirstSessionBeforeNextReadyResult(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	defer engine.Close()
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
	ctx := engine.withPassGate(t.Context(), syncWriteDefault)
	seen := 0
	engine.collectAndBatchWithOptions(ctx, results, total, total, nil, syncWriteDefault, collectAndBatchOptions{
		observeResult: func(syncJob) {
			seen++
			if seen == 2 {
				session, err := archive.GetSession(t.Context(), "session-0")
				require.NoError(t, err)
				assert.NotNil(t, session, "first session must be readable before the next result is collected")
			}
		},
	})
}

func TestHandoffRefreshesPassCaches(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"claude continuations", handoffRefreshesClaudeSubagentContinuations},
		{"source freshness", handoffRefreshesSourceFreshness},
	} {
		t.Run(tc.name, tc.run)
	}
}

func handoffSyncPaths(t *testing.T, engine *Engine, ctx context.Context, path string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- engine.SyncPathsContext(t.Context(), []string{path}) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
}

func handoffRefreshesClaudeSubagentContinuations(t *testing.T) {
	t.Helper()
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
	handoffSyncPaths(t, engine, ctx, third)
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

func handoffRefreshesSourceFreshness(t *testing.T) {
	t.Helper()
	fx := newEngineFixture(t)
	t.Cleanup(fx.engine.Close)
	first := fx.writeClaudeSession(t, "proj", "first.jsonl", "first")
	second := fx.writeClaudeSession(t, "proj", "second.jsonl", "second")
	ctx := fx.engine.withSourceFreshnessSnapshot(t.Context(), []parser.DiscoveredFile{{Agent: parser.AgentClaude, Path: first}, {Agent: parser.AgentClaude, Path: second}})
	require.NotNil(t, sourceFreshnessSnapshotFor(ctx, first))
	fx.engine.syncMu.Lock()
	defer fx.engine.syncMu.Unlock()
	handoffSyncPaths(t, fx.engine, ctx, first)
	require.Nil(t, sourceFreshnessSnapshotFor(ctx, first))
	require.NotNil(t, sourceFreshnessSnapshotFor(ctx, second))
}

func TestPassGateCancellationResumesProducer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		archive := openTestDB(t)
		root := t.TempDir()
		writeGroupedClaudeFixture(t, root, "old-a")
		writeGroupedClaudeFixture(t, root, "old-b")
		writeGroupedClaudeFixture(t, root, "old-c")
		factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
		require.True(t, ok)
		first, later := make(chan struct{}), make(chan struct{})
		releaseFirst, releaseLater := sync.OnceFunc(func() { close(first) }), sync.OnceFunc(func() { close(later) })
		started := make(chan string, 4)
		var count atomic.Int32
		engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parkedFactory(factory, started, first, later, &count)}})
		engine.workerCountOverride = 1
		engine.discardWritesOnCancel = true
		t.Cleanup(engine.Close)
		t.Cleanup(releaseLater)
		t.Cleanup(releaseFirst)
		files := []parser.DiscoveredFile{}
		for _, name := range []string{"old-a", "old-b", "old-c"} {
			files = append(files, parser.DiscoveredFile{Agent: parser.AgentClaude, Path: filepath.Join(root, "project", name+".jsonl")})
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		ctx = engine.withPassGate(ctx, syncWriteDefault)
		gate := passGateFrom(ctx)
		done := make(chan SyncStats, 1)
		go func() {
			engine.syncMu.Lock()
			defer engine.syncMu.Unlock()
			done <- engine.collectAndBatch(ctx, engine.startWorkers(ctx, files), len(files), len(files), nil, syncWriteDefault)
		}()
		requireReceiveWithin(t, started, 10*time.Second)
		requireReceiveWithin(t, started, 10*time.Second)
		waiter := make(chan struct{})
		go func() { engine.syncMu.LockLive(); engine.syncMu.Unlock(); close(waiter) }()
		synctest.Wait()
		gate.mu.Lock()
		paused := gate.paused
		gate.mu.Unlock()
		require.True(t, paused, "collector must stop the feeder before cancellation")
		cancel()
		stats := requireReceiveWithin(t, done, 10*time.Second)
		assert.True(t, stats.Aborted)
		requireReceiveWithin(t, waiter, 10*time.Second)
	})
}

func TestSyncAllYieldsAfterDiscoveryToWatchBatch(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "old-a")
	writeGroupedClaudeFixture(t, root, "old-b")
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	secondFactory, ok := parser.ProviderFactoryByType(parser.AgentGemini)
	require.True(t, ok)
	secondRoot := t.TempDir()
	secondStarted, secondRelease := make(chan struct{}), make(chan struct{})
	releaseSecond := sync.OnceFunc(func() { close(secondRelease) })
	started, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	liveStarted, liveRelease := make(chan struct{}), make(chan struct{})
	releaseLive := sync.OnceFunc(func() { close(liveRelease) })
	reads := make(chan string, 3)
	var calls atomic.Int32
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentGemini: {secondRoot}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{hookedProviderFactory{
		ProviderFactory: factory,
		discover: func(ctx context.Context, provider parser.Provider) ([]parser.SourceRef, error) {
			sources, err := provider.Discover(ctx)
			if calls.Add(1) == 1 {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return sources, err
		},
		parse: func(ctx context.Context, req parser.ParseRequest) {
			name := filepath.Base(req.Source.DisplayPath)
			reads <- name
			if name == "live.jsonl" {
				close(liveStarted)
				select {
				case <-liveRelease:
				case <-ctx.Done():
				}
			}
		},
	}, hookedProviderFactory{ProviderFactory: secondFactory, discover: func(ctx context.Context, provider parser.Provider) ([]parser.SourceRef, error) {
		close(secondStarted)
		select {
		case <-secondRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return provider.Discover(ctx)
	}}}})
	t.Cleanup(engine.Close)
	t.Cleanup(releaseSecond)
	t.Cleanup(releaseOnce)
	t.Cleanup(releaseLive)
	done := make(chan SyncStats, 1)
	go func() { done <- engine.SyncAll(t.Context(), nil) }()
	requireReceiveWithin(t, started, 10*time.Second)
	writeGroupedClaudeFixture(t, root, "live")
	live := make(chan error, 1)
	go func() {
		_, err := engine.SyncWatchBatchThenRun(t.Context(), WatchBatch{Paths: []string{filepath.Join(root, "project", "live.jsonl")}}, nil, nil)
		live <- err
	}()
	require.Eventually(t, func() bool { return engine.syncMu.waiting() > 0 }, 10*time.Second, time.Millisecond)
	releaseOnce()
	select {
	case <-liveStarted:
	case <-secondStarted:
		require.FailNow(t, "second provider discovery started before live work")
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for live work")
	}
	releaseLive()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	releaseSecond()
	assert.Equal(t, "live.jsonl", requireReceiveWithin(t, reads, 10*time.Second))
	session, err := archive.GetSession(t.Context(), "live")
	require.NoError(t, err)
	assert.NotNil(t, session)
	stats := requireReceiveWithin(t, done, 10*time.Second)
	assert.Zero(t, stats.Failed)
}

type parkedReconciliationSpool struct {
	reconciliationSpoolStore
	started chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (s *parkedReconciliationSpool) Add(ctx context.Context, candidate reconciliationCandidate) error {
	err := s.reconciliationSpoolStore.Add(ctx, candidate)
	s.once.Do(func() { close(s.started); <-s.release })
	return err
}

func TestReconcileSourceAfterHandoff(t *testing.T) {
	root := t.TempDir()
	path := testutil.WriteOmnigentSplitSyncDB(t, root, 2)
	source, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer source.Close()
	add := func(id string) {
		_, insertErr := source.ExecContext(t.Context(), `INSERT INTO conversations (workspace_id,id,created_at,updated_at,title,root_conversation_id) VALUES (0,?,1,2,?,?)`, id, id, id)
		require.NoError(t, insertErr)
		_, insertErr = source.ExecContext(t.Context(), `INSERT INTO omnigent_conversation_metadata (workspace_id,id,kind,workspace) VALUES (0,?,1,'/work/project')`, id)
		require.NoError(t, insertErr)
		_, insertErr = source.ExecContext(t.Context(), `INSERT INTO conversation_items (workspace_id,conversation_id,id,position,type,data,search_text) VALUES (0,?,?,0,1,?,'initial')`, id, id+"_0", `{"role":"user","content":[{"type":"input_text","text":"initial"}]}`)
		require.NoError(t, insertErr)
	}
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOmnigent: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	for _, table := range []string{"conversation_items", "omnigent_conversation_metadata", "conversations"} {
		column := "id"
		if table == "conversation_items" {
			column = "conversation_id"
		}
		_, err = source.ExecContext(t.Context(), "DELETE FROM "+table+" WHERE "+column+" = ?", "conv_0001")
		require.NoError(t, err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	defaultFactory := engine.reconciliationSpoolFactory
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := defaultFactory(ctx, path)
		if err != nil {
			return nil, err
		}
		return &parkedReconciliationSpool{reconciliationSpoolStore: spool, started: started, release: release}, nil
	}
	done := make(chan error, 1)
	go func() { done <- engine.ReconcileProviderRoots(t.Context(), parser.AgentOmnigent, []string{root}) }()
	requireReceiveWithin(t, started, 10*time.Second)
	add("new")
	live := make(chan error, 1)
	go func() { live <- engine.SyncSingleSessionContext(t.Context(), "omnigent:0:new") }()
	require.Eventually(t, func() bool { return engine.syncMu.waiting() > 0 }, 10*time.Second, time.Millisecond)
	releaseOnce()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	reconcileErr := requireReceiveWithin(t, done, 10*time.Second)
	var retry *incompleteReconciliationError
	require.ErrorAs(t, reconcileErr, &retry)
	assert.Contains(t, retry.ReconciliationRetryRoots(), root)
	missing, err := archive.GetSessionFull(t.Context(), "omnigent:0:conv_0001")
	require.NoError(t, err)
	require.NotNil(t, missing)
	assert.Nil(t, missing.SourceMissingAt)
	newSession, err := archive.GetSessionFull(t.Context(), "omnigent:0:new")
	require.NoError(t, err)
	require.NotNil(t, newSession)
	assert.Nil(t, newSession.SourceMissingAt)
	engine.reconciliationSpoolFactory = defaultFactory
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentOmnigent, []string{root}))
	missing, err = archive.GetSessionFull(t.Context(), "omnigent:0:conv_0001")
	require.NoError(t, err)
	assertSourceMissingState(t, missing)
	newSession, err = archive.GetSessionFull(t.Context(), "omnigent:0:new")
	require.NoError(t, err)
	require.NotNil(t, newSession)
	assert.Nil(t, newSession.SourceMissingAt)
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

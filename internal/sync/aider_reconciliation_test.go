package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReconcileWatchRootsAiderOverlappingRootsReuseStableRunIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, parser.AiderHistoryFileName())
	require.NoError(t, os.WriteFile(
		historyPath,
		[]byte("# aider chat started at 2026-06-09 14:01:00\n#### prompt\nanswer\n"),
		0o644,
	))
	expectedRawID, ok := parser.AiderRawIDAt(historyPath, 0)
	require.True(t, ok)
	expectedID := "aider:" + expectedRawID

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAider: {root, repo},
		},
		Machine: "test-machine",
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	active, err := database.GetSession(t.Context(), expectedID)
	require.NoError(t, err)
	assert.NotNil(t, active, "the physical run keeps its parser-derived identity")
	page, err := database.ListSessions(t.Context(), db.SessionFilter{
		Agent: string(parser.AgentAider), Limit: 10,
	})
	require.NoError(t, err)
	activeIDs := make([]string, 0, len(page.Sessions))
	for _, session := range page.Sessions {
		activeIDs = append(activeIDs, session.ID)
	}
	assert.Equal(t, []string{expectedID}, activeIDs,
		"overlapping roots must produce exactly one active Aider session")
	assert.Equal(t, 1, engine.LastReconciliationResult().Metrics.SharedContainerScans)
}

func TestReconcileWatchRootsAiderScansOneLargeContainerOnce(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	var history strings.Builder
	// Cross the reconciliation page boundary so the fixture exercises a
	// multi-page container without paying to archive hundreds of redundant
	// rows beyond the boundary.
	for i := range reconciliationPageSize + 1 {
		history.WriteString("# aider chat started at 2026-06-09 14:01:00\n")
		history.WriteString("#### prompt ")
		history.WriteString(strings.Repeat("x", i%17+1))
		history.WriteString("\nanswer\n")
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, parser.AiderHistoryFileName()),
		[]byte(history.String()), 0o644,
	))
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	defer engine.Close()

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	result := engine.LastReconciliationResult()
	assert.True(t, result.Complete)
	assert.Equal(t, 1, result.Metrics.SharedContainerScans)
	assert.Positive(t, result.Metrics.MaxProviderRetainedBytes)
	assert.Less(t, result.Metrics.MaxProviderRetainedBytes, int64(1<<20))
}

func TestReconcileWatchRootsAiderTombstonesDeletedVirtualRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, parser.AiderHistoryFileName())
	firstRun := "# aider chat started at 2026-06-09 14:01:00\n" +
		"#### keep this run\nkept answer\n"
	secondRun := "# aider chat started at 2026-06-09 15:30:00\n" +
		"#### delete this run\ndeleted answer\n"
	require.NoError(t, os.WriteFile(historyPath, []byte(firstRun+secondRun), 0o644))
	survivingRawID, ok := parser.AiderRawIDAt(historyPath, 0)
	require.True(t, ok)
	deletedRawID, ok := parser.AiderRawIDAt(historyPath, 1)
	require.True(t, ok)
	survivingID := "aider:" + survivingRawID
	deletedID := "aider:" + deletedRawID

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.WriteFile(historyPath, []byte(firstRun), 0o644))

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	active, err := database.GetSession(t.Context(), deletedID)
	require.NoError(t, err)
	assert.NotNil(t, active)
	archived, err := database.GetSessionFull(t.Context(), deletedID)
	require.NoError(t, err)
	assertSourceMissingState(t, archived)
	surviving, err := database.GetSession(t.Context(), survivingID)
	require.NoError(t, err)
	assert.NotNil(t, surviving)
}

func TestReconcileWatchRootsAiderTombstonesDeletedRunWhenPositionIsReused(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, parser.AiderHistoryFileName())
	runs := []string{
		"# aider chat started at 2026-06-09 14:01:00\n#### first run\nfirst answer\n",
		"# aider chat started at 2026-06-09 15:30:00\n#### deleted run\ndeleted answer\n",
		"# aider chat started at 2026-06-09 16:45:00\n#### shifted run\nshifted answer\n",
	}
	require.NoError(t, os.WriteFile(historyPath, []byte(strings.Join(runs, "")), 0o644))
	deletedRawID, ok := parser.AiderRawIDAt(historyPath, 1)
	require.True(t, ok)
	shiftedRawID, ok := parser.AiderRawIDAt(historyPath, 2)
	require.True(t, ok)
	deletedID := "aider:" + deletedRawID
	shiftedID := "aider:" + shiftedRawID

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.WriteFile(historyPath, []byte(runs[0]+runs[2]), 0o644))

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	deleted, err := database.GetSession(t.Context(), deletedID)
	require.NoError(t, err)
	assert.NotNil(t, deleted)
	archived, err := database.GetSessionFull(t.Context(), deletedID)
	require.NoError(t, err)
	assertSourceMissingState(t, archived)
	shifted, err := database.GetSessionFull(t.Context(), shiftedID)
	require.NoError(t, err)
	require.NotNil(t, shifted)
	assert.Nil(t, shifted.DeletedAt)
	require.NotNil(t, shifted.FilePath)
	assert.Equal(t, parser.AiderVirtualPath(historyPath, 1), *shifted.FilePath)
}

func TestAiderReconciliationHandoffKeepsLiveMessages(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, parser.AiderHistoryFileName())
	initial := "# aider chat started at 2026-06-09 14:01:00\n#### prompt\nanswer\n"
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	initial += "#### middle prompt\nmiddle answer\n"
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	id, ok := parser.AiderRawIDAt(path, 0)
	require.True(t, ok)
	ctx, closeCache, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeCache()) })
	ctx = context.WithValue(ctx, handoffPassKey{}, &handoffPassState{})
	factory, ok := parser.ProviderFactoryByType(parser.AgentAider)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	var files []parser.DiscoveredFile
	err = provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		require.NoError(t, os.WriteFile(path, []byte(initial+"#### new prompt\nnew answer\n"), 0o644))
		done := make(chan error, 1)
		go func() { done <- engine.SyncSingleSessionContext(t.Context(), "aider:"+id) }()
		require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
		require.True(t, engine.handoffLive(ctx))
		require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
		files = append(files, parser.DiscoveredFile{Agent: parser.AgentAider, Path: source.DisplayPath, ProviderSource: &source, ProviderProcess: true, ForceFullParse: true})
		return nil
	})
	require.NoError(t, err)
	require.Len(t, files, 1)
	results := engine.startWorkers(ctx, files)
	stats := engine.collectAndBatchWithOptions(ctx, results, len(files), 1, nil, syncWriteDefault, collectAndBatchOptions{})
	assert.Equal(t, 1, stats.Deferred)
	assert.Equal(t, []string{path}, stats.deferredRetryPaths)
	messages, err := database.GetAllMessages(t.Context(), "aider:"+id)
	require.NoError(t, err)
	require.Len(t, messages, 6)
	assert.Equal(t, "new prompt", messages[4].Content)
	assert.Equal(t, "new answer", messages[5].Content)
}

func TestAiderReconciliationRetriesTouchedContainer(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, parser.AiderHistoryFileName())
	first := "# aider chat started at 2026-06-09 14:01:00\n#### first\nanswer\n"
	second := "# aider chat started at 2026-06-09 15:01:00\n#### second\nanswer\n"
	require.NoError(t, os.WriteFile(path, []byte(first), 0o644))
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.WriteFile(path, []byte(first+second), 0o644))
	firstID, ok := parser.AiderRawIDAt(path, 0)
	require.True(t, ok)
	secondID, ok := parser.AiderRawIDAt(path, 1)
	require.True(t, ok)
	started, release := make(chan struct{}), make(chan struct{})
	secondPage, finish := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	close(finish)
	defaultFactory := engine.reconciliationSpoolFactory
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := defaultFactory(ctx, path)
		if err != nil {
			return nil, err
		}
		return &parkedReconciliationSpool{reconciliationSpoolStore: spool, started: started, release: release, second: secondPage, finish: finish}, nil
	}
	done := make(chan error, 1)
	go func() { done <- engine.ReconcileProviderRoots(t.Context(), parser.AgentAider, []string{root}) }()
	requireReceiveWithin(t, started, 10*time.Second)
	require.NoError(t, os.WriteFile(path, []byte(first+"#### appended\nnew answer\n"+second), 0o644))
	live := make(chan error, 1)
	go func() { live <- engine.SyncSingleSessionContext(t.Context(), "aider:"+firstID) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	unblock()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	var retry *incompleteReconciliationError
	require.ErrorAs(t, requireReceiveWithin(t, done, 10*time.Second), &retry)
	assert.Contains(t, retry.ReconciliationRetryRoots(), root)
	messages, err := database.GetAllMessages(t.Context(), "aider:"+firstID)
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, "appended", messages[2].Content)
	deferred, err := database.GetSession(t.Context(), "aider:"+secondID)
	require.NoError(t, err)
	assert.Nil(t, deferred, "the stale pass must defer untouched members to the retry")
	engine.reconciliationSpoolFactory = defaultFactory
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentAider, []string{root}))
	deferred, err = database.GetSession(t.Context(), "aider:"+secondID)
	require.NoError(t, err)
	assert.NotNil(t, deferred)
	messages, err = database.GetAllMessages(t.Context(), "aider:"+firstID)
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, "appended", messages[2].Content)
}

func TestAiderHandoffDuringChangedPaths(t *testing.T) {
	root, claudeRoot := t.TempDir(), t.TempDir()
	path := filepath.Join(root, parser.AiderHistoryFileName())
	initial := "# aider chat started at 2026-06-09 14:01:00\n#### prompt\nanswer\n"
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
	id, ok := parser.AiderRawIDAt(path, 0)
	require.True(t, ok)
	started, release := make(chan struct{}, 2), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	aiderFactory, ok := parser.ProviderFactoryByType(parser.AgentAider)
	require.True(t, ok)
	parked := hookedProviderFactory{ProviderFactory: factory, parse: func(ctx context.Context, req parser.ParseRequest) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}, parser.AgentClaude: {claudeRoot}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parked, aiderFactory}})
	engine.workerCountOverride = 2
	t.Cleanup(engine.Close)
	t.Cleanup(unblock)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	writeGroupedClaudeFixture(t, claudeRoot, "waiting")
	writeGroupedClaudeFixture(t, claudeRoot, "waiting-two")
	claudePath := filepath.Join(claudeRoot, "project", "waiting.jsonl")
	claudePathTwo := filepath.Join(claudeRoot, "project", "waiting-two.jsonl")
	paths := []string{claudePath, claudePathTwo, path}
	done := make(chan error, 1)
	go func() { done <- engine.SyncPathsContext(t.Context(), paths) }()
	requireReceiveWithin(t, started, 10*time.Second)
	requireReceiveWithin(t, started, 10*time.Second)
	require.NoError(t, os.WriteFile(path, []byte(initial+"#### appended\nnew answer\n"), 0o644))
	live := make(chan error, 1)
	go func() { live <- engine.SyncSingleSessionContext(t.Context(), "aider:"+id) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	unblock()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	var retry *incompleteReconciliationError
	require.ErrorAs(t, requireReceiveWithin(t, done, 10*time.Second), &retry)
	assert.Equal(t, []string{path}, retry.ReconciliationRetryPaths())
	messages, err := database.GetAllMessages(t.Context(), "aider:"+id)
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, "appended", messages[2].Content)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
}

type aiderHandoffFactory struct{ hookedProviderFactory }

func (f aiderHandoffFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return aiderHandoffProvider{hookedProvider{Provider: f.ProviderFactory.NewProvider(cfg), hookedProviderFactory: f.hookedProviderFactory}}
}

type aiderHandoffProvider struct{ hookedProvider }

func (p aiderHandoffProvider) StoredSourceHintScopes(req parser.ChangedPathRequest) []parser.StoredSourceHintScope {
	return p.Provider.(parser.StoredSourceHintScopeProvider).StoredSourceHintScopes(req)
}

func TestAiderHandoffDuringChangedPathPlan(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, parser.AiderHistoryFileName())
	first := "# aider chat started at 2026-06-09 14:01:00\n#### first\nanswer\n"
	second := "# aider chat started at 2026-06-09 15:01:00\n#### second\nanswer\n"
	third := "# aider chat started at 2026-06-09 16:01:00\n#### third\nanswer\n"
	require.NoError(t, os.WriteFile(path, []byte(first+second+third), 0o644))
	id, ok := parser.AiderRawIDAt(path, 2)
	require.True(t, ok)
	factory, ok := parser.ProviderFactoryByType(parser.AgentAider)
	require.True(t, ok)
	started, release := make(chan struct{}, 2), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var armed atomic.Bool
	var calls atomic.Int32
	parked := aiderHandoffFactory{hookedProviderFactory{ProviderFactory: factory, parse: func(ctx context.Context, req parser.ParseRequest) {
		if armed.Load() && calls.Add(1) <= 2 {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}}}
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parked}})
	engine.workerCountOverride = 2
	t.Cleanup(engine.Close)
	t.Cleanup(unblock)
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	var files []parser.DiscoveredFile
	for i := range 3 {
		virtual := parser.AiderVirtualPath(path, i)
		sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: virtual, EventKind: "write"})
		require.NoError(t, err)
		require.Len(t, sources, 1)
		files = append(files, parser.DiscoveredFile{Agent: parser.AgentAider, Path: virtual, ProviderSource: &sources[0], ProviderProcess: true, ForceFullParse: true})
	}
	armed.Store(true)
	type outcome struct {
		result ChangedPathSyncResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := engine.SyncChangedPathPlanWithOptionsContext(t.Context(), ChangedPathPlan{Files: files}, ChangedPathSyncOptions{}, nil)
		done <- outcome{result, err}
	}()
	requireReceiveWithin(t, started, 10*time.Second)
	requireReceiveWithin(t, started, 10*time.Second)
	require.NoError(t, os.WriteFile(path, []byte(first+second+third+"#### appended\nnew answer\n"), 0o644))
	live := make(chan error, 1)
	go func() { live <- engine.SyncSingleSessionContext(t.Context(), "aider:"+id) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	unblock()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	result := requireReceiveWithin(t, done, 10*time.Second)
	require.Error(t, result.err)
	assert.Equal(t, 1, result.result.Stats.Deferred)
	assert.Equal(t, []string{path}, result.result.Stats.deferredRetryPaths)
	messages, err := database.GetAllMessages(t.Context(), "aider:"+id)
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, "appended", messages[2].Content)
	retryEngine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}}, Machine: "local"})
	t.Cleanup(retryEngine.Close)
	require.NoError(t, retryEngine.SyncPathsContext(t.Context(), []string{path}))
}

func TestAiderHandoffDuringSyncAll(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, parser.AiderHistoryFileName())
	first := "# aider chat started at 2026-06-09 14:01:00\n#### first\nanswer\n"
	second := "# aider chat started at 2026-06-09 15:01:00\n#### second\nanswer\n"
	require.NoError(t, os.WriteFile(path, []byte(first+second), 0o644))
	id, ok := parser.AiderRawIDAt(path, 0)
	require.True(t, ok)
	factory, ok := parser.ProviderFactoryByType(parser.AgentAider)
	require.True(t, ok)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var armed atomic.Bool
	parked := aiderHandoffFactory{hookedProviderFactory{ProviderFactory: factory, discover: func(ctx context.Context, provider parser.Provider) ([]parser.SourceRef, error) {
		sources, err := provider.Discover(ctx)
		if armed.Load() {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return sources, err
	}}}
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parked}})
	t.Cleanup(engine.Close)
	t.Cleanup(unblock)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	armed.Store(true)
	done := make(chan SyncStats, 1)
	go func() { done <- engine.SyncAll(t.Context(), nil) }()
	requireReceiveWithin(t, started, 10*time.Second)
	require.NoError(t, os.WriteFile(path, []byte(first+"#### appended\nnew answer\n"+second), 0o644))
	live := make(chan error, 1)
	go func() { live <- engine.SyncSingleSessionContext(t.Context(), "aider:"+id) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	unblock()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	stats := requireReceiveWithin(t, done, 10*time.Second)
	assert.Equal(t, 1, stats.Deferred)
	assert.Equal(t, []string{path}, stats.deferredRetryPaths)
	messages, err := database.GetAllMessages(t.Context(), "aider:"+id)
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, "appended", messages[2].Content)
}

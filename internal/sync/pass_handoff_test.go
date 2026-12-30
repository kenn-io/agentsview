package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/kiro"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

type hookedProviderFactory struct {
	parser.ProviderFactory
	parse func(context.Context, parser.ParseRequest)
	fail  func(parser.ParseRequest) error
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

func (p hookedProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if p.fail != nil {
		if err := p.fail(req); err != nil {
			return parser.ParseOutcome{}, err
		}
	}
	if p.parse != nil {
		p.parse(ctx, req)
	}
	return p.Provider.Parse(ctx, req)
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

func TestHandoffPreservesPassAnomalies(t *testing.T) {
	t.Parallel()
	engine := bareEngine(&Engine{})
	engine.syncMu.Lock()
	engine.writer.Anomalies.RecordMalformedLines("claude", "outer", 2)
	engine.writer.Anomalies.RecordUnsupportedSourceLayout("claude", "outer")
	liveStats := make(chan SyncStats, 1)
	go func() {
		engine.syncMu.LockLive()
		defer engine.syncMu.Unlock()
		engine.writer.Anomalies.RecordMalformedLines("codex", "inner", 3)
		var stats SyncStats
		engine.writer.Anomalies.MergeInto(&stats.Anomalies)
		liveStats <- stats
	}()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(t.Context()))
	engine.syncMu.Unlock()
	inner := testutil.RequireReceiveWithin(t, liveStats, 10*time.Second)
	assert.Equal(t, 3, inner.Anomalies.MalformedLinesTotal)
	assert.Zero(t, inner.Anomalies.UnsupportedSourceLayoutsTotal)
	var outer SyncStats
	engine.writer.Anomalies.MergeInto(&outer.Anomalies)
	assert.Equal(t, 2, outer.Anomalies.MalformedLinesTotal)
	assert.Equal(t, 1, outer.Anomalies.UnsupportedSourceLayoutsTotal)
}

func TestHandoffRefreshesClaudeSubagentContinuations(t *testing.T) {
	t.Parallel()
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
	ctx := claude.WithClaudeSubagentIndex(t.Context(), claude.NewLazyClaudeSubagentIndex())
	paths, err := claude.ClaudeSubagentMetaPaths(ctx, first)
	require.NoError(t, err)
	require.Len(t, paths, 2)
	third := write("parent-c", "2026-08-05T03:44:00Z", "third")
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- engine.SyncPathsContext(t.Context(), []string{third}) }()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
	messages, err := archive.GetAllMessages(t.Context(), "agent-worker")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	files := []parser.DiscoveredFile{{Agent: parser.AgentClaude, Path: first, ForceFullParse: true}}
	engine.collectAndBatchWithOptions(ctx, engine.startWorkers(ctx, files), 1, 1, nil, sessionwrite.ModeDefault, collectAndBatchOptions{})
	messages, err = archive.GetAllMessages(t.Context(), "agent-worker")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "third", messages[2].Content)
}

func TestHandoffRefreshesUnparsedWindsurfMember(t *testing.T) {
	t.Parallel()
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
	provider, ok := providers.New(parser.AgentWindsurf, parser.ProviderConfig{Roots: []string{root}})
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
	require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
	messages, err := archive.GetAllMessages(t.Context(), "windsurf:handoff")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "live reply", messages[1].Content)
	files := []parser.DiscoveredFile{{Agent: parser.AgentWindsurf, Path: sources[0].DisplayPath, ProviderSource: &sources[0], ProviderProcess: true, ForceFullParse: true}}
	engine.collectAndBatchWithOptions(ctx, engine.startWorkers(ctx, files), 1, 1, nil, sessionwrite.ModeDefault, collectAndBatchOptions{})
	messages, err = archive.GetAllMessages(t.Context(), "windsurf:handoff")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "live reply", messages[1].Content)
}

func TestLiveSyncYieldsToLiveRequests(t *testing.T) {
	t.Run("sync-all", liveSyncDuringSyncAll)
}

func liveSyncDuringSyncAll(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	factory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	first, later := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(first) })
	releaseLater := sync.OnceFunc(func() { close(later) })
	started := make(chan string, 4)
	var count atomic.Int32
	parked := parkedFactory(factory, started, first, later, &count)
	parse := parked.parse
	parked.parse = func(ctx context.Context, req parser.ParseRequest) {
		if filepath.Base(req.Source.DisplayPath) == "live.jsonl" {
			started <- req.Source.DisplayPath
			return
		}
		parse(ctx, req)
	}
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parked}})
	engine.writer.WorkerCountOverride = 1
	t.Cleanup(engine.Close)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseFirst)
	livePath := filepath.Join(root, "project", "live.jsonl")
	for _, id := range []string{"old-a", "old-b", "old-c"} {
		writeGroupedClaudeFixture(t, root, id)
	}
	passDone := make(chan SyncStats, 1)
	backend := testutil.NewWatchBackend[filewatch.BackendEvent](filewatch.RecursiveWatchResult{Watched: 1})
	watcher, err := filewatch.NewWatcherWithBackendOptions(0, 0, func(ctx context.Context, _ filewatch.WatchBatch) error {
		passDone <- engine.SyncAll(ctx, nil)
		return nil
	}, backend, 32, 4096, filewatch.WatcherOptions{LivePathHandoffs: true})
	require.NoError(t, err)
	watcher.Start()
	t.Cleanup(func() { releaseFirst(); releaseLater(); watcher.Stop() })
	backend.SendEvent(t, filewatch.BackendEvent{Path: filepath.Join(root, "pass"), Op: filewatch.BackendOpWrite})
	testutil.RequireReceiveWithin(t, started, 10*time.Second)
	testutil.RequireReceiveWithin(t, started, 10*time.Second)
	writeGroupedClaudeFixture(t, root, "live")
	live := make(chan error, 1)
	go func() { live <- engine.SyncPathsContext(t.Context(), []string{livePath}) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releaseFirst()
	require.NoError(t, testutil.RequireReceiveWithin(t, live, 10*time.Second))
	assert.Equal(t, "live.jsonl", filepath.Base(testutil.RequireReceiveWithin(t, started, 10*time.Second)))
	releaseLater()
	assert.Zero(t, testutil.RequireReceiveWithin(t, passDone, 10*time.Second).Failed)
}

func TestReconcileTombstonesMissingFileAfterLiveHandoff(t *testing.T) {
	t.Parallel()
	archive := openTestDB(t)
	root := t.TempDir()
	otherRoot := t.TempDir()
	factory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	first, later := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(first) })
	releaseLater := sync.OnceFunc(func() { close(later) })
	started := make(chan string, 4)
	var count atomic.Int32
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root, otherRoot}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parkedFactory(factory, started, first, later, &count)}})
	engine.writer.WorkerCountOverride = 1
	t.Cleanup(engine.Close)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseFirst)
	livePath := filepath.Join(root, "project", "live.jsonl")
	writeGroupedClaudeFixture(t, root, "missing")
	missingPath := filepath.Join(root, "project", "missing.jsonl")
	groups := []ProviderRootsGroup{{Agent: parser.AgentClaude, Roots: []string{root, otherRoot}}}
	require.NoError(t, engine.PollProviderRootsGrouped(t.Context(), groups, false))
	require.NoError(t, os.Remove(missingPath))
	for _, id := range []string{"old-a", "old-b", "old-c"} {
		writeGroupedClaudeFixture(t, root, id)
	}
	done := make(chan error, 1)
	go func() { done <- engine.PollProviderRootsGrouped(t.Context(), groups, false) }()
	testutil.RequireReceiveWithin(t, started, 10*time.Second)
	writeGroupedClaudeFixture(t, root, "live")
	live := make(chan error, 1)
	go func() { live <- engine.SyncPathsContext(t.Context(), []string{livePath}) }()
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releaseFirst()
	require.NoError(t, testutil.RequireReceiveWithin(t, live, 10*time.Second))
	releaseLater()
	err := testutil.RequireReceiveWithin(t, done, 10*time.Second)
	var incomplete *incompleteReconciliationError
	require.ErrorAs(t, err, &incomplete)
	assert.True(t, incomplete.ReconciliationRetryYieldOnly())
	assert.Equal(t, []string{root}, incomplete.ReconciliationRetryRoots())
	session, err := archive.GetSessionFull(t.Context(), "missing")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt)
	liveSession, err := archive.GetSessionFull(t.Context(), "live")
	require.NoError(t, err)
	require.NotNil(t, liveSession)
	assert.Nil(t, liveSession.SourceMissingAt)
	require.NoError(t, engine.ReconcileProviderRootsGrouped(t.Context(), groups))
	session, err = archive.GetSessionFull(t.Context(), "missing")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.NotNil(t, session.SourceMissingAt)
}

func TestHandoffKeepsPreferredKiroSession(t *testing.T) {
	t.Parallel()
	preferred, older := t.TempDir(), t.TempDir()
	openSource := func(root string) (*sql.DB, string) {
		path := filepath.Join(root, "data.sqlite3")
		database, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, database.Close()) })
		_, err = database.ExecContext(t.Context(), `CREATE TABLE conversations_v2 (key TEXT NOT NULL, conversation_id TEXT NOT NULL, value TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (key, conversation_id))`)
		require.NoError(t, err)
		return database, path
	}
	bestDB, bestPath := openSource(preferred)
	oldDB, oldPath := openSource(older)
	payload, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "kiro_sqlite", "overlap_payload.json"))
	require.NoError(t, err)
	insert := func(database *sql.DB, reply string) {
		_, err := database.ExecContext(t.Context(), `INSERT INTO conversations_v2 VALUES (?, ?, ?, ?, ?)`, "/project", "overlap-session", strings.ReplaceAll(string(payload), "Using the SQLite version.", reply), 1779015600000, 1779015610000)
		require.NoError(t, err)
	}
	insert(oldDB, "old reply")
	_, err = oldDB.ExecContext(t.Context(), `INSERT INTO conversations_v2 VALUES (?, ?, ?, ?, ?)`, "/project", "sibling-session", string(payload), 1779015600000, 1779015610000)
	require.NoError(t, err)
	archive := openTestDB(t)
	roots := []string{preferred, older}
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: roots}, Machine: "local"})
	t.Cleanup(engine.Close)
	provider, ok := providers.New(parser.AgentKiro, parser.ProviderConfig{Roots: roots})
	require.True(t, ok)
	ctx, cleanup, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	var sources []parser.SourceRef
	require.NoError(t, provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error { sources = append(sources, source); return nil }))
	require.Len(t, sources, 2)
	if !strings.Contains(sources[0].DisplayPath, "overlap-session") {
		sources[0], sources[1] = sources[1], sources[0]
	}
	candidate, ok := engine.reconciliationCandidate(ctx, provider, sources[0], roots, nil)
	require.True(t, ok)
	files, _, err := engine.rehydrateReconciliationPage(ctx, []reconciliationCandidate{candidate}, map[parser.AgentType]parser.Provider{parser.AgentKiro: provider}, false)
	require.NoError(t, err)
	require.Len(t, files, 1)
	dbSources, err := provider.SourcesForChangedPath(ctx, parser.ChangedPathRequest{Path: oldPath, EventKind: "write"})
	require.NoError(t, err)
	require.Len(t, dbSources, 1)
	files = append(files, parser.DiscoveredFile{Agent: parser.AgentKiro, Path: oldPath, ProviderSource: &dbSources[0], ProviderProcess: true})
	insert(bestDB, "live reply")
	ctx = withHandoffPass(ctx)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- engine.SyncPathsContext(t.Context(), []string{bestPath}) }()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
	engine.collectAndBatch(ctx, engine.startWorkers(ctx, files), len(files), len(files), nil, sessionwrite.ModeDefault)
	messages, err := archive.GetAllMessages(t.Context(), "kiro:overlap-session")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "live reply", messages[1].Content)
	assert.Equal(t, kiro.KiroSQLiteVirtualPath(bestPath, "overlap-session"), archive.GetSessionFilePath(t.Context(), "kiro:overlap-session"))
	assert.Equal(t, kiro.KiroSQLiteVirtualPath(oldPath, "sibling-session"), archive.GetSessionFilePath(t.Context(), "kiro:sibling-session"))
}

func TestPublicSyncKeepsPreferredKiroAfterHandoff(t *testing.T) {
	t.Run("all", func(t *testing.T) {
		base := t.TempDir()
		blockRoot, blockRoot2 := filepath.Join(base, "a"), filepath.Join(base, "b")
		bestRoot, oldRoot := filepath.Join(base, "c"), filepath.Join(base, "d")
		openSource := func(root string) (*sql.DB, string) {
			require.NoError(t, os.MkdirAll(root, 0o755))
			path := filepath.Join(root, "data.sqlite3")
			source, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, source.Close()) })
			_, err = source.ExecContext(t.Context(), `CREATE TABLE conversations_v2 (key TEXT NOT NULL, conversation_id TEXT NOT NULL, value TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (key, conversation_id))`)
			require.NoError(t, err)
			return source, path
		}
		blockDB, blockPath := openSource(blockRoot)
		blockDB2, blockPath2 := openSource(blockRoot2)
		bestDB, bestPath := openSource(bestRoot)
		oldDB, oldPath := openSource(oldRoot)
		payload, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "kiro_sqlite", "overlap_payload.json"))
		require.NoError(t, err)
		insert := func(source *sql.DB, id, reply string) {
			_, err := source.ExecContext(t.Context(), `INSERT INTO conversations_v2 VALUES (?, ?, ?, ?, ?)`, "/project", id, strings.ReplaceAll(string(payload), "Using the SQLite version.", reply), 1779015600000, 1779015610000)
			require.NoError(t, err)
		}
		insert(blockDB, "block", "block")
		insert(blockDB2, "block-2", "block")
		insert(oldDB, "overlap-session", "old reply")
		insert(oldDB, "sibling-session", "sibling reply")
		started, release := make(chan string, 2), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		factory, ok := providers.FactoryByType(parser.AgentKiro)
		require.True(t, ok)
		wrapped := hookedProviderFactory{ProviderFactory: factory, parse: func(ctx context.Context, req parser.ParseRequest) {
			if req.Source.DisplayPath == blockPath || req.Source.DisplayPath == blockPath2 {
				started <- req.Source.DisplayPath
				<-release
			}
		}}
		archive := openTestDB(t)
		roots := []string{bestRoot, oldRoot, blockRoot, blockRoot2}
		engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: roots}, Machine: "local", ProviderFactories: []parser.ProviderFactory{wrapped}})
		engine.writer.WorkerCountOverride = 2
		t.Cleanup(engine.Close)
		done := make(chan error, 1)
		go func() {
			stats := engine.SyncAll(t.Context(), nil)
			if stats.Failed != 0 || stats.Aborted {
				done <- errors.New("sync failed")
				return
			}
			done <- nil
		}()
		first := testutil.RequireReceiveWithin(t, started, 10*time.Second)
		second := testutil.RequireReceiveWithin(t, started, 10*time.Second)
		require.ElementsMatch(t, []string{blockPath, blockPath2}, []string{first, second})
		insert(bestDB, "overlap-session", "live reply")
		live := make(chan error, 1)
		go func() { live <- engine.SyncPathsContext(t.Context(), []string{bestPath}) }()
		require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
		releaseOnce()
		require.NoError(t, testutil.RequireReceiveWithin(t, live, 10*time.Second))
		require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
		messages, err := archive.GetAllMessages(t.Context(), "kiro:overlap-session")
		require.NoError(t, err)
		require.Len(t, messages, 2)
		assert.Equal(t, "live reply", messages[1].Content)
		assert.Equal(t, kiro.KiroSQLiteVirtualPath(bestPath, "overlap-session"), archive.GetSessionFilePath(t.Context(), "kiro:overlap-session"))
		assert.Equal(t, kiro.KiroSQLiteVirtualPath(oldPath, "sibling-session"), archive.GetSessionFilePath(t.Context(), "kiro:sibling-session"))
	})
}

func TestPendingWritesFlushWhileLiveWaits(t *testing.T) {
	t.Parallel()
	archive := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	results := make(chan FileResult, 2)
	jobs := make([]FileResult, 0, 2)
	for _, name := range []string{"first", "second"} {
		writeGroupedClaudeFixture(t, root, name)
		path := filepath.Join(root, "project", name+".jsonl")
		job := engine.files.Process(t.Context(), parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path})
		require.NoError(t, job.Err)
		jobs = append(jobs, FileResult{Result: job, agent: parser.AgentClaude, Path: path, machine: "local", retentionLease: job.RetentionLease})
	}
	ctx := engine.withPassGate(t.Context(), sessionwrite.ModeDefault)
	gate := passGateFrom(ctx)
	gate.started = 2
	observed := make(chan struct{}, 2)
	written := make(chan struct{}, 2)
	engine.writeBatchOverride = func(batch []sessionwrite.PendingWrite, mode sessionwrite.Mode, force bool) (int, int, int, int) {
		written <- struct{}{}
		return engine.writer.WriteBatch(batch, mode, force)
	}
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	finished := make(chan SyncStats, 1)
	results <- jobs[0]
	go func() {
		finished <- engine.collectAndBatchWithOptions(ctx, results, 2, 2, nil, sessionwrite.ModeDefault, collectAndBatchOptions{observeResult: func(FileResult) { observed <- struct{}{} }})
	}()
	testutil.RequireReceiveWithin(t, observed, 10*time.Second)
	live := make(chan struct{})
	go func() { engine.syncMu.LockLive(); engine.syncMu.Unlock(); close(live) }()
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	testutil.RequireReceiveWithin(t, written, 10*time.Second)
	results <- jobs[1]
	close(results)
	testutil.RequireReceiveWithin(t, live, 10*time.Second)
	assert.Zero(t, testutil.RequireReceiveWithin(t, finished, 10*time.Second).Failed)
}

// flushOffered reports whether a flush waits in inbox. It puts the work back,
// so call it only while the pass is parked and nothing else takes work.
func flushOffered(inbox *filewatch.EventSink) bool {
	work := inbox.TakeFlush()
	if work == nil {
		return false
	}
	inbox.OfferFlush(work)
	return true
}

func TestFlushPendingHandsOffPathsWithLiveCallbackBusy(t *testing.T) {
	t.Parallel()
	archive := openTestDB(t)
	root := t.TempDir()
	for _, id := range []string{"secondary", "flushed"} {
		writeGroupedClaudeFixture(t, root, id)
	}
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	backend := testutil.NewWatchBackend[filewatch.BackendEvent](filewatch.RecursiveWatchResult{Watched: 1})
	started := make(chan struct{})
	handoff := make(chan struct{})
	handoffOnce := sync.OnceFunc(func() { close(handoff) })
	handedOff := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	var count atomic.Int32
	var inbox *filewatch.EventSink // set before started closes
	w, err := filewatch.NewWatcherWithBackendOptions(0, 0, func(ctx context.Context, batch filewatch.WatchBatch) error {
		if count.Add(1) == 1 {
			inbox = filewatch.LiveInboxFrom(ctx)
			ctx, _ = engine.bindLiveDrain(ctx)
			engine.syncMu.Lock()
			defer engine.syncMu.Unlock()
			close(started)
			<-handoff
			engine.handoffLive(ctx)
			close(handedOff)
			<-release
			return nil
		}
		_, err := engine.SyncWatchBatchThenRun(ctx, batch, nil, nil)
		return err
	}, backend, 32, 4096, filewatch.WatcherOptions{LivePathHandoffs: true})
	require.NoError(t, err)
	w.Start()
	t.Cleanup(func() { handoffOnce(); releaseOnce(); w.Stop() })
	backend.SendEvent(t, filewatch.BackendEvent{Path: filepath.Join(root, "primary"), Op: filewatch.BackendOpWrite})
	testutil.RequireReceiveWithin(t, started, 10*time.Second)
	backend.SendEvent(t, filewatch.BackendEvent{Path: filepath.Join(root, "project", "secondary.jsonl"), Op: filewatch.BackendOpWrite})
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	path := filepath.Join(root, "project", "flushed.jsonl")
	inbox.Add(filewatch.BackendEvent{Path: path, Op: filewatch.BackendOpWrite})
	flushed := make(chan error, 1)
	go func() { flushed <- w.FlushPending(t.Context()) }()
	require.Eventually(t, func() bool { return flushOffered(inbox) }, 10*time.Second, time.Millisecond)
	handoffOnce()
	testutil.RequireReceiveWithin(t, handedOff, 10*time.Second)
	session, err := archive.GetSessionFull(t.Context(), "flushed")
	require.NoError(t, err)
	require.NotNil(t, session)
	select {
	case err := <-flushed:
		require.FailNowf(t, "flush finished before primary callback", "%v", err)
	default:
	}
	releaseOnce()
	require.NoError(t, testutil.RequireReceiveWithin(t, flushed, 10*time.Second))
}

func TestFlushDrainReportsFailure(t *testing.T) {
	t.Parallel()
	archive := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	sink := filewatch.NewEventSink(32, 4096)
	done := make(chan error, 1)
	sink.OfferFlush(&filewatch.FlushWork{Batch: filewatch.WatchBatch{Paths: []string{filepath.Join(root, "session.jsonl")}}, Done: done})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	drain := &liveDrain{sink: sink}
	ctx = context.WithValue(ctx, liveDrainKey{}, drain)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	require.True(t, engine.drainLivePaths(ctx, func() {}))
	require.Error(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
	retry, ok := filewatch.RetryBatch(drain.err)
	require.True(t, ok)
	assert.Equal(t, []string{filepath.Join(root, "session.jsonl")}, retry.Paths)
}

func TestFlushDrainRetriesFailedPath(t *testing.T) {
	t.Parallel()
	archive := openTestDB(t)
	root := t.TempDir()
	for _, id := range []string{"secondary", "flushed"} {
		writeGroupedClaudeFixture(t, root, id)
	}
	factory, ok := providers.FactoryByType(parser.AgentClaude)
	require.True(t, ok)
	var failing atomic.Bool
	failing.Store(true)
	wrapped := hookedProviderFactory{ProviderFactory: factory, fail: func(req parser.ParseRequest) error {
		if filepath.Base(req.Source.DisplayPath) == "flushed.jsonl" && failing.Load() {
			return errors.New("temporary source read failure")
		}
		return nil
	}}
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{wrapped}})
	t.Cleanup(engine.Close)
	backend := testutil.NewWatchBackend[filewatch.BackendEvent](filewatch.RecursiveWatchResult{Watched: 1})
	started, handoff, handedOff, release := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	handoffOnce, releaseOnce := sync.OnceFunc(func() { close(handoff) }), sync.OnceFunc(func() { close(release) })
	var calls atomic.Int32
	var inbox *filewatch.EventSink // set before started closes
	w, err := filewatch.NewWatcherWithBackendOptions(0, 0, func(ctx context.Context, batch filewatch.WatchBatch) error {
		if calls.Add(1) == 1 {
			inbox = filewatch.LiveInboxFrom(ctx)
			ctx, drain := engine.bindLiveDrain(ctx)
			engine.syncMu.Lock()
			defer engine.syncMu.Unlock()
			close(started)
			<-handoff
			engine.handoffLive(ctx)
			close(handedOff)
			<-release
			return drain.err
		}
		_, err := engine.SyncWatchBatchThenRun(ctx, batch, nil, nil)
		return err
	}, backend, 32, 4096, filewatch.WatcherOptions{LivePathHandoffs: true})
	require.NoError(t, err)
	w.Start()
	t.Cleanup(func() { handoffOnce(); releaseOnce(); w.Stop() })
	backend.SendEvent(t, filewatch.BackendEvent{Path: filepath.Join(root, "primary"), Op: filewatch.BackendOpWrite})
	testutil.RequireReceiveWithin(t, started, 10*time.Second)
	backend.SendEvent(t, filewatch.BackendEvent{Path: filepath.Join(root, "project", "secondary.jsonl"), Op: filewatch.BackendOpWrite})
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	path := filepath.Join(root, "project", "flushed.jsonl")
	inbox.Add(filewatch.BackendEvent{Path: path, Op: filewatch.BackendOpWrite})
	flushed := make(chan error, 1)
	go func() { flushed <- w.FlushPending(t.Context()) }()
	require.Eventually(t, func() bool { return flushOffered(inbox) }, 10*time.Second, time.Millisecond)
	handoffOnce()
	testutil.RequireReceiveWithin(t, handedOff, 10*time.Second)
	failing.Store(false)
	releaseOnce()
	require.Error(t, testutil.RequireReceiveWithin(t, flushed, 10*time.Second))
	require.Eventually(t, func() bool {
		session, err := archive.GetSessionFull(t.Context(), "flushed")
		return err == nil && session != nil
	}, 10*time.Second, 10*time.Millisecond)
}

// turnTestPass runs a gated collect pass over three prepared sources while the
// test holds the engine lock as the pass's owner. The first result is already
// observed when it returns.
type turnTestPass struct {
	engine       *Engine
	jobs         []FileResult
	results      chan FileResult
	closeResults func()
	observed     chan struct{}
	finished     chan SyncStats
	unlock       func()
}

func startTurnTestPass(t *testing.T, turn time.Duration) turnTestPass {
	t.Helper()
	archive := openTestDB(t)
	root := t.TempDir()
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	engine.passTurnOverride = func(time.Duration) time.Duration { return turn }
	p := turnTestPass{engine: engine, results: make(chan FileResult, 3), observed: make(chan struct{}, 3), finished: make(chan SyncStats, 1)}
	for _, name := range []string{"first", "second", "third"} {
		writeGroupedClaudeFixture(t, root, name)
		path := filepath.Join(root, "project", name+".jsonl")
		job := engine.files.Process(t.Context(), parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path})
		require.NoError(t, job.Err)
		p.jobs = append(p.jobs, FileResult{Result: job, agent: parser.AgentClaude, Path: path, machine: "local", retentionLease: job.RetentionLease})
	}
	ctx := engine.withPassGate(t.Context(), sessionwrite.ModeDefault)
	engine.syncMu.Lock()
	p.unlock = sync.OnceFunc(engine.syncMu.Unlock)
	t.Cleanup(p.unlock)
	p.closeResults = sync.OnceFunc(func() { close(p.results) })
	collected := make(chan struct{})
	// Runs before the unlock and engine close. The test context is canceled
	// by then, so closing the results lets a collector stuck draining exit.
	t.Cleanup(func() {
		p.closeResults()
		select {
		case <-collected:
		case <-time.After(10 * time.Second):
			assert.Fail(t, "collector did not exit")
		}
	})
	p.results <- p.jobs[0]
	go func() {
		defer close(collected)
		p.finished <- engine.collectAndBatchWithOptions(ctx, p.results, 3, 3, nil, sessionwrite.ModeDefault, collectAndBatchOptions{observeResult: func(FileResult) { p.observed <- struct{}{} }})
	}()
	testutil.RequireReceiveWithin(t, p.observed, 10*time.Second)
	return p
}

// lockLiveOnce takes the engine lock as live work and reports when it held it.
func lockLiveOnce(e *Engine) <-chan struct{} {
	held := make(chan struct{})
	go func() { e.syncMu.LockLive(); close(held); e.syncMu.Unlock() }()
	return held
}

// handOffOnce makes the pass yield to one live caller and waits until the
// pass holds the lock again.
func (p turnTestPass) handOffOnce(t *testing.T) {
	t.Helper()
	testutil.RequireReceiveWithin(t, lockLiveOnce(p.engine), 10*time.Second)
	require.Eventually(t, func() bool { return p.engine.syncMu.waiting() == 0 }, 10*time.Second, time.Millisecond)
}

func TestPassKeepsItsTurnAfterLiveHandoff(t *testing.T) {
	t.Parallel()
	p := startTurnTestPass(t, time.Hour)
	p.handOffOnce(t)
	next := lockLiveOnce(p.engine)
	require.Eventually(t, p.engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	p.results <- p.jobs[1]
	testutil.RequireReceiveWithin(t, p.observed, 10*time.Second)
	p.results <- p.jobs[2]
	p.closeResults()
	assert.Zero(t, testutil.RequireReceiveWithin(t, p.finished, 10*time.Second).Failed)
	select {
	case <-next:
		require.FailNow(t, "live work took the lock during the pass's turn")
	default:
	}
	p.unlock()
	testutil.RequireReceiveWithin(t, next, 10*time.Second)
}

func TestPassHandsOffWhenItsTurnEnds(t *testing.T) {
	t.Parallel()
	p := startTurnTestPass(t, time.Second)
	p.handOffOnce(t)
	// No result arrives, so only the end of the turn can wake the pass.
	testutil.RequireReceiveWithin(t, lockLiveOnce(p.engine), 10*time.Second)
	p.results <- p.jobs[1]
	p.results <- p.jobs[2]
	p.closeResults()
	assert.Zero(t, testutil.RequireReceiveWithin(t, p.finished, 10*time.Second).Failed)
}

func TestPassGateAdmitsReadsDuringTurn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		turn  time.Duration
		admit bool
	}{
		{name: "turn-owed", turn: time.Hour, admit: true},
		{name: "no-turn", turn: 0, admit: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lock engineSyncLock
			lock.Lock()
			pass := &handoffPassState{}
			if tc.turn > 0 {
				pass.startTurn(tc.turn)
			}
			gate := &passGate{pass: pass, resume: make(chan struct{})}
			live := make(chan struct{})
			go func() { lock.LockLive(); lock.Unlock(); close(live) }()
			require.Eventually(t, lock.liveWaiting, 10*time.Second, time.Millisecond)
			admitted := make(chan struct{})
			go func() { gate.admit(t.Context(), &lock); close(admitted) }()
			if tc.admit {
				testutil.RequireReceiveWithin(t, admitted, 10*time.Second)
			} else {
				require.Never(t, func() bool {
					select {
					case <-admitted:
						return true
					default:
						return false
					}
				}, time.Second, 10*time.Millisecond, "a read started while live work waited")
			}
			lock.Unlock()
			testutil.RequireReceiveWithin(t, live, 10*time.Second)
			// The pass resumes its gate after the live work, as handoff does.
			gate.resumeAll()
			testutil.RequireReceiveWithin(t, admitted, 10*time.Second)
		})
	}
}

func TestPassHandsOffAfterItsTurnWhenArrivalWasConsumed(t *testing.T) {
	t.Parallel()
	p := startTurnTestPass(t, time.Second)
	holding, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	// The suspended pass waits for this caller, so release it before the
	// pass's cleanup joins the collector.
	t.Cleanup(releaseOnce)
	go func() {
		p.engine.syncMu.LockLive()
		close(holding)
		<-release
		p.engine.syncMu.Unlock()
	}()
	testutil.RequireReceiveWithin(t, holding, 10*time.Second)
	// A later live caller queues behind the suspended pass, and other live
	// work consumes its arrival signal before the pass resumes.
	later := lockLiveOnce(p.engine)
	require.Eventually(t, func() bool { return p.engine.syncMu.waiting() == 2 }, 10*time.Second, time.Millisecond)
	select {
	case <-p.engine.syncMu.liveArrivals():
	default:
	}
	releaseOnce()
	// No result arrives, so only the pass's own check can hand off to it.
	testutil.RequireReceiveWithin(t, later, 10*time.Second)
	p.results <- p.jobs[1]
	p.results <- p.jobs[2]
	p.closeResults()
	assert.Zero(t, testutil.RequireReceiveWithin(t, p.finished, 10*time.Second).Failed)
}

type hookedReconciliationSpool struct {
	reconciliationSpoolStore
	onAdd func(context.Context, reconciliationCandidate)
}

func (s *hookedReconciliationSpool) Add(ctx context.Context, candidate reconciliationCandidate) error {
	if s.onAdd != nil {
		s.onAdd(ctx, candidate)
	}
	return s.reconciliationSpoolStore.Add(ctx, candidate)
}

func TestStreamReconciliationHandsOffToLiveUpdateDuringListing(t *testing.T) {
	t.Parallel()
	archive := openTestDB(t)
	root := t.TempDir()
	for _, name := range []string{"conv-a", "conv-b"} {
		writeGroupedClaudeFixture(t, root, name)
	}
	targetPath := filepath.Join(root, "project", "conv-a.jsonl")

	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), nil, true))

	defaultFactory := engine.reconciliationSpoolFactory
	var calls int
	liveDone := make(chan error, 1)
	var secondSawReply bool
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := defaultFactory(ctx, path)
		if err != nil {
			return nil, err
		}
		return &hookedReconciliationSpool{
			reconciliationSpoolStore: spool,
			onAdd: func(ctx context.Context, _ reconciliationCandidate) {
				calls++
				switch calls {
				case 1:
					f, err := os.OpenFile(targetPath, os.O_APPEND|os.O_WRONLY, 0o644)
					require.NoError(t, err)
					_, err = f.WriteString(testjsonl.NewSessionBuilder().
						AddClaudeAssistant("2024-01-01T00:01:00Z", "live reply").
						String())
					require.NoError(t, err)
					require.NoError(t, f.Close())
					go func() {
						liveDone <- engine.SyncPathsContext(t.Context(), []string{targetPath})
					}()
					require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
				case 2:
					messages, err := archive.GetAllMessages(ctx, "conv-a")
					require.NoError(t, err)
					for _, msg := range messages {
						if msg.Content == "live reply" {
							secondSawReply = true
							break
						}
					}
				}
			},
		}, nil
	}

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), nil, true))
	require.NoError(t, testutil.RequireReceiveWithin(t, liveDone, 10*time.Second))
	assert.Equal(t, 2, calls)
	assert.True(t, secondSawReply, "live reply should be stored before the second conversation is listed")
}

func TestStreamReconciliationSkipsHandoffWhenCacheWritten(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, aider.AiderHistoryFileName())
	history := "# aider chat started at 2026-06-09 14:01:00\n#### first prompt  \nfirst answer\n" +
		"# aider chat started at 2026-06-09 14:01:00\n#### second prompt  \nsecond answer\n"
	require.NoError(t, os.WriteFile(historyPath, []byte(history), 0o644))

	firstRawID, ok := aider.AiderRawIDAt(historyPath, 0)
	require.True(t, ok)
	secondRawID, ok := aider.AiderRawIDAt(historyPath, 1)
	require.True(t, ok)
	expectedIDs := []string{"aider:" + firstRawID, "aider:" + secondRawID}

	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	defaultFactory := engine.reconciliationSpoolFactory
	var calls int
	var liveHeld <-chan struct{}
	var ranBetween atomic.Bool
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := defaultFactory(ctx, path)
		if err != nil {
			return nil, err
		}
		return &hookedReconciliationSpool{
			reconciliationSpoolStore: spool,
			onAdd: func(_ context.Context, _ reconciliationCandidate) {
				calls++
				switch calls {
				case 1:
					liveHeld = lockLiveOnce(engine)
					require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
				case 2:
					select {
					case <-liveHeld:
						ranBetween.Store(true)
					default:
					}
				}
			},
		}, nil
	}

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), nil, true))
	require.NotNil(t, liveHeld)
	testutil.RequireReceiveWithin(t, liveHeld, 10*time.Second)
	assert.Equal(t, 2, calls)
	assert.False(t, ranBetween.Load(), "queued live update must not run while Aider writes to the reconciliation cache")
	page, err := archive.ListSessions(t.Context(), db.SessionFilter{
		Agent: string(parser.AgentAider), Limit: 10,
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, expectedIDs, sessionIDs(page.Sessions))
}

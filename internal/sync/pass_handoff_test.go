package sync

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

type parkedFactory struct {
	parser.ProviderFactory
	started chan string
	first   <-chan struct{}
	later   <-chan struct{}
	count   *atomic.Int32
}

func (f parkedFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return parkedProvider{Provider: f.ProviderFactory.NewProvider(cfg), started: f.started, first: f.first, later: f.later, count: f.count}
}

type parkedProvider struct {
	parser.Provider
	started chan string
	first   <-chan struct{}
	later   <-chan struct{}
	count   *atomic.Int32
}

func (p parkedProvider) DiscoverEach(ctx context.Context, visit func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, visit)
}
func (p parkedProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if filepath.Base(req.Source.DisplayPath) != "live.jsonl" {
		n := p.count.Add(1)
		p.started <- req.Source.DisplayPath
		wait := p.later
		if n <= 2 {
			wait = p.first
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return parser.ParseOutcome{}, ctx.Err()
		}
	}
	return p.Provider.Parse(ctx, req)
}

func TestSyncAllYieldsAfterStartedFiles(t *testing.T) {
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
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parkedFactory{factory, started, first, later, &count}}})
	engine.workerCountOverride = 1
	t.Cleanup(engine.Close)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseFirst)
	done := make(chan SyncStats, 1)
	go func() { done <- engine.SyncAll(t.Context(), nil) }()
	requireReceiveWithin(t, started, 10*time.Second)
	requireReceiveWithin(t, started, 10*time.Second)
	writeGroupedClaudeFixture(t, root, "live")
	live := make(chan error, 1)
	go func() {
		live <- engine.SyncPathsContext(t.Context(), []string{filepath.Join(root, "project", "live.jsonl")})
	}()
	require.Eventually(t, func() bool { return engine.syncMu.waiting() > 0 }, 10*time.Second, time.Millisecond)
	releaseFirst()
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	session, err := archive.GetSession(t.Context(), "live")
	require.NoError(t, err)
	assert.NotNil(t, session)
	releaseLater()
	stats := requireReceiveWithin(t, done, 10*time.Second)
	assert.Zero(t, stats.Failed)
}

func TestPassGateCancellationResumesProducer(t *testing.T) {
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
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{parkedFactory{factory, started, first, later, &count}}})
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
	ctx = engine.withPassGate(ctx, files, syncWriteDefault)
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
	require.Eventually(t, func() bool { gate.mu.Lock(); defer gate.mu.Unlock(); return gate.paused }, 10*time.Second, time.Millisecond)
	cancel()
	stats := requireReceiveWithin(t, done, 10*time.Second)
	assert.True(t, stats.Aborted)
	requireReceiveWithin(t, waiter, 10*time.Second)
}

type discoveryParkFactory struct {
	parser.ProviderFactory
	started, second chan struct{}
	release, finish <-chan struct{}
	calls           *atomic.Int32
}

func (f discoveryParkFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return discoveryParkProvider{Provider: f.ProviderFactory.NewProvider(cfg), discoveryParkFactory: f}
}

type discoveryParkProvider struct {
	parser.Provider
	discoveryParkFactory
}

func (p discoveryParkProvider) DiscoverEach(ctx context.Context, visit func(parser.SourceRef) error) error {
	if p.calls.Add(1) != 1 {
		return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, visit)
	}
	count := 0
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		count++
		if count == 2 {
			close(p.started)
			select {
			case <-p.release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := visit(source); err != nil {
			return err
		}
		if count == 2 {
			close(p.second)
			select {
			case <-p.finish:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
}

func TestSyncAllYieldsDuringDiscoveryToWatchBatch(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	writeGroupedClaudeFixture(t, root, "old-a")
	writeGroupedClaudeFixture(t, root, "old-b")
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	started, second := make(chan struct{}), make(chan struct{})
	release, finish := make(chan struct{}), make(chan struct{})
	releaseOnce, finishOnce := sync.OnceFunc(func() { close(release) }), sync.OnceFunc(func() { close(finish) })
	var calls atomic.Int32
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{discoveryParkFactory{factory, started, second, release, finish, &calls}}})
	t.Cleanup(engine.Close)
	t.Cleanup(finishOnce)
	t.Cleanup(releaseOnce)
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
	require.NoError(t, requireReceiveWithin(t, live, 10*time.Second))
	requireReceiveWithin(t, second, 10*time.Second)
	session, err := archive.GetSession(t.Context(), "live")
	require.NoError(t, err)
	assert.NotNil(t, session)
	finishOnce()
	stats := requireReceiveWithin(t, done, 10*time.Second)
	assert.Zero(t, stats.Failed)
}

func TestPassGateKeepsBatchingWithoutWaiter(t *testing.T) {
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	const total = 4
	results := make(chan syncJob, total)
	jobs := make([]syncJob, 0, total)
	for i := range total {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("%d.jsonl", i))
		jobs = append(jobs, syncJob{results: []parser.ParseResult{{Session: parser.ParsedSession{ID: fmt.Sprintf("session-%d", i), Project: "project", Machine: "local", Agent: parser.AgentClaude, File: parser.FileInfo{Path: path, Size: 1, Mtime: 1}}}}, agent: parser.AgentClaude, path: path, machine: "local"})
	}
	written := make(chan int, total)
	engine.writeBatchOverride = func(pending []pendingWrite, _ syncWriteMode, _ bool) (int, int, int, int) {
		written <- len(pending)
		return len(pending), 0, 0, 0
	}
	first := make(chan struct{})
	done := make(chan SyncStats, 1)
	ctx := engine.withPassGate(t.Context(), nil, syncWriteDefault)
	go func() {
		engine.syncMu.Lock()
		defer engine.syncMu.Unlock()
		done <- engine.collectAndBatchWithOptions(ctx, results, total, total, nil, syncWriteDefault, collectAndBatchOptions{observeResult: func(job syncJob) {
			if job.path == jobs[0].path {
				close(first)
			}
		}})
	}()
	results <- jobs[0]
	requireReceiveWithin(t, first, 10*time.Second)
	// The gap proves that a waiting collector does not publish an incomplete batch.
	select {
	case size := <-written:
		assert.Fail(t, "published before the remaining results", "batch size %d", size)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence of a write during a result gap is the behavior under test.
	}
	for _, job := range jobs[1:] {
		results <- job
	}
	close(results)
	stats := requireReceiveWithin(t, done, 10*time.Second)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, total, requireReceiveWithin(t, written, 10*time.Second))
	assert.Empty(t, written)
}

type parkedReconciliationSpool struct {
	reconciliationSpoolStore
	started  chan struct{}
	release  <-chan struct{}
	once     sync.Once
	second   chan struct{}
	finish   <-chan struct{}
	pageOnce sync.Once
}

func (s *parkedReconciliationSpool) Add(ctx context.Context, candidate reconciliationCandidate) error {
	err := s.reconciliationSpoolStore.Add(ctx, candidate)
	s.once.Do(func() { close(s.started); <-s.release })
	return err
}
func (s *parkedReconciliationSpool) Page(ctx context.Context, cursor reconciliationCursor, limit int) ([]reconciliationCandidate, error) {
	s.pageOnce.Do(func() { close(s.second); <-s.finish })
	return s.reconciliationSpoolStore.Page(ctx, cursor, limit)
}

func TestReconcileRetriesSharedSourceAfterHandoff(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "chat.db")
	source, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer source.Close()
	_, err = source.ExecContext(t.Context(), `
CREATE TABLE alembic_version (version_num VARCHAR(32) NOT NULL);
INSERT INTO alembic_version VALUES ('split-sync-test');
CREATE TABLE conversations (workspace_id BIGINT NOT NULL DEFAULT 0, id VARCHAR(64), created_at INTEGER, updated_at INTEGER, title TEXT, parent_conversation_id VARCHAR(64), root_conversation_id VARCHAR(64), next_position INTEGER, PRIMARY KEY (workspace_id, id));
CREATE INDEX ix_conversations_updated_at ON conversations(workspace_id, updated_at, id);
CREATE TABLE omnigent_conversation_metadata (workspace_id BIGINT NOT NULL DEFAULT 0, id VARCHAR(64), kind SMALLINT, sub_agent_name VARCHAR(128), session_usage TEXT, workspace VARCHAR(2048), git_branch VARCHAR(255), PRIMARY KEY (workspace_id, id));
CREATE TABLE agent_configuration (workspace_id BIGINT NOT NULL DEFAULT 0, conversation_id VARCHAR(64), agent_id VARCHAR(64), reasoning_effort VARCHAR(32), model_override VARCHAR(128), harness_override VARCHAR(64), PRIMARY KEY (workspace_id, conversation_id));
CREATE TABLE conversation_items (workspace_id BIGINT NOT NULL DEFAULT 0, conversation_id VARCHAR(64) NOT NULL, id VARCHAR(64) NOT NULL, position INTEGER NOT NULL, type SMALLINT NOT NULL, data TEXT NOT NULL, search_text TEXT NOT NULL, PRIMARY KEY (workspace_id, conversation_id, id));
CREATE INDEX ix_conversation_items_conversation_id_position ON conversation_items(workspace_id, conversation_id, position);`)
	require.NoError(t, err)
	add := func(id string) {
		_, insertErr := source.ExecContext(t.Context(), `INSERT INTO conversations (workspace_id,id,created_at,updated_at,title,root_conversation_id) VALUES (0,?,1,2,?,?)`, id, id, id)
		require.NoError(t, insertErr)
		_, insertErr = source.ExecContext(t.Context(), `INSERT INTO omnigent_conversation_metadata (workspace_id,id,kind,workspace) VALUES (0,?,1,'/work/project')`, id)
		require.NoError(t, insertErr)
		_, insertErr = source.ExecContext(t.Context(), `INSERT INTO conversation_items (workspace_id,conversation_id,id,position,type,data,search_text) VALUES (0,?,?,0,1,?,'initial')`, id, id+"_0", `{"role":"user","content":[{"type":"input_text","text":"initial"}]}`)
		require.NoError(t, insertErr)
	}
	for _, id := range []string{"kept-a", "kept-b", "missing"} {
		add(id)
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
		_, err = source.ExecContext(t.Context(), "DELETE FROM "+table+" WHERE "+column+" = ?", "missing")
		require.NoError(t, err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	second, finish := make(chan struct{}), make(chan struct{})
	finishOnce := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(finishOnce)
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	defaultFactory := engine.reconciliationSpoolFactory
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		spool, err := defaultFactory(ctx, path)
		if err != nil {
			return nil, err
		}
		return &parkedReconciliationSpool{reconciliationSpoolStore: spool, started: started, release: release, second: second, finish: finish}, nil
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
	requireReceiveWithin(t, second, 10*time.Second)
	during, err := archive.GetSessionFull(t.Context(), "omnigent:0:missing")
	require.NoError(t, err)
	require.NotNil(t, during)
	assert.Nil(t, during.SourceMissingAt, "live refresh must preserve the unrelated member")
	finishOnce()
	reconcileErr := requireReceiveWithin(t, done, 10*time.Second)
	var retry *incompleteReconciliationError
	require.ErrorAs(t, reconcileErr, &retry)
	assert.Contains(t, retry.ReconciliationRetryRoots(), root)
	missing, err := archive.GetSessionFull(t.Context(), "omnigent:0:missing")
	require.NoError(t, err)
	require.NotNil(t, missing)
	assert.Nil(t, missing.SourceMissingAt)
	newSession, err := archive.GetSession(t.Context(), "omnigent:0:new")
	require.NoError(t, err)
	require.NotNil(t, newSession)
	engine.reconciliationSpoolFactory = defaultFactory
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentOmnigent, []string{root}))
	missing, err = archive.GetSessionFull(t.Context(), "omnigent:0:missing")
	require.NoError(t, err)
	assertSourceMissingState(t, missing)
	newSession, err = archive.GetSession(t.Context(), "omnigent:0:new")
	require.NoError(t, err)
	assert.NotNil(t, newSession)
}

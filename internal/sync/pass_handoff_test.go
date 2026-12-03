package sync

import (
	"context"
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

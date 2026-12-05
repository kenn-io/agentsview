package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type daemonWatchContextKey struct{}

type daemonWatchContextFactory struct {
	parser.ProviderFactory
	seen  chan context.Context
	block bool
}

func (f daemonWatchContextFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return daemonWatchContextProvider{Provider: f.ProviderFactory.NewProvider(cfg), seen: f.seen, block: f.block}
}

type daemonWatchContextProvider struct {
	parser.Provider
	seen  chan context.Context
	block bool
}

func (p daemonWatchContextProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	p.seen <- ctx
	if p.block {
		<-ctx.Done()
		return parser.ParseOutcome{}, ctx.Err()
	}
	return p.Provider.Parse(ctx, req)
}

func TestDaemonWatchBatchPreservesCallbackContext(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown_%t", shutdown), func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.MkdirAll(project, 0o700))
			path := filepath.Join(project, "session.jsonl")
			content := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "hello").String()
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
			require.True(t, ok)
			seen := make(chan context.Context, 1)
			cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
			archive := dbtest.OpenTestDB(t)
			engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "local", ProviderFactories: []parser.ProviderFactory{daemonWatchContextFactory{ProviderFactory: factory, seen: seen, block: shutdown}}})
			t.Cleanup(engine.Close)
			daemonCtx, cancelDaemon := context.WithCancel(t.Context())
			t.Cleanup(cancelDaemon)
			d := newDaemonIngestionDeferred(daemonCtx, cfg, engine, archive, server.NewIdleTracker(time.Minute, func() {}), nil)
			callbackCtx := context.WithValue(t.Context(), daemonWatchContextKey{}, "watcher")
			done := make(chan error, 1)
			go func() { done <- d.syncWatchBatch(callbackCtx, agentsync.WatchBatch{Paths: []string{path}}) }()
			parsedCtx := receiveArchiveTest(t, seen)
			require.Equal(t, "watcher", parsedCtx.Value(daemonWatchContextKey{}))
			if shutdown {
				cancelDaemon()
			}
			err := receiveArchiveTest(t, done)
			if shutdown {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestStartFileWatcherEnablesEngineLiveHandoffs(t *testing.T) {
	projects := filepath.Join(t.TempDir(), "projects")
	project := filepath.Join(projects, "project-a")
	require.NoError(t, os.MkdirAll(project, 0o700))
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {projects}}}
	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "local"})
	t.Cleanup(engine.Close)
	calls := make(chan agentsync.WatchBatch, 16)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	var count atomic.Int32
	watcher := startFileWatcher(cfg, 0, engine, func(_ context.Context, batch agentsync.WatchBatch) error {
		calls <- batch
		if count.Add(1) == 1 {
			<-release
		}
		return nil
	}, agentsync.WatcherOptions{})
	t.Cleanup(watcher.stop)
	t.Cleanup(releaseOnce)
	require.Empty(t, watcher.unwatchedDirs)
	watcher.openDispatch()
	first := filepath.Join(project, "first.jsonl")
	require.NoError(t, os.WriteFile(first, nil, 0o600))
	require.Contains(t, receiveArchiveTest(t, calls).Paths, first)
	second := filepath.Join(project, "second.jsonl")
	require.NoError(t, os.WriteFile(second, nil, 0o600))
	deadline := time.After(10 * time.Second)
	for {
		select {
		case batch := <-calls:
			if slices.Contains(batch.Paths, second) {
				releaseOnce()
				return
			}
		case <-deadline:
			require.FailNow(t, "second change did not reach the engine watcher while the first callback was blocked")
		}
	}
}

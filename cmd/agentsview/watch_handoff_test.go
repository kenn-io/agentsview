package main

import (
	"context"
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
	agentsync "go.kenn.io/agentsview/internal/sync"
)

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
	require.NoError(t, os.WriteFile(first, []byte("first\n"), 0o600))
	require.Contains(t, receiveArchiveTest(t, calls).Paths, first)
	second := filepath.Join(project, "second.jsonl")
	require.NoError(t, os.WriteFile(second, []byte("second\n"), 0o600))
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

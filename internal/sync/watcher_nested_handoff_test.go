package sync

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSyncWatchBatchYieldsDuringNestedPass(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	names := []string{"primary1", "primary2", "primary3", "secondary1", "secondary2", "secondary3", "live"}
	for _, name := range names {
		writeGroupedClaudeFixture(t, root, name)
	}
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	primary, secondary, later := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releasePrimary := sync.OnceFunc(func() { close(primary) })
	releaseSecondary := sync.OnceFunc(func() { close(secondary) })
	releaseLater := sync.OnceFunc(func() { close(later) })
	started := make(chan string, 12)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{hookedProviderFactory{ProviderFactory: factory, parse: func(ctx context.Context, req parser.ParseRequest) {
		name := strings.TrimSuffix(filepath.Base(req.Source.DisplayPath), ".jsonl")
		var release <-chan struct{}
		switch name {
		case "primary1", "primary2":
			release = primary
		case "secondary1", "secondary2":
			release = secondary
		case "primary3", "secondary3":
			release = later
		}
		if release != nil {
			started <- name
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}}}})
	engine.workerCountOverride = 2
	t.Cleanup(engine.Close)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseSecondary)
	t.Cleanup(releasePrimary)
	send := func(names ...string) <-chan error {
		done := make(chan error, 1)
		paths := make([]string, 0, len(names))
		for _, name := range names {
			paths = append(paths, filepath.Join(root, "project", name+".jsonl"))
		}
		go func() {
			_, err := engine.SyncWatchBatchThenRun(t.Context(), WatchBatch{Paths: paths}, nil, nil)
			done <- err
		}()
		return done
	}
	primaryDone := send("primary1", "primary2", "primary3")
	for range 2 {
		require.Contains(t, requireReceiveWithin(t, started, 10*time.Second), "primary")
	}
	secondaryDone := send("secondary1", "secondary2", "secondary3")
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releasePrimary()
	for range 2 {
		require.Contains(t, requireReceiveWithin(t, started, 10*time.Second), "secondary")
	}
	liveDone := send("live")
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releaseSecondary()
	require.NoError(t, requireReceiveWithin(t, liveDone, 10*time.Second))
	session, err := archive.GetSession(t.Context(), "live")
	require.NoError(t, err)
	require.NotNil(t, session)
	releaseLater()
	require.NoError(t, requireReceiveWithin(t, primaryDone, 10*time.Second))
	require.NoError(t, requireReceiveWithin(t, secondaryDone, 10*time.Second))
}

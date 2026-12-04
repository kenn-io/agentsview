package sync

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestWatcherDispatchesDuringNestedPass(t *testing.T) {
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
	backend := newFakeWatchBackend()
	w, err := newLiveWatcherWithBackend(0, 0, func(ctx context.Context, batch WatchBatch) error {
		_, err := engine.SyncWatchBatchThenRun(ctx, batch, nil, nil)
		return err
	}, backend, 32, 4096)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)
	t.Cleanup(releaseLater)
	t.Cleanup(releaseSecondary)
	t.Cleanup(releasePrimary)
	send := func(names ...string) {
		for _, name := range names {
			w.eventSink.Add(backendEvent{Path: filepath.Join(root, "project", name+".jsonl"), Op: backendOpWrite})
		}
		w.eventSink.signal()
	}
	send("primary1", "primary2", "primary3")
	for range 2 {
		require.Contains(t, requireReceiveWithin(t, started, 10*time.Second), "primary")
	}
	send("secondary1", "secondary2", "secondary3")
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releasePrimary()
	for range 2 {
		require.Contains(t, requireReceiveWithin(t, started, 10*time.Second), "secondary")
	}
	send("live")
	require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	releaseSecondary()
	require.Eventually(t, func() bool {
		session, err := archive.GetSession(t.Context(), "live")
		return err == nil && session != nil
	}, 10*time.Second, time.Millisecond)
	releaseLater()
	require.NoError(t, w.FlushPending(t.Context()))
}

func TestWatcherFlushWaitsForAllLiveCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		started := make(chan string, 3)
		releases := map[string]chan struct{}{"/one": make(chan struct{}), "/two": make(chan struct{}), "/three": make(chan struct{})}
		unblock := make(map[string]func(), len(releases))
		for path, ch := range releases {
			unblock[path] = sync.OnceFunc(func() { close(ch) })
		}
		w, err := newLiveWatcherWithBackend(0, 0, func(_ context.Context, batch WatchBatch) error {
			path := batch.Paths[0]
			started <- path
			<-releases[path]
			return nil
		}, backend, 32, 4096)
		require.NoError(t, err)
		w.Start()
		defer w.Stop()
		defer func() {
			for _, release := range unblock {
				release()
			}
		}()
		for _, path := range []string{"/one", "/two", "/three"} {
			backend.sendEvent(t, path)
			require.Equal(t, path, requireReceiveWithin(t, started, time.Second))
		}
		flushed := make(chan error, 1)
		go func() { flushed <- w.FlushPending(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-flushed:
			require.FailNow(t, "flush returned before callbacks completed", err)
		default:
		}
		unblock["/one"]()
		unblock["/two"]()
		synctest.Wait()
		select {
		case err := <-flushed:
			require.FailNow(t, "flush returned while the last callback was active", err)
		default:
		}
		unblock["/three"]()
		require.NoError(t, requireReceiveWithin(t, flushed, time.Second))
	})
}

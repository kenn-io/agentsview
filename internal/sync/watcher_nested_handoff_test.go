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
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

type nestedParkFactory struct {
	parser.ProviderFactory
	started                                        chan string
	releasePrimary, releaseSecondary, releaseLater <-chan struct{}
	archive                                        *db.DB
	outOfOrder                                     chan string
}

func (f nestedParkFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return nestedParkProvider{Provider: f.ProviderFactory.NewProvider(cfg), nestedParkFactory: f}
}

type nestedParkProvider struct {
	parser.Provider
	nestedParkFactory
}

func (p nestedParkProvider) DiscoverEach(ctx context.Context, visit func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, visit)
}
func (p nestedParkProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	name := strings.TrimSuffix(filepath.Base(req.Source.DisplayPath), ".jsonl")
	var release <-chan struct{}
	switch name {
	case "primary1", "primary2":
		release = p.releasePrimary
	case "secondary1", "secondary2":
		release = p.releaseSecondary
	case "primary3", "primary4", "secondary3", "secondary4":
		release = p.releaseLater
	}
	if release != nil {
		if strings.HasPrefix(name, "secondary") && (name == "secondary3" || name == "secondary4") {
			session, err := p.archive.GetSession(ctx, "live")
			if err == nil && session == nil {
				p.outOfOrder <- name
			}
		}
		p.started <- name
		select {
		case <-release:
		case <-ctx.Done():
			return parser.ParseOutcome{}, ctx.Err()
		}
	}
	return p.Provider.Parse(ctx, req)
}
func TestWatcherDispatchesDuringNestedPass(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	names := []string{"primary1", "primary2", "primary3", "primary4", "secondary1", "secondary2", "secondary3", "secondary4", "live"}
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
	outOfOrder := make(chan string, 4)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{nestedParkFactory{factory, started, primary, secondary, later, archive, outOfOrder}}})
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
	send("primary1", "primary2", "primary3", "primary4")
	for range 2 {
		require.Contains(t, requireReceiveWithin(t, started, 10*time.Second), "primary")
	}
	send("secondary1", "secondary2", "secondary3", "secondary4")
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
	select {
	case name := <-outOfOrder:
		require.Fail(t, "unread file started before the new watched change was saved", name)
	default:
	}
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

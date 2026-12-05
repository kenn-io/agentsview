package sync

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// With a primary callback and two nested callbacks reading multi-file batches,
// a further watched change must be saved before any unrelated read starts.
func TestWatcherFourthChangeCutsInAtCap(t *testing.T) {
	archive := openTestDB(t)
	root := t.TempDir()
	groups := map[string][]string{
		"p": {"p1", "p2", "p3", "p4"},
		"s": {"s1", "s2", "s3", "s4"},
		"l": {"l1", "l2", "l3", "l4"},
	}
	for _, names := range groups {
		for _, name := range names {
			writeGroupedClaudeFixture(t, root, name)
		}
	}
	writeGroupedClaudeFixture(t, root, "fourth")
	factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
	require.True(t, ok)
	gates := map[string]chan struct{}{"p": make(chan struct{}), "s": make(chan struct{}), "l": make(chan struct{}), "later": make(chan struct{})}
	releases := map[string]func(){}
	for name, gate := range gates {
		releases[name] = sync.OnceFunc(func() { close(gate) })
		t.Cleanup(releases[name])
	}
	started := make(chan string, 16)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{hookedProviderFactory{ProviderFactory: factory, parse: func(ctx context.Context, req parser.ParseRequest) {
		name := strings.TrimSuffix(filepath.Base(req.Source.DisplayPath), ".jsonl")
		if name == "fourth" {
			return
		}
		gate := gates["later"]
		if name[1] == '1' || name[1] == '2' {
			gate = gates[name[:1]]
		}
		started <- name
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}}}})
	engine.workerCountOverride = 2
	t.Cleanup(engine.Close)
	backend := newFakeWatchBackend()
	var active atomic.Int32
	w, err := newLiveWatcherWithBackend(20*time.Millisecond, 0, func(ctx context.Context, batch WatchBatch) error {
		active.Add(1)
		defer active.Add(-1)
		_, err := engine.SyncWatchBatchThenRun(ctx, batch, nil, nil)
		return err
	}, backend, 64, 1<<16)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)
	send := func(group string) {
		for _, name := range groups[group] {
			backend.sendEvent(t, filepath.Join(root, "project", name+".jsonl"))
		}
	}
	expectStarts := func(group string) {
		for range 2 {
			require.Equal(t, group, requireReceiveWithin(t, started, 10*time.Second)[:1])
		}
	}
	waitQueued := func() {
		require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
	}
	send("p")
	expectStarts("p")
	send("s")
	waitQueued()
	releases["p"]()
	expectStarts("s")
	send("l")
	waitQueued()
	releases["s"]()
	expectStarts("l")
	backend.sendEvent(t, filepath.Join(root, "project", "fourth.jsonl"))
	time.Sleep(200 * time.Millisecond)
	releases["l"]()
	require.Eventually(t, func() bool {
		session, err := archive.GetSession(t.Context(), "fourth")
		return err == nil && session != nil
	}, 3*time.Second, 5*time.Millisecond, "fourth change stayed unsaved while unrelated reads started")
	releases["later"]()
	require.Eventually(t, func() bool { return active.Load() == 0 }, 10*time.Second, time.Millisecond)
}

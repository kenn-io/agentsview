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
		"p": {"p1", "p2", "p3"},
		"s": {"s1", "s2", "s3"},
		"l": {"l1", "l2", "l3"},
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
	order := make(chan string, 2)
	var liveGate atomic.Pointer[passGate]
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ProviderFactories: []parser.ProviderFactory{hookedProviderFactory{ProviderFactory: factory, parse: func(ctx context.Context, req parser.ParseRequest) {
		name := strings.TrimSuffix(filepath.Base(req.Source.DisplayPath), ".jsonl")
		if name == "fourth" {
			return
		}
		if strings.HasPrefix(name, "l") {
			liveGate.Store(passGateFrom(ctx))
		}
		gate := gates["later"]
		if name[1] == '1' || name[1] == '2' {
			gate = gates[name[:1]]
		}
		started <- name
		if name == "l3" {
			order <- name
		}
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}}}})
	engine.writeBatchOverride = func(batch []pendingWrite, mode syncWriteMode, force bool) (int, int, int, int) {
		a, b, c, d := engine.writeBatch(batch, mode, force)
		for _, write := range batch {
			if write.sess.ID == "fourth" {
				order <- "fourth"
			}
		}
		return a, b, c, d
	}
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
	require.Eventually(t, func() bool {
		gate := liveGate.Load()
		if gate == nil {
			return false
		}
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.paused
	}, 10*time.Second, time.Millisecond)
	releases["l"]()
	assertion := requireReceiveWithin(t, order, 10*time.Second)
	require.Equal(t, "fourth", assertion, "unrelated read started before fourth was saved")
	session, err := archive.GetSession(t.Context(), "fourth")
	require.NoError(t, err)
	require.NotNil(t, session)
	releases["later"]()
	require.Eventually(t, func() bool { return active.Load() == 0 }, 10*time.Second, time.Millisecond)
}

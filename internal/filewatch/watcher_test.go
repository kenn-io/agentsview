package filewatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/kit/stacktest"
)

const watcherTestTimeout = 5 * time.Second

type watcherCall struct {
	paths []string
	at    time.Time
}

type recordingLifecycleGate struct {
	acknowledged chan uint64
}

func (g *recordingLifecycleGate) acknowledgeLifecycle(generation uint64) {
	g.acknowledged <- generation
}

func TestWatcherAcknowledgesLifecycleOnDeferOnlyWatchBatch(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	gate := &recordingLifecycleGate{acknowledged: make(chan uint64, 1)}
	calls := make(chan WatchBatch, 2)
	var attempts atomic.Int32
	const deferredPath = "/tmp/codex-orphan-fork.jsonl"

	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if attempts.Add(1) == 1 {
				return &BatchError{
					Cause:     errors.New("source deferred"),
					Retry:     WatchBatch{Paths: []string{deferredPath}},
					DeferOnly: true,
				}
			}
			return nil
		},
		backend, 16, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	w.eventSink.RetainAuthoritative(backendLifecycleToken{gate: gate, generation: 7}, 0)

	first := receiveWatchBatch(t, calls)
	assert.True(t, first.FullSync)
	select {
	case gen := <-gate.acknowledged:
		assert.Equal(t, uint64(7), gen)
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for defer-only lifecycle acknowledgement")
	}
	second := receiveWatchBatch(t, calls)
	assert.Equal(t, []string{deferredPath}, second.Paths)
	assert.Empty(t, second.lifecycleTokens, "acknowledged lifecycle token must not stay on path retry")
}

func TestWatcherAcknowledgesLifecycleOnlyAfterSuccessfulReconciliation(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	gate := &recordingLifecycleGate{acknowledged: make(chan uint64, 1)}
	calls := make(chan WatchBatch, 2)
	releaseSuccess := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseSuccess) })
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if attempts.Add(1) == 1 {
				return errors.New("reconciliation unavailable")
			}
			<-releaseSuccess
			return nil
		},
		backend, 16, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)
	// Cleanups run last-in first-out: release the callback before Stop waits
	// for it, so a failed assertion ends the test instead of hanging it.
	t.Cleanup(release)

	backend.sendBackendEvent(t, BackendEvent{
		Path: "/sync", Root: "/sync", Op: BackendOpReconcileRootChange,
		Lifecycle: backendLifecycleToken{gate: gate, generation: 7},
	})
	first := testutil.RequireReceiveWithin(t, calls, time.Second)
	assert.Equal(t, []string{"/sync"}, first.ReconcileRoots)
	select {
	case generation := <-gate.acknowledged:
		require.Fail(t, "failed reconciliation acknowledged lifecycle", generation)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the failed reconciliation must not acknowledge the lifecycle
	}
	second := testutil.RequireReceiveWithin(t, calls, time.Second)
	assert.Equal(t, []string{"/sync"}, second.ReconcileRoots)
	release()
	assert.Equal(t, uint64(7), testutil.RequireReceiveWithin(t, gate.acknowledged, time.Second))
}

func TestWatcherLifecycleCollectsBeforeDispatchOpens(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 1)
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 2, 1_000,
	)
	require.NoError(t, err)
	w.StartCollecting()
	t.Cleanup(w.Stop)

	backend.sendEvent(t, "/sessions/one.jsonl")
	backend.sendEvent(t, "/sessions/two.jsonl")
	backend.sendEvent(t, "/sessions/overflow.jsonl")
	assert.Never(t, func() bool {
		select {
		case <-calls:
			return true
		default:
			return false
		}
	}, 50*time.Millisecond, 5*time.Millisecond,
		"collecting must not invoke the callback")

	w.OpenDispatch()
	batch := testutil.RequireReceiveWithin(t, calls, time.Second)
	assert.True(t, batch.FullSync,
		"bounded startup accumulation must retain an authoritative marker")
}

// TestWatcherQueueRetryBatchDispatchesQueuedRoots pins the startup-gap retry
// handoff: a batch queued during collecting mode dispatches once OpenDispatch
// fires, carrying its reconcile roots into the normal callback (and thus
// retry) machinery, and a full-sync batch queues the authoritative marker.
func TestWatcherQueueRetryBatchDispatchesQueuedRoots(t *testing.T) {
	t.Parallel()
	// The backend and callback are in-memory: settle the handoff instead of
	// making its correctness depend on the host scheduling it within a second.
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 1)
		w, err := newWatcherWithBackend(
			0, 0,
			func(_ context.Context, batch WatchBatch) error {
				calls <- batch
				return nil
			},
			backend, 8, 1_000,
		)
		require.NoError(t, err)
		w.StartCollecting()
		defer w.Stop()

		w.QueueRetryBatch(WatchBatch{ReconcileRoots: []string{"/gap-root"}})
		synctest.Wait()
		require.Empty(t, calls, "collecting must not invoke the callback")

		w.OpenDispatch()
		synctest.Wait()
		require.Len(t, calls, 1, "opening dispatch must deliver the queued roots")
		batch := <-calls
		assert.Equal(t, []string{"/gap-root"}, batch.ReconcileRoots)
		assert.False(t, batch.FullSync)
		assert.False(t, batch.LostEvents)

		w.QueueRetryBatch(WatchBatch{FullSync: true})
		synctest.Wait()
		require.Len(t, calls, 1, "a queued full sync must dispatch without another event")
		batch = <-calls
		assert.True(t, batch.FullSync)
		assert.False(t, batch.LostEvents,
			"a queued ordinary full sync must not clear freshness caches like a "+
				"watcher-overflow full sync")
	})
}

func TestWatcherLifecycleDispatchingDeliversNewEvents(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 1)
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.StartCollecting()
	w.OpenDispatch()
	t.Cleanup(w.Stop)

	backend.sendEvent(t, "/sessions/live.jsonl")
	batch := testutil.RequireReceiveWithin(t, calls, time.Second)
	assert.Equal(t, []string{"/sessions/live.jsonl"}, batch.Paths)
}

func TestWatcherLifecycleStoppedRejectsCollectionAndDispatch(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 1)
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Stop()

	w.StartCollecting()
	w.OpenDispatch()
	assert.Zero(t, backend.startCalls.Load())
	select {
	case batch := <-calls:
		require.Fail(t, "stopped watcher dispatched a batch", "%+v", batch)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; a stopped watcher must never dispatch
	}
}

type fakeWatchBackend struct {
	events           chan BackendEvent
	errors           chan error
	started          chan struct{}
	stopped          chan struct{}
	startErr         error
	recursiveRoots   []string
	recursiveBudgets []int
	shallowRoots     []string
	includeSubtree   func(root, path string) bool

	startOnce  sync.Once
	stopOnce   sync.Once
	startCalls atomic.Int32
	stopCalls  atomic.Int32
}

func newFakeWatchBackend() *fakeWatchBackend {
	return &fakeWatchBackend{
		events:  make(chan BackendEvent),
		errors:  make(chan error),
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

func (b *fakeWatchBackend) Events() <-chan BackendEvent { return b.events }
func (b *fakeWatchBackend) Errors() <-chan error        { return b.errors }
func (b *fakeWatchBackend) AddRecursive(root string, budget int) RecursiveWatchResult {
	b.recursiveRoots = append(b.recursiveRoots, root)
	b.recursiveBudgets = append(b.recursiveBudgets, budget)
	return RecursiveWatchResult{Watched: 1}
}

func (b *fakeWatchBackend) AddShallow(root string) error {
	b.shallowRoots = append(b.shallowRoots, root)
	return nil
}
func (b *fakeWatchBackend) Remove(string) error { return nil }
func (b *fakeWatchBackend) Start() error {
	b.startCalls.Add(1)
	b.startOnce.Do(func() { close(b.started) })
	return b.startErr
}

func (b *fakeWatchBackend) Stop() {
	b.stopCalls.Add(1)
	b.stopOnce.Do(func() { close(b.stopped) })
}
func (b *fakeWatchBackend) Name() string { return "fake" }

func (b *fakeWatchBackend) includeCreatedSubtreePath(
	root, path string, _ bool,
) bool {
	return b.includeSubtree == nil || b.includeSubtree(root, path)
}

func (b *fakeWatchBackend) shouldEnumerateCreatedSubtree(_, _ string) bool {
	return true
}

func TestWatcherRegisterRootsPreservesCompleteLogicalPlanBeforeStart(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	w, err := newWatcherWithBackend(
		0, 0, func(context.Context, WatchBatch) error { return nil },
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	results := w.RegisterRoots([]WatchRoot{
		{
			Path: "/shared", Recursive: true, Exists: true,
			Scopes: []WatchScope{
				{Agent: "codex", SyncDir: "/sessions"},
				{Agent: "claude", SyncDir: "/projects"},
			},
		},
		{
			Path: "/missing", Recursive: true, Exists: false,
			Scopes: []WatchScope{{Agent: "devin", SyncDir: "/state"}},
		},
		{
			Path: "/shallow", Recursive: false, Exists: true,
			Scopes: []WatchScope{{Agent: "gemini", SyncDir: "/metadata"}},
		},
	}, 7)

	assert.Zero(t, backend.startCalls.Load(), "roots must register before backend start")
	assert.Equal(t, []string{"/shared"}, backend.recursiveRoots)
	assert.Equal(t, []int{7}, backend.recursiveBudgets)
	assert.Equal(t, []string{"/shallow"}, backend.shallowRoots)
	assert.Equal(t, []string{"claude", "codex"}, w.agentsForRoot("/shared"))
	assert.Equal(t, []string{"devin"}, w.agentsForRoot("/missing"),
		"missing logical roots must retain rename ownership")
	require.Len(t, results, 3)
	assert.Equal(t, 1, results[0].Watched)
	assert.Zero(t, results[1].Watched, "missing root must not activate current backend")
	assert.Equal(t, 1, results[2].Watched)
}

func (b *fakeWatchBackend) sendEvent(t *testing.T, path string) {
	t.Helper()
	b.sendBackendEvent(t, BackendEvent{Path: path, Op: BackendOpWrite})
}

func (b *fakeWatchBackend) sendBackendEvent(t *testing.T, event BackendEvent) {
	t.Helper()
	select {
	case b.events <- event:
	case <-time.After(watcherTestTimeout):
		stacktest.Dump(t)
		require.FailNowf(t, "test failed", "scheduler did not drain backend event for %q", event.Path)
	}
}

func (b *fakeWatchBackend) sendError(t *testing.T, err error) {
	t.Helper()
	select {
	case b.errors <- err:
	case <-time.After(watcherTestTimeout):
		stacktest.Dump(t)
		require.FailNowf(t, "test failed", "scheduler did not drain backend error %q", err)
	}
}

func newLiveWatcherWithBackend(batchDelay, minInterval time.Duration, onChange WatchCallback, backend Backend, maxEntries, maxPathBytes int) (*Watcher, error) {
	return NewWatcherWithBackendOptions(batchDelay, minInterval, onChange, backend, maxEntries, maxPathBytes, WatcherOptions{LivePathHandoffs: true})
}

func startFakeWatcherWithLimits(
	t *testing.T,
	backend *fakeWatchBackend,
	onChange func(WatchBatch),
	maxEntries, maxPathBytes int,
) *Watcher {
	t.Helper()
	w, err := newWatcherWithBackend(
		0,
		0,
		func(_ context.Context, batch WatchBatch) error {
			onChange(batch)
			return nil
		},
		backend,
		maxEntries,
		maxPathBytes,
	)
	require.NoError(t, err, "newWatcherWithBackend")
	w.Start()
	select {
	case <-backend.started:
	case <-time.After(watcherTestTimeout):
		stacktest.Dump(t)
		require.FailNow(t, "watch backend did not start")
	}
	return w
}

func startTestWatcherWithIntervalsNoCleanup(
	t *testing.T, onChange func([]string), batchDelay, minInterval time.Duration,
) (*Watcher, string) {
	t.Helper()
	dir := t.TempDir()
	w, err := NewWatcherWithInterval(
		batchDelay,
		minInterval,
		func(batch WatchBatch) { onChange(batch.Paths) },
		nil,
	)
	require.NoError(t, err, "NewWatcherWithInterval")
	_, _, err = w.WatchRecursive(dir)
	require.NoError(t, err, "WatchRecursive")
	w.Start()
	return w, dir
}

func startTestWatcherWithIntervals(
	t *testing.T, onChange func([]string), batchDelay, minInterval time.Duration,
) (*Watcher, string) {
	t.Helper()
	w, dir := startTestWatcherWithIntervalsNoCleanup(
		t, onChange, batchDelay, minInterval,
	)
	t.Cleanup(w.Stop)
	return w, dir
}

// startTestWatcherNoCleanup sets up a watcher without registering
// t.Cleanup(w.Stop), for tests that explicitly exercise Stop().
func startTestWatcherNoCleanup(
	t *testing.T, onChange func([]string), delay time.Duration,
) (*Watcher, string) {
	t.Helper()
	dir := t.TempDir()
	w, err := NewWatcher(
		delay,
		func(batch WatchBatch) { onChange(batch.Paths) },
		nil,
	)
	require.NoError(t, err, "NewWatcher")
	_, _, err = w.WatchRecursive(dir)
	require.NoError(t, err, "WatchRecursive")
	w.Start()
	return w, dir
}

func waitForPath(t *testing.T, calls <-chan []string, path string) {
	t.Helper()
	deadline := time.NewTimer(watcherTestTimeout)
	defer deadline.Stop()
	for {
		select {
		case paths := <-calls:
			if slices.Contains(paths, path) {
				return
			}
		case <-deadline.C:
			stacktest.Dump(t)
			require.FailNowf(t, "test failed", "timed out waiting for watcher path %q", path)
		}
	}
}

func assertPathNotEmitted(
	t *testing.T, calls <-chan []string, path string, duration time.Duration,
) {
	t.Helper()
	deadline := time.NewTimer(duration)
	defer deadline.Stop()
	for {
		select {
		case paths := <-calls:
			if !assert.NotContains(t, paths, path) {
				return
			}
		case <-deadline.C:
			return
		}
	}
}

func receiveWatchBatch(t *testing.T, calls <-chan WatchBatch) WatchBatch {
	t.Helper()
	select {
	case batch := <-calls:
		return batch
	case <-time.After(watcherTestTimeout):
		stacktest.Dump(t)
		require.FailNow(t, "timed out waiting for watcher callback")
		return WatchBatch{}
	}
}

func updateMax(maximum *atomic.Int32, value int32) {
	for {
		previous := maximum.Load()
		if value <= previous || maximum.CompareAndSwap(previous, value) {
			return
		}
	}
}

// startTestWatcher encapsulates watcher setup and lifecycle.
func startTestWatcher(
	t *testing.T, onChange func([]string),
) (*Watcher, string) {
	t.Helper()
	w, dir := startTestWatcherNoCleanup(t, onChange, 50*time.Millisecond)
	t.Cleanup(func() { w.Stop() })
	return w, dir
}

func TestPendingWatchBatchOverflowsByEntryCount(t *testing.T) {
	t.Parallel()
	pending := newPendingWatchBatch(2, 1_000)

	pending.Add("/sessions/a.jsonl")
	pending.Add("/sessions/b.jsonl")
	pending.Add("/sessions/c.jsonl")

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.True(t, batch.FullSync)
	assert.Empty(t, batch.Paths)
}

func TestWatchBatchAccumulatorMergesAndSortsPublicWork(t *testing.T) {
	t.Parallel()
	accumulator := NewWatchBatchAccumulator(nil)
	rename := WatchRename{
		Path: "/sessions/c.jsonl", Root: "/sessions", Agent: "codex", ItemType: ItemIsFile,
	}
	accumulator.Add(WatchBatch{
		Paths:          []string{"/sessions/b.jsonl", "/sessions/a.jsonl"},
		Renames:        []WatchRename{rename},
		ReconcileRoots: []string{"/sessions", "/other"},
		LostEvents:     true,
	})
	accumulator.Add(WatchBatch{
		Paths:          []string{"/sessions/a.jsonl"},
		Renames:        []WatchRename{rename},
		ReconcileRoots: []string{"/other"},
	})

	batch, ok := accumulator.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{
		Paths:           []string{"/sessions/a.jsonl", "/sessions/b.jsonl"},
		Renames:         []WatchRename{rename},
		ReconcileRoots:  []string{"/other", "/sessions"},
		LostEvents:      true,
		lifecycleTokens: nil,
	}, batch)
	assert.True(t, accumulator.Empty())
}

func TestWatchBatchAccumulatorReportsEntryAndBytePromotion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		add         func(*WatchBatchAccumulator)
		wantReason  WatchBatchPromotionReason
		wantReasons WatchSyncReasons
	}{
		{
			name: "entry limit",
			add: func(accumulator *WatchBatchAccumulator) {
				paths := make([]string, DefaultMaxEntries+1)
				for i := range paths {
					paths[i] = fmt.Sprintf("/sessions/%05d", i)
				}
				accumulator.Add(WatchBatch{Paths: paths})
			},
			wantReason:  WatchBatchPromotionEntryLimit,
			wantReasons: watchReasonPendingEntries,
		},
		{
			name: "byte limit",
			add: func(accumulator *WatchBatchAccumulator) {
				accumulator.Add(WatchBatch{Paths: []string{
					"/sessions/" + strings.Repeat("a", DefaultMaxPathBytes),
				}})
			},
			wantReason:  WatchBatchPromotionByteLimit,
			wantReasons: watchReasonPendingBytes,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var reasons []WatchBatchPromotionReason
			accumulator := NewWatchBatchAccumulator(func(reason WatchBatchPromotionReason) {
				reasons = append(reasons, reason)
			})

			tt.add(accumulator)
			accumulator.Add(WatchBatch{
				Paths:          []string{"/sessions/after-overflow"},
				ReconcileRoots: []string{"/sessions"},
			})

			batch, ok := accumulator.Take()
			require.True(t, ok)
			assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: tt.wantReasons}, batch)
			assert.Equal(t, []WatchBatchPromotionReason{tt.wantReason}, reasons)
			assert.True(t, accumulator.Empty(),
				"full sync must supersede later fine-grained work in the same accumulation window")
		})
	}
}

func TestPendingWatchBatchOverflowsByPathBytes(t *testing.T) {
	t.Parallel()
	pending := newPendingWatchBatch(10, len("/sessions/a.jsonl"))

	pending.Add("/sessions/a.jsonl")
	pending.Add("/sessions/b.jsonl")

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.True(t, batch.FullSync)
	assert.Empty(t, batch.Paths)
}

func TestPendingWatchBatchCountsDuplicateOnce(t *testing.T) {
	t.Parallel()
	path := "/sessions/a.jsonl"
	pending := newPendingWatchBatch(1, len(path))

	pending.Add(path)
	pending.Add(path)

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.False(t, batch.FullSync)
	assert.Equal(t, []string{path}, batch.Paths)
}

func TestPendingWatchBatchTakeResetsBounds(t *testing.T) {
	t.Parallel()
	pending := newPendingWatchBatch(1, 1_000)
	pending.Add("/sessions/a.jsonl")

	first, ok := pending.Take()
	require.True(t, ok)
	assert.Equal(t, []string{"/sessions/a.jsonl"}, first.Paths)
	_, ok = pending.Take()
	assert.False(t, ok, "taking an empty accumulator must not dispatch")

	pending.Add("/sessions/b.jsonl")
	second, ok := pending.Take()
	require.True(t, ok)
	assert.False(t, second.FullSync)
	assert.Equal(t, []string{"/sessions/b.jsonl"}, second.Paths)
}

func TestPendingWatchBatchBoundsAllRetainedMetadata(t *testing.T) {
	t.Parallel()
	path := "/sessions/a.jsonl"
	root := "/sessions"
	pending := newPendingWatchBatch(3, 10_000)

	pending.Add(path)
	pending.AddRename(WatchRename{
		Path:     "/sessions/b.jsonl",
		Root:     root,
		ItemType: ItemIsFile,
	})
	pending.AddReconcileRoot("/other")

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonPendingEntries}, batch,
		"overflow must discard every retained string")
}

func TestPendingWatchBatchBoundsMixedMetadataBytesIndependently(t *testing.T) {
	t.Parallel()
	path := "/sessions/a.jsonl"
	renamePath := "/sessions/b.jsonl"
	root := "/sessions"
	otherRoot := "/other"
	agent := "codex"
	pending := newPendingWatchBatch(
		10, len(path)+len(renamePath)+len(root)+len(agent)+len(otherRoot)-1,
	)

	pending.Add(path)
	pending.AddRename(WatchRename{
		Path: renamePath, Root: root, Agent: agent, ItemType: ItemIsFile,
	})
	pending.AddReconcileRoot(otherRoot)

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonPendingBytes}, batch,
		"byte overflow must discard every retained string")
}

func TestPendingWatchBatchDeduplicatesRenameAndRootMetadata(t *testing.T) {
	t.Parallel()
	rename := WatchRename{
		Path:     "/sessions/a.jsonl",
		Root:     "/sessions",
		ItemType: ItemIsFile,
	}
	pending := newPendingWatchBatch(3, len(rename.Path)+len(rename.Root))

	pending.AddRename(rename)
	pending.AddRename(rename)
	pending.AddReconcileRoot(rename.Root)
	pending.AddReconcileRoot(rename.Root)

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.False(t, batch.FullSync)
	assert.Equal(t, []WatchRename{rename}, batch.Renames)
	assert.Equal(t, []string{rename.Root}, batch.ReconcileRoots)
}

func TestPendingWatchBatchMetadataByteOverflowClearsStrings(t *testing.T) {
	t.Parallel()
	rename := WatchRename{
		Path:     "/sessions/用户.jsonl",
		Root:     "/sessions",
		ItemType: ItemIsUnknown,
	}
	pending := newPendingWatchBatch(10, len(rename.Path)+len(rename.Root)-1)

	pending.AddRename(rename)

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonPendingBytes}, batch)
}

func TestPendingWatchBatchRootCountOverflowEmitsOnlyFullSync(t *testing.T) {
	t.Parallel()
	pending := newPendingWatchBatch(1, 1_000)

	pending.AddReconcileRoot("/sessions-a")
	pending.AddReconcileRoot("/sessions-b")

	batch, ok := pending.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonPendingEntries}, batch)
}

func TestWatchEventSinkCountsOnlyCapacityOverflowAsOverflow(t *testing.T) {
	t.Parallel()
	sink := NewEventSink(1, 1024)
	sink.Add(BackendEvent{Op: BackendOpFullSync})
	assert.Zero(t, sink.overflows.Load(), "authoritative reconciliation is not overflow")
	_, ok := sink.Take(nil)
	require.True(t, ok)

	sink.Add(BackendEvent{Path: "first", Op: BackendOpWrite})
	sink.Add(BackendEvent{Path: "second", Op: BackendOpWrite})
	assert.Equal(t, uint32(1), sink.overflows.Load())
}

func TestPendingWatchBatchFullSyncPreservesLifecycleMarkers(t *testing.T) {
	t.Parallel()
	gate := &recordingLifecycleGate{acknowledged: make(chan uint64, 1)}
	token := backendLifecycleToken{gate: gate, generation: 9}
	pending := newPendingWatchBatch(2, 1024)
	pending.AddBackendEvent(BackendEvent{
		Root: "/sync", Op: BackendOpReconcileRootChange, Lifecycle: token,
	})

	pending.AddFullSync()
	pending.AddFullSync()
	batch, ok := pending.Take()

	require.True(t, ok)
	assert.True(t, batch.FullSync)
	assert.Equal(t, []backendLifecycleToken{token}, batch.lifecycleTokens)
}

func TestPendingWatchBatchFullSyncRetainsLaterLifecycleMarkers(t *testing.T) {
	t.Parallel()
	gate := &recordingLifecycleGate{acknowledged: make(chan uint64, 1)}
	token := backendLifecycleToken{gate: gate, generation: 10}
	pending := newPendingWatchBatch(2, 1024)
	pending.AddFullSync()

	pending.AddBackendEvent(BackendEvent{
		Root: "/sync", Op: BackendOpReconcileRootChange, Lifecycle: token,
	})
	batch, ok := pending.Take()

	require.True(t, ok)
	assert.True(t, batch.FullSync)
	assert.Equal(t, []backendLifecycleToken{token}, batch.lifecycleTokens,
		"a lifecycle gate must remain acknowledgeable after full reconciliation")
}

func TestWatchEventSinkRetainsConcurrentAuthoritativeLifecycleMarkers(t *testing.T) {
	t.Parallel()
	firstGate := &recordingLifecycleGate{acknowledged: make(chan uint64, 1)}
	secondGate := &recordingLifecycleGate{acknowledged: make(chan uint64, 1)}
	first := backendLifecycleToken{gate: firstGate, generation: 11}
	second := backendLifecycleToken{gate: secondGate, generation: 12}
	sink := NewEventSink(2, 1024)

	sink.RetainAuthoritative(first, 0)
	sink.RetainAuthoritative(second, 0)
	batch, ok := sink.Take(nil)

	require.True(t, ok)
	assert.True(t, batch.FullSync)
	assert.ElementsMatch(t, []backendLifecycleToken{first, second}, batch.lifecycleTokens,
		"separate lifecycle gates must not overwrite one another")
}

func TestWatchEventSinkFullSyncRetryKeepsFreshPathsQueued(t *testing.T) {
	t.Parallel()
	sink := NewEventSink(8, 1024)
	sink.RetainRetry(WatchBatch{FullSync: true})
	sink.Add(BackendEvent{Path: "/outer/fresh.jsonl", Op: BackendOpWrite})

	batch, ok := sink.Take(nil)
	require.True(t, ok)
	assert.True(t, batch.FullSync)
	batch, ok = sink.Take(nil)
	require.True(t, ok, "a retried full sync must not discard fresh paths")
	assert.Equal(t, []string{"/outer/fresh.jsonl"}, batch.Paths)
}

func TestWatchEventSinkDispatchConsumesImmediateWake(t *testing.T) {
	t.Parallel()
	sink := NewEventSink(8, 1024)
	sink.RetainRetryImmediate(WatchBatch{Paths: []string{"/retry"}})

	batch, ok := sink.Take(nil)
	require.True(t, ok)
	assert.Equal(t, []string{"/retry"}, batch.Paths)
	assert.False(t, sink.immediatePending(),
		"a timer-dispatched batch must consume its own immediate marker")
}

func TestWatchEventSinkEmptyImmediateWakeDoesNotLeak(t *testing.T) {
	t.Parallel()
	sink := NewEventSink(8, 1024)
	sink.MarkImmediate()
	sink.Add(BackendEvent{Path: "/ordinary", Op: BackendOpWrite})
	assert.False(t, sink.immediatePending())

	sink.RetainRetry(WatchBatch{Paths: []string{"/retry"}})
	assert.False(t, sink.immediatePending(),
		"an empty immediate wake must not mark later retry work")
}

func TestNewWatcherWithCallbackForwardsMinInterval(t *testing.T) {
	t.Parallel()
	w, err := NewWatcherWithCallback(
		time.Second, time.Hour,
		func(context.Context, WatchBatch) error { return nil },
		nil, WatcherOptions{},
	)
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	assert.Equal(t, time.Hour, w.minInterval)
}

func TestWatcherSchedulerSustainedEventsProgress(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                                       string
		batchDelay, interval, eventEvery, duration time.Duration
		want                                       int
	}{
		{"continuous burst", 50 * time.Millisecond, 300 * time.Millisecond, 10 * time.Millisecond, 900 * time.Millisecond, 3},
		{"one minute", 500 * time.Millisecond, time.Minute, time.Second, 3 * time.Minute, 3},
		{"five seconds", 500 * time.Millisecond, 5 * time.Second, time.Second, 3 * time.Minute, 36},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				backend := newFakeWatchBackend()
				var calls []watcherCall
				w, err := newWatcherWithBackend(
					tt.batchDelay, tt.interval,
					func(_ context.Context, batch WatchBatch) error {
						calls = append(calls, watcherCall{paths: batch.Paths, at: time.Now()})
						return nil
					},
					backend, 8, 1_000,
				)
				require.NoError(t, err)
				w.Start()
				t.Cleanup(w.Stop)

				start := time.Now()
				for time.Since(start) < tt.duration {
					// Settle a due batch timer before delivering an event at the
					// same instant, so it belongs to the next batch.
					synctest.Wait()
					backend.sendEvent(t, "/sessions/active.jsonl")
					synctest.Wait()
					time.Sleep(tt.eventEvery)
				}
				synctest.Wait()

				require.Len(t, calls, tt.want, "sustained events must make bounded progress")
				for i, call := range calls {
					assert.Equal(t, []string{"/sessions/active.jsonl"}, call.paths)
					assert.Equal(t, tt.batchDelay+time.Duration(i)*tt.interval, call.at.Sub(start),
						"new events must not postpone dispatch or bypass the minimum interval")
				}
			})
		})
	}
}

func TestWatcherSustainedWritesProgress(t *testing.T) {
	t.Parallel()
	const (
		batchDelay  = 50 * time.Millisecond
		minInterval = 300 * time.Millisecond
		writeEvery  = 10 * time.Millisecond
	)
	calls := make(chan []string, 4)
	_, dir := startTestWatcherWithIntervals(
		t, func(paths []string) {
			calls <- paths
		}, batchDelay, minInterval,
	)
	path := filepath.Join(dir, "active.jsonl")

	require.NoError(t, os.WriteFile(path, []byte("initial"), 0o644))
	stopWrites := make(chan struct{})
	writesDone := make(chan struct{})
	writeErr := make(chan error, 1)
	go func() {
		defer close(writesDone)
		writeTicker := time.NewTicker(writeEvery)
		defer writeTicker.Stop()
		for {
			select {
			case <-stopWrites:
				return
			case <-writeTicker.C:
				if err := os.WriteFile(path, []byte("update"), 0o644); err != nil {
					writeErr <- err
					return
				}
			}
		}
	}()
	var stopWriterOnce sync.Once
	stopWriter := func() {
		stopWriterOnce.Do(func() {
			close(stopWrites)
			<-writesDone
		})
	}
	t.Cleanup(stopWriter)

	receiveCall := func() []string {
		t.Helper()
		select {
		case call := <-calls:
			return call
		case err := <-writeErr:
			require.NoError(t, err)
			return nil
		case <-time.After(watcherTestTimeout):
			require.FailNow(t, "continuous writes starved the watcher callback")
			return nil
		}
	}

	first := receiveCall()
	second := receiveCall()
	stopWriter()
	select {
	case err := <-writeErr:
		require.NoError(t, err)
	default:
	}

	assert.Contains(t, first, path)
	assert.Contains(t, second, path)
}

func TestWatcherSchedulerContinuesIntakeWithOnePendingAccumulator(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCallback := func() { releaseOnce.Do(func() { close(release) }) }
	calls := make(chan WatchBatch, 4)
	var callCount atomic.Int32
	var concurrent atomic.Int32
	var maxConcurrent atomic.Int32

	backend := newFakeWatchBackend()
	w := startFakeWatcherWithLimits(t, backend, func(batch WatchBatch) {
		current := concurrent.Add(1)
		updateMax(&maxConcurrent, current)
		defer concurrent.Add(-1)

		if callCount.Add(1) == 1 {
			close(started)
			<-release
		}
		calls <- batch
	}, 8, 1_000)
	t.Cleanup(func() {
		releaseCallback()
		w.Stop()
	})

	backend.sendEvent(t, "/sessions/first.jsonl")
	select {
	case <-started:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "timed out waiting for the first callback to start")
	}

	backend.sendEvent(t, "/sessions/during-callback.jsonl")
	assert.Never(t, func() bool {
		return callCount.Load() > 1
	}, 50*time.Millisecond, 5*time.Millisecond,
		"a second callback started while the first callback was blocked")
	releaseCallback()

	firstBatch := receiveWatchBatch(t, calls)
	secondBatch := receiveWatchBatch(t, calls)
	assert.Equal(t, []string{"/sessions/first.jsonl"}, firstBatch.Paths)
	assert.Equal(t, []string{"/sessions/during-callback.jsonl"}, secondBatch.Paths)
	assert.Equal(t, int32(1), maxConcurrent.Load(),
		"watcher callbacks must remain serialized")
}

func TestWatcherDeferredPathRetryPreservesConcurrentReconcileRoot(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	calls := make(chan WatchBatch, 3)
	var callbackCount atomic.Int32
	backend := newFakeWatchBackend()
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if callbackCount.Add(1) == 1 {
				close(started)
				<-release
				return &BatchError{
					Cause: errors.New("deferred path"),
					Retry: WatchBatch{Paths: []string{"/sessions/deferred.jsonl"}},
				}
			}
			return nil
		},
		backend, DefaultMaxEntries, DefaultMaxPathBytes,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		w.Stop()
	})

	backend.sendEvent(t, "/sessions/deferred.jsonl")
	select {
	case <-started:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "timed out waiting for deferred callback")
	}
	backend.sendBackendEvent(t, BackendEvent{
		Path: "/sessions", Root: "/sessions", Op: BackendOpReconcileRootChange,
	})
	close(release)
	first := receiveWatchBatch(t, calls)
	assert.Contains(t, first.Paths, "/sessions/deferred.jsonl")
	// The fresh reconcile root dispatches at once; the retry joins it only if
	// its backoff has already expired, otherwise it follows on its own.
	second := receiveWatchBatch(t, calls)
	assert.Contains(t, second.ReconcileRoots, "/sessions")
	assert.False(t, second.FullSync)
	retried := second
	if !slices.Contains(second.Paths, "/sessions/deferred.jsonl") {
		retried = receiveWatchBatch(t, calls)
	}
	assert.Contains(t, retried.Paths, "/sessions/deferred.jsonl")
	assert.False(t, retried.FullSync)
}

func TestWatcherOverflowCollapsesPathAndByteLimitsToOneFullSync(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		maxEntries   int
		maxPathBytes int
		paths        []string
	}{
		{
			name:         "path count",
			maxEntries:   2,
			maxPathBytes: 1_000,
			paths:        []string{"/sessions/a", "/sessions/b", "/sessions/c"},
		},
		{
			name:         "path bytes",
			maxEntries:   10,
			maxPathBytes: len("/sessions/a"),
			paths:        []string{"/sessions/a", "/sessions/b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			firstRelease := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(firstRelease) }) }
			calls := make(chan WatchBatch, 4)
			var callCount atomic.Int32
			backend := newFakeWatchBackend()
			w := startFakeWatcherWithLimits(t, backend, func(batch WatchBatch) {
				call := callCount.Add(1)
				calls <- batch
				if call == 1 {
					<-firstRelease
				}
			}, tt.maxEntries, tt.maxPathBytes)
			t.Cleanup(func() {
				release()
				w.Stop()
			})

			backend.sendEvent(t, "/r")
			first := receiveWatchBatch(t, calls)
			assert.Equal(t, []string{"/r"}, first.Paths)

			for _, path := range tt.paths {
				backend.sendEvent(t, path)
			}
			assert.Equal(t, int32(1), callCount.Load(),
				"worker handoff must not queue another callback while one executes")

			release()
			overflow := receiveWatchBatch(t, calls)
			assert.True(t, overflow.FullSync)
			assert.Empty(t, overflow.Paths)
			assert.Equal(t, int32(2), callCount.Load(),
				"one overflow marker should replace all retained paths")
		})
	}
}

func TestWatcherCarriesRenameAndRootMetadata(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 2)
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.SetRootAgents("/sessions", []string{"codex", "claude"})
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path:     "/sessions/renamed",
		Root:     "/sessions",
		Op:       BackendOpRename,
		ItemType: backendItemDirectory,
	})
	renameBatch := receiveWatchBatch(t, calls)
	assert.Equal(t, []WatchRename{
		{
			Path:     "/sessions/renamed",
			Root:     "/sessions",
			Agent:    "claude",
			ItemType: ItemIsDir,
		},
		{
			Path:     "/sessions/renamed",
			Root:     "/sessions",
			Agent:    "codex",
			ItemType: ItemIsDir,
		},
	}, renameBatch.Renames)
	assert.Empty(t, renameBatch.Paths)

	backend.sendBackendEvent(t, BackendEvent{
		Path: "/sessions", Root: "/sessions", Op: BackendOpReconcileRootChange,
	})
	reconcileBatch := receiveWatchBatch(t, calls)
	assert.Equal(t, []string{"/sessions"}, reconcileBatch.ReconcileRoots)
	assert.Empty(t, reconcileBatch.Paths)
}

func TestWatcherDiscoversPrepopulatedCreatedDirectory(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 1)
	root := t.TempDir()
	created := filepath.Join(root, "imported")
	nested := filepath.Join(created, "nested")
	restored := filepath.Join(nested, "session.jsonl")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.WriteFile(restored, []byte("restored"), 0o600))
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path:     created,
		Root:     root,
		Op:       BackendOpCreate,
		ItemType: backendItemDirectory,
	})

	batch := receiveWatchBatch(t, calls)
	assert.Equal(t, []string{created, restored}, batch.Paths)
	assert.Empty(t, batch.ReconcileRoots)
}

func TestWatcherCreatedDirectoryDiscoveryHonorsBackendExclusions(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	backend.includeSubtree = func(root, path string) bool {
		return !shouldExcludeForRoot([]string{"node_modules"}, path, root)
	}
	calls := make(chan WatchBatch, 1)
	root := t.TempDir()
	created := filepath.Join(root, "imported")
	included := filepath.Join(created, "session.jsonl")
	excluded := filepath.Join(created, "node_modules", "cached.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(excluded), 0o755))
	require.NoError(t, os.WriteFile(included, []byte("included"), 0o600))
	require.NoError(t, os.WriteFile(excluded, []byte("excluded"), 0o600))
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path: created, Root: root,
		Op:       BackendOpCreate,
		ItemType: backendItemDirectory,
	})

	batch := receiveWatchBatch(t, calls)
	assert.Equal(t, []string{created, included}, batch.Paths)
	assert.NotContains(t, batch.Paths, excluded)
}

func TestWatchExcludePatternMatchesFactoryLockStagingFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, name := range []string{
		"session.jsonl.events.lock",
		"session.jsonl.events.lock.6ae5094a-78b2-4283-8c0f-137d5e0ec42f.pending",
	} {
		path := filepath.Join(root, name)
		assert.True(t,
			shouldExcludeForRoot([]string{"*.lock*"}, path, root),
			"lock staging file should be excluded: %s", name,
		)
	}
	assert.False(t, shouldExcludeForRoot(
		[]string{"*.lock*"},
		filepath.Join(root, "session.jsonl"),
		root,
	))
}

func TestWatcherCreatedDirectoryDiscoveryOverflowReconcilesOwningRoot(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 1)
	root := t.TempDir()
	created := filepath.Join(root, "imported")
	require.NoError(t, os.MkdirAll(created, 0o755))
	for i := range 4 {
		path := filepath.Join(created, fmt.Sprintf("session-%d.jsonl", i))
		require.NoError(t, os.WriteFile(path, []byte("restored"), 0o600))
	}
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 3, 10_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path: created, Root: root,
		Op:       BackendOpCreate,
		ItemType: backendItemDirectory,
	})

	batch := receiveWatchBatch(t, calls)
	assert.False(t, batch.FullSync)
	assert.Equal(t, []string{root}, batch.ReconcileRoots)
	assert.LessOrEqual(t, len(batch.Paths), 2)
}

func TestWatcherCreatedDirectoryVisitOverflowReconcilesOwningRoot(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 1)
	root := t.TempDir()
	created := filepath.Join(root, "imported")
	require.NoError(t, os.MkdirAll(created, 0o755))
	for i := range 4 {
		require.NoError(t, os.Mkdir(
			filepath.Join(created, fmt.Sprintf("directory-%d", i)), 0o755,
		))
	}
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 3, 10_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path: created, Root: root,
		Op:       BackendOpCreate,
		ItemType: backendItemDirectory,
	})

	batch := receiveWatchBatch(t, calls)
	assert.False(t, batch.FullSync)
	assert.Equal(t, []string{created}, batch.Paths)
	assert.Equal(t, []string{root}, batch.ReconcileRoots)
}

func TestWatcherStopInterruptsCreatedDirectoryTraversal(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	root := t.TempDir()
	created := filepath.Join(root, "imported")
	require.NoError(t, os.MkdirAll(created, 0o755))
	for i := range 200 {
		require.NoError(t, os.Mkdir(
			filepath.Join(created, fmt.Sprintf("directory-%03d", i)), 0o755,
		))
	}
	firstVisit := make(chan struct{})
	releaseFirstVisit := make(chan struct{})
	secondVisit := make(chan struct{})
	releaseSecondVisit := make(chan struct{})
	var visits atomic.Int32
	backend.includeSubtree = func(_, _ string) bool {
		switch visits.Add(1) {
		case 1:
			close(firstVisit)
			<-releaseFirstVisit
		case 2:
			close(secondVisit)
			<-releaseSecondVisit
		}
		return true
	}
	w, err := newWatcherWithBackend(
		0, 0, func(context.Context, WatchBatch) error { return nil },
		backend, 512, 100_000,
	)
	require.NoError(t, err)
	w.Start()

	backend.sendBackendEvent(t, BackendEvent{
		Path: created, Root: root,
		Op:       BackendOpCreate,
		ItemType: backendItemDirectory,
	})
	select {
	case <-firstVisit:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "created-directory traversal did not start")
	}

	stopped := make(chan struct{})
	go func() {
		w.Stop()
		close(stopped)
	}()
	select {
	case <-backend.stopped:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "watcher backend did not receive Stop")
	}
	close(releaseFirstVisit)

	traversalContinued := false
	select {
	case <-stopped:
	case <-secondVisit:
		traversalContinued = true
		close(releaseSecondVisit)
		<-stopped
	case <-time.After(watcherTestTimeout):
		close(releaseSecondVisit)
		require.FailNow(t, "watcher Stop did not finish")
	}
	assert.False(t, traversalContinued,
		"created subtree traversal visited another entry after Stop")
}

func TestWatcherRetriesFailedReconciliationMarker(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 2)
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 10*time.Millisecond,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if attempts.Add(1) == 1 {
				return errors.New("discovery incomplete")
			}
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path: "/sessions", Root: "/sessions", Op: BackendOpReconcileRootChange,
	})
	first := receiveWatchBatch(t, calls)
	second := receiveWatchBatch(t, calls)
	assert.Equal(t, []string{"/sessions"}, first.ReconcileRoots)
	first.Reasons = watchReasonCallbackRetry
	assert.Equal(t, first, second, "failed reconciliation must retain one retry marker")
}

func TestRetriedFullSyncPreservesChangesArrivingDuringCallback(t *testing.T) {
	t.Parallel()
	pending := newPendingWatchBatch(8, 1_000)
	pending.Add("/sessions/new.jsonl")

	retainWatchRetry(pending, WatchBatch{FullSync: true})
	full, ok := pending.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{FullSync: true}, full)
	changed, ok := pending.Take()
	require.True(t, ok)
	assert.Equal(t, []string{"/sessions/new.jsonl"}, changed.Paths)
}

func TestRetriedLostEventReconciliationPreservesRecoveryMode(t *testing.T) {
	t.Parallel()
	pending := newPendingWatchBatch(8, 1_000)

	retainWatchRetry(pending, WatchBatch{
		ReconcileRoots: []string{"/sessions"},
		LostEvents:     true,
	})
	batch, ok := pending.Take()

	require.True(t, ok)
	assert.Equal(t, WatchBatch{
		Paths:          []string{},
		Renames:        []WatchRename{},
		ReconcileRoots: []string{"/sessions"},
		LostEvents:     true,
	}, batch)
}

func TestWatcherRetryDelayUsesBoundedExponentialBackoff(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 5*time.Second, watcherRetryDelay(5*time.Second, 1))
	assert.Equal(t, 10*time.Second, watcherRetryDelay(5*time.Second, 2))
	assert.Equal(t, watcherRetryMaxDelay, watcherRetryDelay(5*time.Second, 20))
	assert.Equal(t, time.Millisecond, watcherRetryDelay(0, 1))
	assert.Zero(t, watcherRetryDelay(time.Second, 0))
}

func TestWatcherRetryFloorStartsWhenFailedCallbackCompletes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		const retryFloor = 40 * time.Millisecond
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		firstCompleted := make(chan time.Time, 1)
		secondStarted := make(chan time.Time, 1)
		var attempts atomic.Int32
		w, err := newWatcherWithBackend(
			0, retryFloor,
			func(_ context.Context, _ WatchBatch) error {
				if attempts.Add(1) == 1 {
					close(firstStarted)
					<-releaseFirst
					firstCompleted <- time.Now()
					return retryScopedWatchError{retry: WatchBatch{
						ReconcileRoots: []string{"/sessions"},
					}}
				}
				secondStarted <- time.Now()
				return nil
			},
			backend, 8, 1_000,
		)
		require.NoError(t, err)
		w.Start()
		t.Cleanup(w.Stop)

		backend.sendBackendEvent(t, BackendEvent{
			Path: "/sessions", Root: "/sessions", Op: BackendOpReconcileRootChange,
		})
		testutil.RequireReceiveWithin(t, firstStarted, time.Second)
		time.Sleep(retryFloor + 10*time.Millisecond)
		close(releaseFirst)
		completedAt := testutil.RequireReceiveWithin(t, firstCompleted, time.Second)
		retriedAt := testutil.RequireReceiveWithin(t, secondStarted, time.Second)

		assert.GreaterOrEqual(t, retriedAt.Sub(completedAt), retryFloor,
			"a slow failure must not make its retry immediately eligible")
	})
}

func TestWatcherNativeEventsDoNotWaitForFailedRetryBackoff(t *testing.T) {
	t.Parallel()
	t.Run("events during callback", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			root := t.TempDir()
			retainedPath := filepath.Join(root, "failed.jsonl")
			unrelatedPath := filepath.Join(t.TempDir(), "active.jsonl")
			backend := newFakeWatchBackend()
			type call struct {
				at    time.Duration
				batch WatchBatch
			}
			calls := make(chan call, 8)
			start := time.Now()
			attempt, retryFailures := 0, 0
			w, err := newWatcherWithBackend(
				0, 20*time.Millisecond,
				func(_ context.Context, batch WatchBatch) error {
					attempt++
					calls <- call{at: time.Since(start), batch: batch}
					if attempt < 8 {
						// The unbuffered send makes the loop consume this event before completion.
						backend.sendEvent(t, unrelatedPath)
					}
					if slices.Contains(batch.Paths, retainedPath) && retryFailures < 3 {
						retryFailures++
						return retryScopedWatchError{retry: WatchBatch{
							Paths: []string{retainedPath}, ReconcileRoots: []string{root},
							LostEvents: true,
						}}
					}
					return nil
				},
				backend, 8, 100_000,
			)
			require.NoError(t, err)
			w.Start()
			defer w.Stop()
			backend.sendEvent(t, retainedPath)
			type observed struct {
				at       time.Duration
				retained bool
				fresh    bool
				lost     bool
				roots    []string
			}
			var got []observed
			for range 8 {
				c := testutil.RequireReceiveWithin(t, calls, time.Second)
				got = append(got, observed{
					at:       c.at,
					retained: slices.Contains(c.batch.Paths, retainedPath),
					fresh:    slices.Contains(c.batch.Paths, unrelatedPath),
					lost:     c.batch.LostEvents,
					roots:    c.batch.ReconcileRoots,
				})
			}
			ms := time.Millisecond
			// A fresh batch precedes each due retry, which runs at the next interval.
			retry := []string{root}
			none := []string{}
			assert.Equal(t, []observed{
				{at: 0, retained: true, roots: none},
				{at: 20 * ms, fresh: true},
				{at: 40 * ms, retained: true, fresh: true, lost: true, roots: retry},
				{at: 60 * ms, fresh: true, roots: none},
				{at: 80 * ms, fresh: true},
				{at: 100 * ms, retained: true, fresh: true, lost: true, roots: retry},
				{at: 120 * ms, fresh: true, roots: none},
				{at: 140 * ms, fresh: true, roots: none},
			}, got)
		})
	})
	t.Run("new project during capped discovery retry", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			backend := newFakeWatchBackend()
			root := t.TempDir()
			calls := make(chan WatchBatch, 16)
			w, err := newWatcherWithBackend(
				5*time.Second, 5*time.Second,
				func(_ context.Context, batch WatchBatch) error {
					calls <- batch
					return retryScopedWatchError{retry: WatchBatch{ReconcileRoots: []string{root}}}
				},
				backend, 32, 100_000,
			)
			require.NoError(t, err)
			w.Start()
			defer w.Stop()
			backend.sendBackendEvent(t, BackendEvent{
				Path: root, Root: root, Op: BackendOpReconcileRootChange,
			})
			for range 6 {
				testutil.RequireReceiveWithin(t, calls, 3*time.Minute)
				synctest.Wait()
			}
			time.Sleep(time.Second)
			writtenAt := time.Now()
			project := filepath.Join(root, "new-project")
			path := filepath.Join(project, "new-session.jsonl")
			backend.sendBackendEvent(t, BackendEvent{
				Path: project, Root: root, Op: BackendOpCreate, ItemType: backendItemDirectory,
			})
			backend.sendEvent(t, path)
			batch := testutil.RequireReceiveWithin(t, calls, 3*time.Minute)
			assert.Contains(t, batch.Paths, path)
			assert.Equal(t, []string{root}, batch.ReconcileRoots, "failed discovery remains retryable")
			assert.Equal(t, 5*time.Second, time.Since(writtenAt),
				"a native event must use the debounce delay while discovery retries are capped")
		})
	})
}

func TestWatcherRecurringFreshFailuresDoNotPostponeOlderRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		olderPath := filepath.Join(root, "older.jsonl")
		freshPath := filepath.Join(root, "active.jsonl")
		backend := newFakeWatchBackend()
		type call struct {
			at    time.Duration
			older bool
		}
		calls := make(chan call, 64)
		start := time.Now()
		attempt, olderFailures := 0, 0
		w, err := newWatcherWithBackend(
			0, 20*time.Millisecond,
			func(_ context.Context, batch WatchBatch) error {
				attempt++
				older := slices.Contains(batch.Paths, olderPath)
				calls <- call{at: time.Since(start), older: older}
				if attempt >= 3 && attempt < 10 {
					// The unbuffered send makes the loop consume this event before completion.
					backend.sendEvent(t, freshPath)
				}
				if older && olderFailures < 3 {
					olderFailures++
					return retryScopedWatchError{retry: WatchBatch{Paths: []string{olderPath}}}
				}
				if slices.Contains(batch.Paths, freshPath) {
					return retryScopedWatchError{retry: WatchBatch{Paths: []string{freshPath}}}
				}
				return nil
			},
			backend, 8, 100_000,
		)
		require.NoError(t, err)
		w.Start()
		defer w.Stop()
		backend.sendEvent(t, olderPath)
		var olderAt []time.Duration
		for len(olderAt) < 4 {
			c := testutil.RequireReceiveWithin(t, calls, time.Minute)
			if c.older {
				olderAt = append(olderAt, c.at)
			}
		}
		// Finish the callback's event send before Stop removes its receiver.
		synctest.Wait()
		ms := time.Millisecond
		// The older retry backs off 20, 40, 80ms. Fresh failures from 80ms on
		// must not push its fourth attempt past 140ms.
		assert.Equal(t, []time.Duration{0, 20 * ms, 60 * ms, 140 * ms}, olderAt)
	})
}

func TestWatcherFailedRetryBackoffIsIndependentOfBatchPathCount(t *testing.T) {
	t.Parallel()
	for _, pathCount := range []int{8, 800} {
		t.Run(fmt.Sprintf("paths-%d", pathCount), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				paths := make([]string, pathCount)
				for i := range paths {
					paths[i] = filepath.Join(root, fmt.Sprintf("session-%d.jsonl", i))
				}
				backend := newFakeWatchBackend()
				var starts []time.Time
				w, err := newWatcherWithBackend(
					0, 20*time.Millisecond,
					func(_ context.Context, batch WatchBatch) error {
						starts = append(starts, time.Now())
						assert.Subset(t, batch.Paths, paths)
						return retryScopedWatchError{retry: WatchBatch{Paths: paths}}
					},
					backend, 1024, 1_000_000,
				)
				require.NoError(t, err)
				w.Start()
				defer w.Stop()
				w.QueueRetryBatch(WatchBatch{Paths: paths})
				synctest.Wait()
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
				require.Len(t, starts, 4, "attempts within 250ms must be independent of path count")
				assert.Equal(t, 140*time.Millisecond, starts[3].Sub(starts[0]))
				t.Logf("%d paths: %d attempts in 250ms", pathCount, len(starts))
			})
		})
	}
}

func TestWatcherOrdinaryWakeDoesNotClearRetainedRetryBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		starts := make(chan time.Time, 6)
		var watcher *Watcher
		attempt := 0
		w, err := newWatcherWithBackend(
			0, 20*time.Millisecond,
			func(_ context.Context, _ WatchBatch) error {
				attempt++
				starts <- time.Now()
				if attempt == 1 {
					go func() {
						time.Sleep(time.Millisecond)
						watcher.eventSink.TryAccumulate(func(add func(BackendEvent) bool) bool {
							return add(BackendEvent{Path: "/ordinary", Op: BackendOpWrite})
						})
					}()
				}
				return retryScopedWatchError{retry: WatchBatch{Paths: []string{"/retained"}}}
			},
			backend, 8, 100_000,
		)
		require.NoError(t, err)
		watcher = w
		w.Start()
		defer w.Stop()
		w.QueueRetryBatch(WatchBatch{Paths: []string{"/retained"}})
		synctest.Wait()
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		observed := make([]time.Time, 0, 4)
		for range 4 {
			observed = append(observed, testutil.RequireReceiveWithin(t, starts, time.Second))
		}
		assert.Equal(t, 20*time.Millisecond, observed[1].Sub(observed[0]))
		assert.Equal(t, 40*time.Millisecond, observed[2].Sub(observed[1]))
		assert.Equal(t, 80*time.Millisecond, observed[3].Sub(observed[2]))
		t.Log("ordinary wake gaps: [20ms 40ms 80ms]")
	})
}

func TestWatcherImmediateWakeDuringFailedCallbackBypassesBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		started := make(chan struct{})
		release := make(chan struct{})
		starts := make(chan time.Time, 3)
		var watcher *Watcher
		var attempts atomic.Int32
		w, err := newWatcherWithBackend(
			0, 20*time.Millisecond,
			func(_ context.Context, _ WatchBatch) error {
				starts <- time.Now()
				if attempts.Add(1) == 2 {
					close(started)
					<-release
				}
				if attempts.Load() <= 2 {
					return retryScopedWatchError{retry: WatchBatch{
						Paths: []string{"/retained"},
					}}
				}
				return nil
			},
			backend, 8, 100_000,
		)
		require.NoError(t, err)
		watcher = w
		w.Start()
		defer w.Stop()

		backend.sendEvent(t, "/initial")
		testutil.RequireReceiveWithin(t, starts, time.Second)
		testutil.RequireReceiveWithin(t, started, time.Second)
		second := testutil.RequireReceiveWithin(t, starts, time.Second)
		w.QueueRetryBatch(WatchBatch{Paths: []string{"/immediate"}})
		synctest.Wait()
		assert.True(t, watcher.eventSink.immediatePending())
		close(release)
		third := testutil.RequireReceiveWithin(t, starts, time.Second)

		assert.GreaterOrEqual(t, third.Sub(second), 20*time.Millisecond)
		assert.Less(t, third.Sub(second), 40*time.Millisecond,
			"an immediate wake observed during the callback must bypass retry backoff")
	})
}

func TestWatcherSuccessfulCallbackWithConcurrentEventsKeepsBatchDelay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "unretained failure", err: errors.New("ordinary sync error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				backend := newFakeWatchBackend()
				starts := make(chan time.Time, 4)
				calls := make(chan WatchBatch, 4)
				attempt := 0
				w, err := newWatcherWithBackend(
					5*time.Millisecond, 20*time.Millisecond,
					func(_ context.Context, batch WatchBatch) error {
						attempt++
						starts <- time.Now()
						calls <- batch
						if attempt < 4 {
							backend.sendEvent(t, filepath.Join(root, fmt.Sprintf("event-%d.jsonl", attempt)))
						}
						return tc.err
					},
					backend, 8, 100_000,
				)
				require.NoError(t, err)
				w.Start()
				defer w.Stop()
				backend.sendEvent(t, filepath.Join(root, "event-0.jsonl"))
				var previous time.Time
				for i := range 4 {
					at := testutil.RequireReceiveWithin(t, starts, time.Second)
					batch := receiveWatchBatch(t, calls)
					assert.Equal(t, []string{filepath.Join(root, fmt.Sprintf("event-%d.jsonl", i))}, batch.Paths)
					if i > 0 {
						assert.Equal(t, 20*time.Millisecond, at.Sub(previous))
					}
					previous = at
				}
			})
		})
	}
}

func TestWatcherDoesNotReplayOrdinaryBatchOnCallbackError(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, _ WatchBatch) error {
			attempts.Add(1)
			return errors.New("ordinary sync error")
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendEvent(t, "/sessions/a.jsonl")
	require.Eventually(t, func() bool { return attempts.Load() == 1 },
		watcherTestTimeout, 5*time.Millisecond)
	assert.Never(t, func() bool { return attempts.Load() > 1 },
		50*time.Millisecond, 5*time.Millisecond)
}

func TestWatcherDoesNotReplayKnownFileRenameOnCallbackError(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 0,
		func(_ context.Context, _ WatchBatch) error {
			attempts.Add(1)
			return errors.New("changed-path sync error")
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.SetRootAgents("/sessions", []string{"codex"})
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path: "/sessions/a.jsonl", Root: "/sessions",
		Op: BackendOpRename, ItemType: backendItemFile,
	})
	require.Eventually(t, func() bool { return attempts.Load() == 1 },
		watcherTestTimeout, 5*time.Millisecond)
	assert.Never(t, func() bool { return attempts.Load() > 1 },
		50*time.Millisecond, 5*time.Millisecond)
}

func TestWatcherMixedFileRenameErrorRetriesOnlyRootMarker(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 2)
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 10*time.Millisecond,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if attempts.Add(1) == 1 {
				return errors.New("root discovery incomplete")
			}
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.SetRootAgents("/sessions", []string{"codex"})
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path: "/sessions/a.jsonl", Root: "/sessions",
		Op:       BackendOpRename | BackendOpReconcileRootChange,
		ItemType: backendItemFile,
	})
	first := receiveWatchBatch(t, calls)
	second := receiveWatchBatch(t, calls)
	require.Len(t, first.Renames, 1)
	assert.Equal(t, ItemIsFile, first.Renames[0].ItemType)
	assert.Equal(t, []string{"/sessions"}, first.ReconcileRoots)
	assert.False(t, second.FullSync)
	assert.Empty(t, second.Paths)
	assert.Empty(t, second.Renames)
	assert.Equal(t, []string{"/sessions"}, second.ReconcileRoots)
}

func TestWatcherDirectoryRenameErrorRetriesFullSync(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 2)
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 10*time.Millisecond,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if attempts.Add(1) == 1 {
				return errors.New("full discovery incomplete")
			}
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.SetRootAgents("/sessions", []string{"codex"})
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{
		Path: "/sessions/renamed", Root: "/sessions",
		Op: BackendOpRename, ItemType: backendItemDirectory,
	})
	first := receiveWatchBatch(t, calls)
	second := receiveWatchBatch(t, calls)
	require.Len(t, first.Renames, 1)
	assert.Equal(t, ItemIsDir, first.Renames[0].ItemType)
	assert.Equal(t, WatchBatch{FullSync: true, Reasons: watchReasonCallbackRetry | watchReasonAmbiguousRename}, second)
}

type retryScopedWatchError struct {
	retry WatchBatch
}

func (e retryScopedWatchError) Error() string { return "authoritative reconciliation failed" }

func (e retryScopedWatchError) WatchRetryBatch() WatchBatch { return e.retry }

func TestWatcherPreservesLostEventsWhenFullRetryNarrowsToRoots(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 2)
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 10*time.Millisecond,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if attempts.Add(1) == 1 {
				return retryScopedWatchError{retry: WatchBatch{
					ReconcileRoots: []string{"/sessions"},
					LostEvents:     true,
				}}
			}
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendBackendEvent(t, BackendEvent{Op: BackendOpFullSync})
	first := receiveWatchBatch(t, calls)
	second := receiveWatchBatch(t, calls)

	assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonBackendEventLoss}, first)
	assert.Empty(t, second.Paths)
	assert.Empty(t, second.Renames)
	assert.Equal(t, []string{"/sessions"}, second.ReconcileRoots)
	assert.True(t, second.LostEvents)
}

func TestWatcherPreservesLostEventsWhenAmbiguousRenameRetryPromotesToFullSync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 3)
		releaseFirst := make(chan struct{})
		var attempts atomic.Int32
		w, err := newWatcherWithBackend(
			0, 100*time.Millisecond,
			func(_ context.Context, batch WatchBatch) error {
				calls <- batch
				switch attempts.Add(1) {
				case 1:
					<-releaseFirst
					return retryScopedWatchError{retry: WatchBatch{
						ReconcileRoots: []string{"/sessions"},
						LostEvents:     true,
					}}
				case 2:
					return errors.New("rename classification failed")
				default:
					return nil
				}
			},
			backend, 8, 1_000,
		)
		require.NoError(t, err)
		w.SetRootAgents("/sessions", []string{"codex"})
		w.Start()
		t.Cleanup(w.Stop)

		backend.sendBackendEvent(t, BackendEvent{Op: BackendOpFullSync})
		first := receiveWatchBatch(t, calls)
		backend.sendBackendEvent(t, BackendEvent{
			Path: "/sessions/renamed", Root: "/sessions",
			Op: BackendOpRename, ItemType: backendItemUnknown,
		})
		// Keep the pending rename and retained retry on the same clock tick.
		synctest.Wait()
		close(releaseFirst)
		second := receiveWatchBatch(t, calls)
		third := receiveWatchBatch(t, calls)

		assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonBackendEventLoss}, first)
		require.Len(t, second.Renames, 1)
		assert.Equal(t, ItemIsUnknown, second.Renames[0].ItemType)
		assert.Equal(t, []string{"/sessions"}, second.ReconcileRoots)
		assert.True(t, second.LostEvents)
		assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonBackendEventLoss | watchReasonCallbackRetry | watchReasonAmbiguousRename}, third)
	})
}

func TestWatcherUsesCallbackReconciliationScopeForRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		retry WatchBatch
	}{
		{
			name:  "classified ordinary rename retries roots",
			retry: WatchBatch{ReconcileRoots: []string{"/sessions", "/sessions"}},
		},
		{
			name:  "classified authoritative rename retries full sync",
			retry: WatchBatch{FullSync: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := newFakeWatchBackend()
			calls := make(chan WatchBatch, 2)
			var attempts atomic.Int32
			w, err := newWatcherWithBackend(
				0, 10*time.Millisecond,
				func(_ context.Context, batch WatchBatch) error {
					calls <- batch
					if attempts.Add(1) == 1 {
						return retryScopedWatchError{retry: tc.retry}
					}
					return nil
				},
				backend, 8, 1_000,
			)
			require.NoError(t, err)
			w.SetRootAgents("/sessions", []string{"codex"})
			w.Start()
			t.Cleanup(w.Stop)

			backend.sendBackendEvent(t, BackendEvent{
				Path: "/sessions/renamed", Root: "/sessions",
				Op:       BackendOpRename | BackendOpReconcileRootChange,
				ItemType: backendItemUnknown,
			})
			first := receiveWatchBatch(t, calls)
			second := receiveWatchBatch(t, calls)
			require.Len(t, first.Renames, 1)
			assert.Equal(t, ItemIsUnknown, first.Renames[0].ItemType)
			if tc.retry.FullSync {
				assert.Equal(t, WatchBatch{FullSync: true, Reasons: watchReasonCallbackRetry}, second)
			} else {
				assert.False(t, second.FullSync)
				assert.Empty(t, second.Paths)
				assert.Empty(t, second.Renames)
				assert.Equal(t, []string{"/sessions"}, second.ReconcileRoots)
			}
		})
	}
}

func TestWatcherUsesCallbackChangedPathsForRetry(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 2)
	var attempts atomic.Int32
	w, err := newWatcherWithBackend(
		0, 10*time.Millisecond,
		func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if attempts.Add(1) == 1 {
				return retryScopedWatchError{retry: WatchBatch{Paths: []string{
					"/sessions/changed.jsonl",
					"/sessions/changed.jsonl",
				}}}
			}
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	t.Cleanup(w.Stop)

	backend.sendEvent(t, "/sessions/changed.jsonl")
	first := receiveWatchBatch(t, calls)
	second := receiveWatchBatch(t, calls)

	assert.Equal(t, []string{"/sessions/changed.jsonl"}, first.Paths)
	assert.Equal(t, []string{"/sessions/changed.jsonl"}, second.Paths,
		"a failed changed-path sync must retry the exact bounded path")
	assert.False(t, second.FullSync)
}

func TestRetainWatchRetryPathOverflowPromotesFullSync(t *testing.T) {
	t.Parallel()
	pending := newPendingWatchBatch(1, 1_000)

	retainWatchRetry(pending, WatchBatch{Paths: []string{
		"/sessions/one.jsonl",
		"/sessions/two.jsonl",
	}})
	batch, ok := pending.Take()

	require.True(t, ok)
	assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonPendingEntries}, batch,
		"retry paths use the normal bounded accumulator")
}

func TestWatcherStopCancelsPendingCallback(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 1)
	w, err := newWatcherWithBackend(
		300*time.Millisecond, time.Second, func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			return nil
		},
		backend, 8, 1_000,
	)
	require.NoError(t, err)
	w.Start()
	backend.sendEvent(t, "/sessions/pending.jsonl")

	w.Stop()
	select {
	case <-backend.stopped:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "watch backend was not stopped")
	}
	select {
	case batch := <-calls:
		require.FailNowf(t, "test failed", "callback ran after Stop with batch %+v", batch)
	case <-time.After(350 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; a stopped watcher must never run the callback
	}
}

func TestWatcherStopWaitsForRunningCallbackAndDiscardsPending(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCallback := func() { releaseOnce.Do(func() { close(release) }) }
	var calls atomic.Int32

	backend := newFakeWatchBackend()
	w := startFakeWatcherWithLimits(t, backend, func(WatchBatch) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
	}, 8, 1_000)
	t.Cleanup(func() {
		releaseCallback()
		w.Stop()
	})

	backend.sendEvent(t, "/sessions/running.jsonl")
	select {
	case <-started:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "timed out waiting for the first callback to start")
	}

	backend.sendEvent(t, "/sessions/queued.jsonl")

	stopStarted := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		close(stopStarted)
		w.Stop()
		close(stopped)
	}()
	<-stopStarted
	select {
	case <-stopped:
		require.FailNow(t, "Stop returned before the running callback completed")
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the running callback keeps Stop waiting
	}

	releaseCallback()
	select {
	case <-stopped:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "Stop did not return after the running callback completed")
	}
	assert.Equal(t, int32(1), calls.Load(),
		"Stop must discard the queued second callback")
}

func TestWatcherSchedulerBackendErrorsRemainDrainable(t *testing.T) {
	previousLogOutput := log.Writer()
	log.SetOutput(t.Output())
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })

	backend := newFakeWatchBackend()
	var calls atomic.Int32
	w := startFakeWatcherWithLimits(t, backend, func(WatchBatch) {
		calls.Add(1)
	}, 8, 1_000)
	t.Cleanup(w.Stop)

	// More errors than the event sink holds entries.
	for i := range 16 {
		backend.sendError(t, fmt.Errorf("backend error %d", i))
	}

	assert.Zero(t, calls.Load(), "backend errors must not schedule callbacks")
}

func TestWatcherCallsOnChange(t *testing.T) {
	t.Parallel()
	pathsCh := make(chan []string, 1)

	_, dir := startTestWatcher(t, func(paths []string) {
		select {
		case pathsCh <- paths:
		default:
		}
	})

	path := filepath.Join(dir, "test.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("hello"), 0o644))

	select {
	case gotPaths := <-pathsCh:
		require.NotEmpty(t, gotPaths, "onChange called with empty paths")
		require.True(t, slices.Contains(gotPaths, path),
			"onChange did not contain expected path %s, got %v", path, gotPaths)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for onChange callback")
	}
}

func TestWatcherLifecycleStopBeforeStartReturns(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	w, err := newWatcherWithBackend(
		0, 0, func(context.Context, WatchBatch) error { return nil }, backend, 8, 1_000,
	)
	require.NoError(t, err)

	stopped := make(chan struct{})
	go func() {
		w.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "Stop blocked before Start")
	}
	w.Start()
	w.Stop()
	assert.Zero(t, backend.startCalls.Load(), "Start after Stop must be a no-op")
	assert.Equal(t, int32(1), backend.stopCalls.Load())
}

func TestWatcherLifecycleStartFailureReturnsErrorAndDegradesRegisteredScopes(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	startErr := errors.New("start failed")
	backend.startErr = startErr
	degraded := make(chan []string, 1)
	w, err := NewWatcherWithBackendOptions(
		0, 0, func(context.Context, WatchBatch) error { return nil }, backend, 8, 1_000,
		WatcherOptions{OnCoverageDegraded: func(roots []string) error {
			degraded <- append([]string(nil), roots...)
			return nil
		}},
	)
	require.NoError(t, err)
	w.RegisterRoots([]WatchRoot{
		{Path: "/watch-b", Scopes: []WatchScope{{SyncDir: "/scope-b"}}},
		{Path: "/watch-a", Scopes: []WatchScope{
			{SyncDir: "/scope-b"}, {SyncDir: "/scope-a"},
		}},
	}, 8)

	err = w.Start()
	require.ErrorIs(t, err, startErr)
	assert.Equal(t, []string{"/scope-a", "/scope-b"},
		testutil.RequireReceiveWithin(t, degraded, time.Second))
	select {
	case <-backend.stopped:
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "failed Start did not stop its backend")
	}
	w.Stop()
	require.Error(t, w.Start(), "a stopped watcher must keep surfacing startup failure")
	assert.Equal(t, int32(1), backend.startCalls.Load())
	assert.Equal(t, int32(1), backend.stopCalls.Load())
}

func TestWatcherLifecycleRepeatedStartStartsOnce(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	w, err := newWatcherWithBackend(
		0, 0, func(context.Context, WatchBatch) error { return nil }, backend, 8, 1_000,
	)
	require.NoError(t, err)

	w.Start()
	w.Start()
	require.Equal(t, int32(1), backend.startCalls.Load())
	w.Stop()
	assert.Equal(t, int32(1), backend.stopCalls.Load())
}

func TestWatcherLifecycleStartStopRace(t *testing.T) {
	t.Parallel()
	for range 100 {
		backend := newFakeWatchBackend()
		w, err := newWatcherWithBackend(
			0, 0, func(context.Context, WatchBatch) error { return nil }, backend, 8, 1_000,
		)
		require.NoError(t, err)

		start := make(chan struct{})
		var calls sync.WaitGroup
		calls.Add(2)
		go func() {
			defer calls.Done()
			<-start
			w.Start()
		}()
		go func() {
			defer calls.Done()
			<-start
			w.Stop()
		}()
		close(start)

		done := make(chan struct{})
		go func() {
			calls.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			require.FailNow(t, "concurrent Start and Stop deadlocked")
		}
		w.Start()
		w.Stop()
		assert.LessOrEqual(t, backend.startCalls.Load(), int32(1))
		assert.Equal(t, int32(1), backend.stopCalls.Load())
	}
}

func TestWatcherStopIdempotency(t *testing.T) {
	t.Parallel()
	w, _ := startTestWatcherNoCleanup(t, func(_ []string) {}, 50*time.Millisecond)

	// 1. Sequential double stop
	w.Stop()
	w.Stop()

	// 2. Concurrent stop attempts
	pathsCh2 := make(chan []string, 10)
	w2, dir2 := startTestWatcherNoCleanup(
		t, func(paths []string) {
			pathsCh2 <- paths
		}, 50*time.Millisecond,
	)

	stressPath := filepath.Join(dir2, "stress.txt")
	require.NoError(t, os.WriteFile(stressPath, []byte("data"), 0o644), "stress write")

	// Wait for fsnotify to process it before concurrent stop
	select {
	case <-pathsCh2:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for stress file to be processed")
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			w2.Stop()
		})
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "concurrent Stop() timed out")
	}
}

func TestWatcherIgnoresNonWriteCreate(t *testing.T) {
	t.Parallel()
	pathsCh := make(chan []string, 10)
	w, dir := startTestWatcherNoCleanup(t, func(paths []string) {
		pathsCh <- paths
	}, 10*time.Millisecond)
	t.Cleanup(func() { w.Stop() })

	path := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(path, []byte("data"), 0o644))

	// Wait for the initial write event to clear
	select {
	case <-pathsCh:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for initial write event")
	}

	// Now do a chmod (should be ignored)
	require.NoError(t, os.Chmod(path, 0o666))

	// Wait beyond the configured batch delay to prove chmod did not schedule a
	// callback.
	select {
	case <-pathsCh:
		require.FailNow(t, "onChange called for chmod event, expected it to be ignored")
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; a chmod must never schedule a callback
		// Success
	}
}

func TestWatcherHandlesRemoveAndRename(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	removePath := filepath.Join(dir, "remove.jsonl")
	renamePath := filepath.Join(dir, "rename.jsonl")
	renamedPath := filepath.Join(dir, "renamed.jsonl")
	require.NoError(t, os.WriteFile(removePath, []byte("remove"), 0o644))
	require.NoError(t, os.WriteFile(renamePath, []byte("rename"), 0o644))

	pathsCh := make(chan []string, 4)
	w, err := NewWatcherWithInterval(
		30*time.Millisecond,
		30*time.Millisecond,
		func(batch WatchBatch) { pathsCh <- batch.Paths },
		nil,
	)
	require.NoError(t, err, "NewWatcherWithInterval")
	_, _, err = w.WatchRecursive(dir)
	require.NoError(t, err, "WatchRecursive")
	w.Start()
	t.Cleanup(w.Stop)

	require.NoError(t, os.Remove(removePath))
	require.NoError(t, os.Rename(renamePath, renamedPath))

	var got []string
	deadline := time.NewTimer(watcherTestTimeout)
	defer deadline.Stop()
	for !slices.Contains(got, removePath) || !slices.Contains(got, renamePath) {
		select {
		case paths := <-pathsCh:
			got = append(got, paths...)
		case <-deadline.C:
			require.FailNowf(t, "test failed", "remove and rename paths not delivered; got %v", got)
		}
	}
	assert.Contains(t, got, removePath)
	assert.Contains(t, got, renamePath)
}

func TestWatcherAutoWatchesNewDirs_RespectsExcludes(t *testing.T) {
	t.Parallel()
	pathsCh := make(chan []string, 10)
	w, err := NewWatcher(20*time.Millisecond, func(batch WatchBatch) {
		pathsCh <- batch.Paths
	}, []string{".git"})
	require.NoError(t, err, "NewWatcher")
	t.Cleanup(func() { w.Stop() })

	root := t.TempDir()
	_, _, err = w.WatchRecursive(root)
	require.NoError(t, err, "WatchRecursive")
	w.Start()

	gitDir := filepath.Join(root, ".git")
	require.NoError(t, os.Mkdir(gitDir, 0o755), "Mkdir(.git)")
	barrier := filepath.Join(root, "included-barrier")
	require.NoError(t, os.Mkdir(barrier, 0o755), "Mkdir(barrier)")
	deadline := time.NewTimer(watcherTestTimeout)
	defer deadline.Stop()
	for reached := false; !reached; {
		select {
		case paths := <-pathsCh:
			assert.NotContains(t, paths, gitDir,
				"excluded directory create should not trigger onChange")
			reached = slices.Contains(paths, barrier)
		case <-deadline.C:
			require.FailNow(t, "timed out waiting for the included barrier")
		}
	}

	fileInGit := filepath.Join(gitDir, "config")
	require.NoError(t, os.WriteFile(fileInGit, []byte("x"), 0o644))

	assertPathNotEmitted(t, pathsCh, fileInGit, 200*time.Millisecond)
}

func TestWatcherShallowRootDoesNotAutoWatchNewDirs(t *testing.T) {
	t.Parallel()
	pathsCh := make(chan []string, 10)
	w, err := NewWatcher(20*time.Millisecond, func(batch WatchBatch) {
		pathsCh <- batch.Paths
	}, nil)
	require.NoError(t, err, "NewWatcher")
	t.Cleanup(func() { w.Stop() })

	root := t.TempDir()
	require.True(t, w.WatchShallow(root), "WatchShallow")
	w.Start()

	localDir := filepath.Join(root, "local_session")
	require.NoError(t, os.Mkdir(localDir, 0o755), "Mkdir(local)")

	select {
	case paths := <-pathsCh:
		assert.Contains(t, paths, localDir,
			"root-level create should still trigger onChange")
	case <-time.After(watcherTestTimeout):
		require.FailNow(t, "timed out waiting for shallow root create event")
	}

	nested := filepath.Join(localDir, "nested.jsonl")
	require.NoError(t, os.WriteFile(nested, []byte("x"), 0o644))
	assertPathNotEmitted(t, pathsCh, nested, 100*time.Millisecond)
}

// A shallow parent root (e.g. Codex's .codex) must not shadow a recursive
// child root (.codex/sessions) nested inside it: newly created directories
// under the recursive child still need to be auto-watched so new sessions in
// new date directories live-sync.
func TestWatcherShallowParentDoesNotShadowRecursiveChild(t *testing.T) {
	t.Parallel()
	pathsCh := make(chan []string, 10)
	w, err := NewWatcher(20*time.Millisecond, func(batch WatchBatch) {
		pathsCh <- batch.Paths
	}, nil)
	require.NoError(t, err, "NewWatcher")
	t.Cleanup(func() { w.Stop() })

	parent := t.TempDir()
	child := filepath.Join(parent, "sessions")
	require.NoError(t, os.Mkdir(child, 0o755), "Mkdir(child)")

	require.True(t, w.WatchShallow(parent), "WatchShallow(parent)")
	_, _, err = w.WatchRecursive(child)
	require.NoError(t, err, "WatchRecursive(child)")
	w.Start()

	// A sibling write directly under the shallow parent is still seen but its
	// directory is not auto-watched.
	logDir := filepath.Join(parent, "log")
	require.NoError(t, os.Mkdir(logDir, 0o755), "Mkdir(log)")

	// A new directory created under the recursive child must be auto-watched
	// even though it also sits inside the shallow parent root.
	dateDir := filepath.Join(child, "2026-06-16")
	require.NoError(t, os.Mkdir(dateDir, 0o755), "Mkdir(dateDir)")
	waitForPath(t, pathsCh, dateDir)

	sessionFile := filepath.Join(dateDir, "rollout.jsonl")
	require.NoError(t, os.WriteFile(sessionFile, []byte("x"), 0o644))

	waitForPath(t, pathsCh, sessionFile)
}

func TestNewWatcher_NilOnChange(t *testing.T) {
	t.Parallel()
	_, err := NewWatcher(time.Second, nil, nil)
	require.Error(t, err, "NewWatcher(nil) should return error")
	require.ErrorIs(t, err, os.ErrInvalid)

	expectedMsg := "onChange callback is nil"
	assert.Equal(t, expectedMsg+": "+os.ErrInvalid.Error(), err.Error())
}

func TestWatcherLiveHandoffsStopAfterPrimary(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 8)
		primary, live := make(chan struct{}), make(chan struct{})
		releasePrimary := sync.OnceFunc(func() { close(primary) })
		releaseLive := sync.OnceFunc(func() { close(live) })
		w, err := newLiveWatcherWithBackend(0, 0, func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if slices.Contains(batch.Paths, "/primary") {
				<-primary
			}
			if slices.Contains(batch.Paths, "/live") {
				<-live
			}
			return nil
		}, backend, 32, 4096)
		require.NoError(t, err)
		w.Start()
		t.Cleanup(func() { releasePrimary(); releaseLive(); w.Stop() })
		backend.sendEvent(t, "/primary")
		receiveWatchBatch(t, calls)
		backend.sendEvent(t, "/live")
		receiveWatchBatch(t, calls)
		releasePrimary()
		synctest.Wait()
		backend.sendBackendEvent(t, BackendEvent{Path: "/ordered", Op: BackendOpRename})
		backend.sendEvent(t, "/fresh")
		synctest.Wait()
		select {
		case batch := <-calls:
			assert.Fail(t, "callback started before live work drained", "%+v", batch)
		default:
		}
		releaseLive()
		batch := receiveWatchBatch(t, calls)
		assert.Equal(t, []string{"/fresh"}, batch.Paths)
		assert.Equal(t, []WatchRename{{Path: "/ordered"}}, batch.Renames)
	})
}

func TestWatcherLivePathHandoffSerializesExtraCallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 4)
		primary, secondary := make(chan struct{}), make(chan struct{})
		releasePrimary := sync.OnceFunc(func() { close(primary) })
		releaseSecondary := sync.OnceFunc(func() { close(secondary) })
		w, err := newLiveWatcherWithBackend(0, 0, func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if slices.Contains(batch.Paths, "/primary") {
				<-primary
			}
			if slices.Contains(batch.Paths, "/secondary") {
				<-secondary
			}
			return nil
		}, backend, 32, 4096)
		require.NoError(t, err)
		w.Start()
		t.Cleanup(func() { releasePrimary(); releaseSecondary(); w.Stop() })
		backend.sendEvent(t, "/primary")
		receiveWatchBatch(t, calls)
		backend.sendEvent(t, "/secondary")
		receiveWatchBatch(t, calls)
		backend.sendEvent(t, "/third")
		synctest.Wait()
		select {
		case batch := <-calls:
			require.FailNowf(t, "unexpected concurrent callback", "%+v", batch)
		default:
		}
		releaseSecondary()
		assert.Equal(t, []string{"/third"}, receiveWatchBatch(t, calls).Paths)
	})
}

func TestWatcherLiveHandoffWaitsForMinInterval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 4)
		primary := make(chan struct{})
		releasePrimary := sync.OnceFunc(func() { close(primary) })
		w, err := newLiveWatcherWithBackend(0, time.Hour, func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if slices.Contains(batch.Paths, "/primary") {
				<-primary
			}
			return nil
		}, backend, 32, 4096)
		require.NoError(t, err)
		w.Start()
		t.Cleanup(func() { releasePrimary(); w.Stop() })
		start := time.Now()
		backend.sendEvent(t, "/primary")
		receiveWatchBatch(t, calls)
		backend.sendEvent(t, "/live")
		time.Sleep(time.Hour - time.Second)
		synctest.Wait()
		select {
		case batch := <-calls:
			require.FailNowf(t, "live handoff started before the minimum interval", "%+v", batch)
		default:
		}
		assert.Equal(t, []string{"/live"}, receiveWatchBatch(t, calls).Paths)
		assert.GreaterOrEqual(t, time.Since(start), time.Hour)
	})
}

func TestWatcherInPlaceDrainWaitsForMinInterval(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 4)
		primary, secondary := make(chan struct{}), make(chan struct{})
		releasePrimary := sync.OnceFunc(func() { close(primary) })
		releaseSecondary := sync.OnceFunc(func() { close(secondary) })
		w, err := newLiveWatcherWithBackend(0, time.Hour, func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if slices.Contains(batch.Paths, "/primary") {
				<-primary
			}
			if slices.Contains(batch.Paths, "/secondary") {
				<-secondary
			}
			return nil
		}, backend, 32, 4096)
		require.NoError(t, err)
		w.Start()
		t.Cleanup(func() { releasePrimary(); releaseSecondary(); w.Stop() })
		backend.sendEvent(t, "/primary")
		receiveWatchBatch(t, calls)
		backend.sendEvent(t, "/secondary")
		time.Sleep(time.Hour)
		receiveWatchBatch(t, calls)
		secondaryAt := time.Now()

		// Both callback slots are busy, so the running pass would take /third
		// in place. It must not get it before the interval since /secondary.
		backend.sendEvent(t, "/third")
		time.Sleep(time.Hour - time.Second)
		synctest.Wait()
		_, ok := w.eventSink.TakeReleasedPaths()
		require.False(t, ok, "pass took pending paths before the minimum interval")

		time.Sleep(time.Second)
		synctest.Wait()
		batch, ok := w.eventSink.TakeReleasedPaths()
		require.True(t, ok, "pass could not take pending paths once they were due")
		assert.Equal(t, []string{"/third"}, batch.Paths)
		assert.GreaterOrEqual(t, time.Since(secondaryAt), time.Hour)
	})
}

func TestLiveReleaseEndsWhenPendingWorkIsTaken(t *testing.T) {
	for _, tc := range []struct {
		name string
		take func(*EventSink)
	}{
		{"flush", func(s *EventSink) { s.TakePending(nil) }},
		{"callback", func(s *EventSink) { s.TakePathsOnly() }},
		{"revoked", (*EventSink).revokeLive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := NewEventSink(32, 4096)
			sink.Add(BackendEvent{Path: "/released", Op: BackendOpWrite})
			require.True(t, sink.releaseLive())
			tc.take(sink)
			sink.Add(BackendEvent{Path: "/later", Op: BackendOpWrite})
			_, ok := sink.TakeReleasedPaths()
			assert.False(t, ok, "a path that arrived after the released work was taken must wait for its own release")
		})
	}
}

func TestWatcherLiveHandoffRequiresPathsOnlyAndOption(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		event   BackendEvent
	}{
		{"disabled", false, BackendEvent{Path: "/next", Op: BackendOpWrite}},
		{"rename", true, BackendEvent{Path: "/next", Op: BackendOpRename}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := newFakeWatchBackend()
				calls := make(chan WatchBatch, 2)
				release := make(chan struct{})
				releaseOnce := sync.OnceFunc(func() { close(release) })
				callback := func(_ context.Context, batch WatchBatch) error {
					calls <- batch
					if slices.Contains(batch.Paths, "/primary") {
						<-release
					}
					return nil
				}
				var w *Watcher
				var err error
				if tc.enabled {
					w, err = newLiveWatcherWithBackend(0, 0, callback, backend, 32, 4096)
				} else {
					w, err = newWatcherWithBackend(0, 0, callback, backend, 32, 4096)
				}
				require.NoError(t, err)
				w.Start()
				t.Cleanup(func() { releaseOnce(); w.Stop() })
				backend.sendEvent(t, "/primary")
				receiveWatchBatch(t, calls)
				backend.sendBackendEvent(t, tc.event)
				synctest.Wait()
				select {
				case batch := <-calls:
					require.FailNowf(t, "unexpected callback", "%+v", batch)
				default:
				}
				releaseOnce()
				receiveWatchBatch(t, calls)
			})
		})
	}
}

func TestFlushPendingUsesFreedLiveCallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 4)
		primary, secondary := make(chan struct{}), make(chan struct{})
		releasePrimary := sync.OnceFunc(func() { close(primary) })
		releaseSecondary := sync.OnceFunc(func() { close(secondary) })
		w, err := newLiveWatcherWithBackend(0, 0, func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if slices.Contains(batch.Paths, "/primary") {
				<-primary
			}
			if slices.Contains(batch.Paths, "/secondary") {
				<-secondary
			}
			return nil
		}, backend, 32, 4096)
		require.NoError(t, err)
		w.Start()
		t.Cleanup(func() { releasePrimary(); releaseSecondary(); w.Stop() })
		backend.sendEvent(t, "/primary")
		receiveWatchBatch(t, calls)
		backend.sendEvent(t, "/secondary")
		receiveWatchBatch(t, calls)
		w.eventSink.Add(BackendEvent{Path: "/flushed", Op: BackendOpWrite})
		flushed := make(chan error, 1)
		go func() { flushed <- w.FlushPending(t.Context()) }()
		synctest.Wait()
		releaseSecondary()
		assert.Equal(t, []string{"/flushed"}, receiveWatchBatch(t, calls).Paths)
		releasePrimary()
		require.NoError(t, testutil.RequireReceiveWithin(t, flushed, watcherTestTimeout))
	})
}

func TestFlushPathsKeepOrderedScopesSerial(t *testing.T) {
	t.Parallel()
	batch := WatchBatch{Paths: []string{"/project/changed", "/elsewhere/file"}, ReconcileRoots: []string{"/project"}}
	live := splitFlushPaths(&batch)
	assert.Equal(t, []string{"/elsewhere/file"}, live.Paths)
	assert.Equal(t, []string{"/project/changed"}, batch.Paths)
	assert.Equal(t, []string{"/project"}, batch.ReconcileRoots)
}

func TestWatcherDueRetryWaitsForFreshIndependentPaths(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		calls := make(chan WatchBatch, 3)
		started := make(chan struct{})
		release := make(chan struct{})
		backend := newFakeWatchBackend()
		attempt := 0
		w, err := newWatcherWithBackend(0, 20*time.Millisecond, func(_ context.Context, batch WatchBatch) error {
			attempt++
			if attempt == 1 {
				close(started)
				<-release
				return retryScopedWatchError{retry: WatchBatch{ReconcileRoots: []string{"/retry"}}}
			}
			calls <- batch
			return nil
		}, backend, 8, 1000)
		require.NoError(t, err)
		w.Start()
		t.Cleanup(w.Stop)
		backend.sendEvent(t, "/initial")
		<-started
		w.eventSink.Add(BackendEvent{Path: "/fresh/file", Op: BackendOpWrite})
		w.eventSink.pending.AddReconcileRoot("/other")
		close(release)
		first := testutil.RequireReceiveWithin(t, calls, time.Second)
		assert.Equal(t, []string{"/fresh/file"}, first.Paths)
		require.Empty(t, first.ReconcileRoots)
		second := testutil.RequireReceiveWithin(t, calls, time.Second)
		assert.Contains(t, second.ReconcileRoots, "/retry")
		assert.Contains(t, second.ReconcileRoots, "/other")
	})
}

package sync

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

type harnessTimer struct {
	f        func()
	at       time.Time
	fired    bool
	canceled bool
}

type schedulerHarness struct {
	mu          sync.Mutex
	sched       *signalScheduler
	clock       time.Time
	runs        []string
	deferred    []string // runs that happened inside exclusive
	inExclusive bool
	armed       []*harnessTimer
}

func newSchedulerHarness(interval time.Duration) *schedulerHarness {
	h := &schedulerHarness{clock: time.Unix(1_700_000_000, 0)}
	record := func(_ context.Context, id string) {
		h.mu.Lock()
		h.runs = append(h.runs, id)
		if h.inExclusive {
			h.deferred = append(h.deferred, id)
		}
		h.mu.Unlock()
	}
	h.sched = newSignalScheduler(interval, record,
		func(flush func()) {
			h.mu.Lock()
			h.inExclusive = true
			h.mu.Unlock()
			flush()
			h.mu.Lock()
			h.inExclusive = false
			h.mu.Unlock()
		})
	h.sched.now = func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.clock
	}
	h.sched.afterFunc = func(d time.Duration, f func()) func() bool {
		h.mu.Lock()
		ht := &harnessTimer{f: f, at: h.clock.Add(d)}
		h.armed = append(h.armed, ht)
		h.mu.Unlock()
		return func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			if ht.fired || ht.canceled {
				return false
			}
			ht.canceled = true
			return true
		}
	}
	return h
}

func (h *schedulerHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.clock = h.clock.Add(d)
	h.mu.Unlock()
}

func (h *schedulerHarness) runsSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.runs...)
}

func (h *schedulerHarness) deferredSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.deferred...)
}

// armedCount returns the number of pending (not fired, not
// canceled) timers.
func (h *schedulerHarness) armedCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, ht := range h.armed {
		if !ht.fired && !ht.canceled {
			n++
		}
	}
	return n
}

// fireTimer invokes the oldest pending timer callback, simulating
// its expiry regardless of the fake clock.
func (h *schedulerHarness) fireTimer(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	var pending *harnessTimer
	for _, ht := range h.armed {
		if !ht.fired && !ht.canceled {
			pending = ht
			break
		}
	}
	require.NotNil(t, pending, "no timer armed")
	pending.fired = true
	h.mu.Unlock()
	pending.f()
}

// fireNextTimer advances the clock to the earliest pending timer's
// deadline and fires it, as a real timer would.
func (h *schedulerHarness) fireNextTimer(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	var next *harnessTimer
	for _, ht := range h.armed {
		if !ht.fired && !ht.canceled && (next == nil || ht.at.Before(next.at)) {
			next = ht
		}
	}
	require.NotNil(t, next, "no timer armed")
	next.fired = true
	if next.at.After(h.clock) {
		h.clock = next.at
	}
	h.mu.Unlock()
	next.f()
}

func (h *schedulerHarness) elapsed(start time.Time) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clock.Sub(start)
}

func TestSignalSchedulerFirstMarkRunsInline(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "s1")

	assert.Equal(t, []string{"s1"}, h.runsSnapshot(),
		"first mark after quiet should recompute immediately")
	assert.Zero(t, h.armedCount(),
		"inline run should not arm a flush timer")
}

func TestSignalSchedulerDefersWithinIntervalThenFlushes(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "s1")
	require.Len(t, h.runsSnapshot(), 1)

	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	h.sched.tick()
	assert.Len(t, h.runsSnapshot(), 1,
		"mark within interval should defer, not recompute")

	h.advance(8 * time.Second)
	h.sched.tick()
	assert.Len(t, h.runsSnapshot(), 1,
		"tick before the interval elapses should not flush, however quiet")

	h.advance(1 * time.Second)
	h.sched.tick()
	assert.Equal(t, []string{"s1", "s1"}, h.runsSnapshot(),
		"tick once the interval elapses should flush the deferred recompute")

	h.sched.tick()
	assert.Len(t, h.runsSnapshot(), 2,
		"flushed session should not run again")
}

func TestSignalSchedulerContinuousMarksHonorInterval(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	// Simulate a streaming session touching the scheduler every
	// 500ms for 12 seconds, ticking once per second.
	h.sched.markDirty(t.Context(), "s1")
	for i := range 24 {
		h.advance(500 * time.Millisecond)
		h.sched.markDirty(t.Context(), "s1")
		if i%2 == 1 {
			h.sched.tick()
		}
	}
	assert.Len(t, h.runsSnapshot(), 2,
		"continuous writes should recompute once per interval")

	h.advance(10 * time.Second)
	h.sched.tick()
	assert.Len(t, h.runsSnapshot(), 3,
		"trailing flush should run once the interval elapses")
}

// A live session's appends reach the scheduler once per watcher batch, a
// few seconds apart. Each gap is long enough to look like the end of a
// burst, so only the interval may bound the recomputes.
func TestSignalSchedulerBatchedMarksHonorInterval(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "s1")
	// One minute of batches every five seconds, with the flush timer
	// checking every second.
	for second := 1; second <= 60; second++ {
		h.advance(time.Second)
		if second%5 == 0 {
			h.sched.markDirty(t.Context(), "s1")
		}
		h.sched.tick()
	}
	assert.Len(t, h.runsSnapshot(), 7,
		"batched writes should recompute once per interval")
}

func TestSignalSchedulerReportsTimerFlushes(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)
	reports := 0
	h.sched.flushed = func() { reports++ }

	h.sched.markDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	h.sched.tick()
	assert.Zero(t, reports, "a pass that recomputes nothing reports nothing")

	h.advance(10 * time.Second)
	h.sched.tick()
	require.Len(t, h.runsSnapshot(), 2)
	assert.Equal(t, 1, reports, "a deferred recompute must be reported")

	h.advance(10 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	h.sched.flushAllInline(t.Context())
	require.Len(t, h.runsSnapshot(), 4)
	assert.Equal(t, 1, reports,
		"an explicit flush runs under the caller's lock and must not report there")
	h.fireNextTimer(t)
	assert.Equal(t, 2, reports,
		"the next timer pass must report the explicit flush's recompute")
	assert.Zero(t, h.armedCount())

	h.sched.flushAllInline(t.Context())
	assert.Zero(t, h.armedCount(), "a flush that recomputes nothing has nothing to report")
}

// Each deferred session recomputes when its own interval ends, not a
// full interval after whichever timer happened to be pending.
func TestSignalSchedulerFlushesEachSessionAtItsDeadline(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)
	start := h.sched.now()

	h.sched.markDirty(t.Context(), "a") // recomputes at 0s
	h.advance(5 * time.Second)
	h.sched.markDirty(t.Context(), "b") // recomputes at 5s
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "a") // deferred until 10s
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "b") // deferred until 15s

	h.fireNextTimer(t)
	assert.Equal(t, []string{"a", "b", "a"}, h.runsSnapshot())
	assert.Equal(t, 10*time.Second, h.elapsed(start))
	h.fireNextTimer(t)
	assert.Equal(t, []string{"a", "b", "a", "b"}, h.runsSnapshot())
	assert.Equal(t, 15*time.Second, h.elapsed(start),
		"b must recompute when its interval ends")
	assert.Zero(t, h.armedCount())
}

func TestSignalSchedulerEarlierDeadlineMovesTimer(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)
	start := h.sched.now()

	h.sched.markDirty(t.Context(), "b") // recomputes at 0s
	h.advance(5 * time.Second)
	h.sched.markDirty(t.Context(), "a") // recomputes at 5s
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "a") // deferred until 15s
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "b") // deferred until 10s
	require.Equal(t, 1, h.armedCount(), "moving the timer must not stack timers")

	h.fireNextTimer(t)
	assert.Equal(t, []string{"b", "a", "b"}, h.runsSnapshot())
	assert.Equal(t, 10*time.Second, h.elapsed(start))
	h.fireNextTimer(t)
	assert.Equal(t, []string{"b", "a", "b", "a"}, h.runsSnapshot())
	assert.Equal(t, 15*time.Second, h.elapsed(start))
}

func TestSignalSchedulerSessionsIndependent(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "a")
	h.sched.markDirty(t.Context(), "b")

	assert.Equal(t, []string{"a", "b"}, h.runsSnapshot(),
		"distinct sessions should not throttle each other")
}

func TestSignalSchedulerFlushAllRunsEverythingPending(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "a")
	h.sched.markDirty(t.Context(), "b")
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "a")
	h.sched.markDirty(t.Context(), "b")
	require.Len(t, h.runsSnapshot(), 2, "second marks should defer")

	h.sched.flushAll()
	assert.ElementsMatch(t, []string{"a", "b", "a", "b"}, h.runsSnapshot(),
		"flushAll should recompute every pending session")

	h.advance(10 * time.Second)
	h.sched.tick()
	assert.Len(t, h.runsSnapshot(), 4,
		"nothing should remain pending after flushAll")
}

func TestSignalSchedulerTimerArmsOncePerBurstAndRearms(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "s1")
	require.Zero(t, h.armedCount())

	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	require.Equal(t, 1, h.armedCount(),
		"first deferral should arm the flush timer")
	h.sched.markDirty(t.Context(), "s1")
	require.Equal(t, 1, h.armedCount(),
		"further deferrals must not stack timers")

	// Timer fires before the interval has elapsed: nothing flushes,
	// but the timer must re-arm to cover the still-dirty session.
	h.fireTimer(t)
	assert.Len(t, h.runsSnapshot(), 1)
	require.Equal(t, 1, h.armedCount(),
		"early fire with dirty sessions should re-arm")

	h.advance(9 * time.Second)
	h.fireTimer(t)
	assert.Len(t, h.runsSnapshot(), 2,
		"fire after the interval should flush")
	assert.Zero(t, h.armedCount(),
		"no dirty sessions left, timer should stay disarmed")
}

func TestSignalSchedulerStopFlushesAndRunsInlineAfter(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	require.Len(t, h.runsSnapshot(), 1)

	require.Equal(t, 1, h.armedCount(),
		"deferral should have armed the flush timer")
	h.sched.stop()
	assert.Len(t, h.runsSnapshot(), 2,
		"stop should flush pending recomputes")
	assert.Zero(t, h.armedCount(),
		"stop should cancel the pending flush timer")

	h.sched.markDirty(t.Context(), "s1")
	assert.Len(t, h.runsSnapshot(), 3,
		"marks after stop should recompute inline")
	assert.Zero(t, h.armedCount(),
		"stopped scheduler must not arm new timers")

	h.sched.stop() // double-stop must not panic
}

// TestSignalSchedulerStopWaitsForInflightTimerRun guards the
// shutdown ordering Engine.Close relies on: a recompute already
// running on the timer goroutine must finish before stop returns,
// or the owner could close the DB underneath it.
func TestSignalSchedulerStopWaitsForInflightTimerRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var startedOnce sync.Once
		var mu sync.Mutex
		clock := time.Unix(1_700_000_000, 0)
		sched := newSignalScheduler(10*time.Second,
			func(context.Context, string) {},
			func(flush func()) {
				startedOnce.Do(func() { close(started) })
				<-release
				flush()
			},
		)
		sched.now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return clock
		}
		var timerCB func()
		sched.afterFunc = func(_ time.Duration, f func()) func() bool {
			timerCB = f
			return func() bool { return false }
		}

		sched.markDirty(t.Context(), "s1") // leading edge, inline
		sched.markDirty(t.Context(), "s1") // defers and arms the timer
		require.NotNil(t, timerCB, "deferral should arm the flush timer")

		// The timer fires after the interval and the deferred run
		// blocks, simulating a recompute in the middle of DB work.
		mu.Lock()
		clock = clock.Add(10 * time.Second)
		mu.Unlock()
		go timerCB()
		<-started

		stopDone := make(chan struct{})
		go func() {
			sched.stop()
			close(stopDone)
		}()
		synctest.Wait()
		select {
		case <-stopDone:
			require.FailNow(t, "stop must wait for the in-flight timer recompute")
		default:
		}
		close(release)
		synctest.Wait()
		select {
		case <-stopDone:
		default:
			require.FailNow(t, "stop must return once the in-flight recompute finishes")
		}
	})
}

// TestSignalSchedulerFlushAllInlineUsesInlinePath covers the flush
// variant for callers already holding the engine's sync lock: it
// must recompute pending sessions via the inline callback, never
// the deferred (lock-taking) one, and leave the scheduler running.
func TestSignalSchedulerFlushAllInlineUsesInlinePath(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	require.Len(t, h.runsSnapshot(), 1, "second mark should defer")

	h.sched.flushAllInline(t.Context())
	assert.Equal(t, []string{"s1", "s1"}, h.runsSnapshot(),
		"inline flush should recompute every pending session")
	assert.Empty(t, h.deferredSnapshot(),
		"inline flush must not use the deferred path")

	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	assert.Len(t, h.runsSnapshot(), 2,
		"scheduler must keep debouncing after an inline flush")
}

// TestSignalSchedulerRoutesDeferredRunsSeparately pins which runs
// happen inside the exclusive section (timer ticks, flushes) versus
// directly (leading edge, stopped pass-through). The engine takes
// the sync lock only in exclusive, so misrouting either way would
// mean recomputes racing sync writes or a self-deadlock.
func TestSignalSchedulerRoutesDeferredRunsSeparately(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.markDirty(t.Context(), "s1")
	assert.Empty(t, h.deferredSnapshot(),
		"leading-edge run must use the inline path")

	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	h.advance(9 * time.Second)
	h.sched.tick()
	assert.Equal(t, []string{"s1"}, h.deferredSnapshot(),
		"tick flushes must use the deferred path")

	h.advance(1 * time.Second)
	h.sched.markDirty(t.Context(), "s1")
	h.sched.flushAll()
	assert.Equal(t, []string{"s1", "s1"}, h.deferredSnapshot(),
		"flushAll must use the deferred path")

	h.sched.stop()
	h.sched.markDirty(t.Context(), "s1")
	assert.Equal(t, []string{"s1", "s1"}, h.deferredSnapshot(),
		"stopped pass-through marks must stay inline")
	assert.Len(t, h.runsSnapshot(), 4,
		"every mark and flush must still recompute exactly once")
}

// TestDeferredSignalRecomputeSerializesWithSync verifies the engine
// wires deferred recomputes through syncMu: a flush racing an
// in-flight sync must wait for it, so a delayed recompute can never
// read an older message snapshot and then overwrite signals written
// by that sync.
func TestDeferredSignalRecomputeSerializesWithSync(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	e := fx.engine

	// First mark runs inline; the second defers so the flush below
	// has pending work.
	e.signalSched.markDirty(t.Context(), "sess-lock")
	e.signalSched.markDirty(t.Context(), "sess-lock")

	e.syncMu.Lock()
	done := make(chan struct{})
	go func() {
		e.signalSched.flushAll()
		close(done)
	}()
	flushed := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	assert.Never(t, flushed, 100*time.Millisecond, 10*time.Millisecond,
		"deferred recompute must wait for the in-flight sync operation")
	e.syncMu.Unlock()
	require.Eventually(t, flushed, 2*time.Second, 5*time.Millisecond,
		"deferred recompute must run once the sync lock is released")
}

// TestLockedFlushSeesSessionClaimedByBlockedTimer reproduces the
// claim-then-block race: the flush timer fires while a sync holds
// syncMu. The timer must not claim sessions out of the dirty map
// before it can recompute under the lock — otherwise the sync's own
// pre-push flush (flushAllInline in SyncThenRun) sees no pending
// work and pushes stale signal fields.
func TestLockedFlushSeesSessionClaimedByBlockedTimer(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	e := fx.engine

	// Capture the flush timer instead of arming a real one.
	var timerCB func()
	e.signalSched.afterFunc = func(_ time.Duration, f func()) func() bool {
		timerCB = f
		return func() bool { return false }
	}

	path := fx.writeClaudeSession(t, "proj", "sig-race.jsonl", "hello")
	e.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	e.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	e.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")
	require.NotNil(t, timerCB, "deferral should arm the flush timer")

	// The interval has elapsed by the time the timer fires, so its
	// takeDue pass considers the session due.
	e.signalSched.now = func() time.Time {
		return time.Now().Add(signalRecomputeInterval)
	}

	// Observe the timer requesting the existing exclusive section.
	exclusiveEntered := make(chan struct{}, 1)
	exclusive := e.signalSched.exclusive
	e.signalSched.exclusive = func(flush func()) {
		select {
		case exclusiveEntered <- struct{}{}:
		default:
		}
		exclusive(flush)
	}
	// A sync is in progress when the timer fires.
	e.syncMu.Lock()
	timerDone := make(chan struct{})
	go func() {
		timerCB()
		close(timerDone)
	}()
	<-exclusiveEntered

	// The sync now flushes before its push work, as SyncThenRun does.
	e.signalSched.flushAllInline(t.Context())
	seen := secretLeakCount(t, fx, sid)
	e.syncMu.Unlock()

	assert.Equal(t, 2, seen,
		"locked flush must recompute sessions the blocked timer would handle")
	require.Eventually(t, func() bool {
		select {
		case <-timerDone:
			return true
		default:
			return false
		}
	}, 2*time.Second, 5*time.Millisecond, "timer callback must finish")
}

// secretLeakCount reads the session's persisted secret_leak_count
// signal, the observable for whether a recompute has run.
func secretLeakCount(t *testing.T, fx *engineFixture, sessionID string) int {
	t.Helper()
	sess, err := fx.db.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "session %s not found", sessionID)
	return sess.SecretLeakCount
}

func TestWriteIncrementalDebouncesSignalRecompute(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-debounce.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	require.Zero(t, secretLeakCount(t, fx, sid))

	// First incremental append is the session's first mark, so the
	// leading edge recomputes inline and the new secret is counted
	// immediately.
	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"first incremental write should recompute signals inline")

	// A second append inside the debounce interval must defer the
	// recompute: the stored signal stays stale until a flush.
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	assert.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	fx.engine.FlushSignals()
	assert.Equal(t, 2, secretLeakCount(t, fx, sid),
		"flush should persist the deferred recompute")

	// FlushSignals must leave the scheduler running: another write
	// inside the interval defers again instead of running inline.
	fx.appendClaudeMessage(t, path, "key AKIA2PLVWX6QR8ZKN4TJ leaked")
	fx.engine.SyncPaths([]string{path})
	assert.Equal(t, 2, secretLeakCount(t, fx, sid),
		"scheduler must keep debouncing after FlushSignals")
	fx.engine.FlushSignals()
	assert.Equal(t, 3, secretLeakCount(t, fx, sid),
		"third secret must flush, proving the deferral was real")
}

func TestWriteIncrementalRecomputesSignalsWhenCanceledAfterCommit(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-cancel.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	require.Zero(t, secretLeakCount(t, fx, sid))

	// The caller cancels once the append has committed. The file now
	// matches the archive, so no later sync would recompute its signals.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	committed := 0
	fx.engine.incrementalCommittedHook = func(string) {
		committed++
		cancel()
	}
	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	_ = fx.engine.SyncPathsContext(ctx, []string{path})
	require.Equal(t, 1, committed, "the append must reach the incremental write")

	assert.Equal(t, 1, secretLeakCount(t, fx, sid),
		"a committed append must still recompute signals")
}

func TestClaudeAssistantAppendDebouncesSignalRecompute(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "assistant-debounce.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	// Open the debounce window with a user append, then stream an assistant
	// reply. Its findings must be included when the deferred work is flushed.
	fx.appendClaudeMessage(t, path, "continue")
	fx.engine.SyncPaths([]string{path})
	line := testjsonl.NewSessionBuilder().AddClaudeAssistant(
		"2026-06-20T11:00:00Z", "key AKIA7QHWN2DKR4FYPLJM leaked",
	).String()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(line)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	fx.engine.SyncPaths([]string{path})
	assert.Zero(t, secretLeakCount(t, fx, sid), "assistant appends must debounce")
	fx.engine.FlushSignals()
	assert.Equal(t, 1, secretLeakCount(t, fx, sid))
}

// TestSyncThenRunFlushesSignalsBeforeWork mirrors the replica push
// endpoints: work scans SQLite rows while syncMu is held, so any
// deferred signal recompute must be flushed before work runs or the
// push carries stale fields such as secret_leak_count.
func TestSyncThenRunFlushesSignalsBeforeWork(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-flush.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	var seen int
	_, err := fx.engine.SyncThenRun(t.Context(), false, nil,
		func(bool) error {
			seen = secretLeakCount(t, fx, sid)
			return nil
		})
	require.NoError(t, err)
	assert.Equal(t, 2, seen,
		"work must observe flushed signal fields before pushing")
}

// The daemon applies each live watcher batch without follow-up work, every
// few seconds. Such a batch must leave a deferred recompute to the timer, or
// each batch reloads the session's whole history, and the timer pass must
// report the new signals because the batch already reported its change.
func TestWatchBatchLeavesDeferredSignalsToTimer(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &fakeEmitter{}
	fx.engineWithEmitter(t.Context(), em)
	var timerCB func()
	fx.engine.signalSched.afterFunc = func(_ time.Duration, f func()) func() bool {
		timerCB = f
		return func() bool { return false }
	}
	path := fx.writeClaudeSession(t, "proj", "sig-watch.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	apply := func(work func() error) {
		t.Helper()
		_, err := fx.engine.SyncWatchBatchThenRun(t.Context(),
			filewatch.WatchBatch{Paths: []string{path}}, nil, work)
		require.NoError(t, err)
	}

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	apply(nil)
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"the first write recomputes inline")
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	apply(nil)
	assert.Equal(t, 1, secretLeakCount(t, fx, sid),
		"a batch without work must leave the recompute deferred")

	require.NotNil(t, timerCB, "the deferral should arm the flush timer")
	fx.engine.signalSched.now = func() time.Time {
		return time.Now().Add(signalRecomputeInterval)
	}
	reported := len(em.got())
	timerCB()
	assert.Equal(t, 2, secretLeakCount(t, fx, sid))
	assert.Equal(t, []string{"sessions"}, em.got()[reported:],
		"the timer pass must report the recomputed session")

	fx.engine.signalSched.now = time.Now
	fx.appendClaudeMessage(t, path, "continue")
	apply(nil)
	fx.appendClaudeMessage(t, path, "key AKIA2PLVWX6QR8ZKN4TJ leaked")
	apply(nil)
	require.Equal(t, 2, secretLeakCount(t, fx, sid))
	seen := 0
	apply(func() error {
		seen = secretLeakCount(t, fx, sid)
		return nil
	})
	assert.Equal(t, 3, seen, "work must observe settled signal fields")
}

// TestRunExclusiveFlushedFlushesSignalsBeforeWork mirrors the worker-backed
// daemon push path: the sync ran in a worker process, so the push half runs
// through RunExclusiveFlushed and must still observe flushed signal fields.
func TestRunExclusiveFlushedFlushesSignalsBeforeWork(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-flush-excl.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	var seen int
	err := fx.engine.RunExclusiveFlushed(t.Context(), func() error {
		seen = secretLeakCount(t, fx, sid)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, seen,
		"work must observe flushed signal fields before pushing")
}

// A push that settles deferred signals reports nothing itself, so the
// recomputed session must still reach live readers.
func TestExplicitSignalFlushReportsToLiveReaders(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &fakeEmitter{}
	fx.engineWithEmitter(t.Context(), em)
	timers := make(chan func(), 4)
	fx.engine.signalSched.afterFunc = func(_ time.Duration, f func()) func() bool {
		timers <- f
		return func() bool { return true } // no timer here fires on its own
	}
	path := fx.writeClaudeSession(t, "proj", "sig-flush-report.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	<-timers // the deferral's timer, which the flush replaces

	reported := len(em.got())
	require.NoError(t, fx.engine.RunExclusiveFlushed(t.Context(), func() error { return nil }))
	require.Equal(t, 2, secretLeakCount(t, fx, sid))
	assert.Len(t, em.got(), reported, "nothing reports while the push holds the lock")

	var report func()
	select {
	case report = <-timers:
	default:
		require.Fail(t, "the flush should arm a timer to report its recompute")
	}
	report()
	assert.Equal(t, []string{"sessions"}, em.got()[reported:])
}

func TestSettleForPushFlushesSignals(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-flush-settle.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	require.NoError(t, fx.engine.SettleForPush(t.Context()))
	assert.Equal(t, 2, secretLeakCount(t, fx, sid),
		"a push after settling must see flushed signal fields")
}

// A shutdown flush must not wait out a sync that holds the engine lock.
func TestSettleForPushStopsWaitingWhenContextEnds(t *testing.T) {
	fx := newEngineFixture(t)
	held := make(chan struct{})
	release := make(chan struct{})
	releaseLock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseLock)
	exclusive := make(chan error, 1)
	go func() {
		exclusive <- fx.engine.RunExclusive(func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settled := make(chan error, 1)
	go func() { settled <- fx.engine.SettleForPush(ctx) }()
	// Cancel only once SettleForPush waits for the lock, so the test covers
	// abandoning a wait and not the context check before it.
	require.Eventually(t, func() bool {
		return testutil.GoroutineBlockedOnMutexIn("(*Engine).SettleForPush")
	}, 10*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-settled, context.Canceled)

	releaseLock()
	require.NoError(t, <-exclusive)
	require.NoError(t, fx.engine.SettleForPush(t.Context()),
		"the abandoned wait must release the lock")
}

func TestSignalSchedulerRealTimerFlushes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var runs int
		run := func(context.Context, string) {
			mu.Lock()
			runs++
			mu.Unlock()
		}
		sched := newSignalScheduler(
			50*time.Millisecond, run,
			func(flush func()) { flush() },
		)

		sched.markDirty(t.Context(), "s1")
		sched.markDirty(t.Context(), "s1")
		synctest.Sleep(50 * time.Millisecond)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 2, runs,
			"deferred recompute should flush via the real timer")
	})
}

// Friction review before a push takes the engine lock. A canceled push must
// not wait out a sync that holds it, and must not run its work afterwards.
func TestRunExclusiveCtxStopsWaitingWhenContextEnds(t *testing.T) {
	fx := newEngineFixture(t)
	held := make(chan struct{})
	release := make(chan struct{})
	releaseLock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseLock)
	exclusive := make(chan error, 1)
	go func() {
		exclusive <- fx.engine.RunExclusive(func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var ran atomic.Bool
	waited := make(chan error, 1)
	go func() {
		waited <- fx.engine.RunExclusiveCtx(ctx, func() error {
			ran.Store(true)
			return nil
		})
	}()
	require.Eventually(t, func() bool {
		return testutil.GoroutineBlockedOnMutexIn("lockctx.Lock")
	}, 10*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case err := <-waited:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the canceled caller kept waiting for the lock")
	}

	releaseLock()
	require.NoError(t, <-exclusive)
	require.NoError(t, fx.engine.RunExclusiveCtx(t.Context(), func() error { return nil }),
		"the abandoned wait must release the lock")
	assert.False(t, ran.Load(), "the canceled work ran")
}

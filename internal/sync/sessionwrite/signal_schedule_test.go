package sessionwrite

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type harnessTimer struct {
	f        func()
	at       time.Time
	fired    bool
	canceled bool
}

type schedulerHarness struct {
	mu          sync.Mutex
	sched       *SignalScheduler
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
	h.sched = NewSignalScheduler(interval, record,
		func(flush func()) {
			h.mu.Lock()
			h.inExclusive = true
			h.mu.Unlock()
			flush()
			h.mu.Lock()
			h.inExclusive = false
			h.mu.Unlock()
		})
	h.sched.Now = func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.clock
	}
	h.sched.AfterFunc = func(d time.Duration, f func()) func() bool {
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

	h.sched.MarkDirty(t.Context(), "s1")

	assert.Equal(t, []string{"s1"}, h.runsSnapshot(),
		"first mark after quiet should recompute immediately")
	assert.Zero(t, h.armedCount(),
		"inline run should not arm a flush timer")
}

func TestSignalSchedulerDefersWithinIntervalThenFlushes(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.MarkDirty(t.Context(), "s1")
	require.Len(t, h.runsSnapshot(), 1)

	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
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
	h.sched.MarkDirty(t.Context(), "s1")
	for i := range 24 {
		h.advance(500 * time.Millisecond)
		h.sched.MarkDirty(t.Context(), "s1")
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

	h.sched.MarkDirty(t.Context(), "s1")
	// One minute of batches every five seconds, with the flush timer
	// checking every second.
	for second := 1; second <= 60; second++ {
		h.advance(time.Second)
		if second%5 == 0 {
			h.sched.MarkDirty(t.Context(), "s1")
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
	h.sched.Flushed = func() { reports++ }

	h.sched.MarkDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	h.sched.tick()
	assert.Zero(t, reports, "a pass that recomputes nothing reports nothing")

	h.advance(10 * time.Second)
	h.sched.tick()
	require.Len(t, h.runsSnapshot(), 2)
	assert.Equal(t, 1, reports, "a deferred recompute must be reported")

	h.advance(10 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	h.sched.FlushAllInline(t.Context())
	require.Len(t, h.runsSnapshot(), 4)
	assert.Equal(t, 1, reports,
		"an explicit flush runs under the caller's lock and must not report there")
	h.fireNextTimer(t)
	assert.Equal(t, 2, reports,
		"the next timer pass must report the explicit flush's recompute")
	assert.Zero(t, h.armedCount())

	h.sched.FlushAllInline(t.Context())
	assert.Zero(t, h.armedCount(), "a flush that recomputes nothing has nothing to report")
}

// Each deferred session recomputes when its own interval ends, not a
// full interval after whichever timer happened to be pending.
func TestSignalSchedulerFlushesEachSessionAtItsDeadline(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)
	start := h.sched.Now()

	h.sched.MarkDirty(t.Context(), "a") // recomputes at 0s
	h.advance(5 * time.Second)
	h.sched.MarkDirty(t.Context(), "b") // recomputes at 5s
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "a") // deferred until 10s
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "b") // deferred until 15s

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
	start := h.sched.Now()

	h.sched.MarkDirty(t.Context(), "b") // recomputes at 0s
	h.advance(5 * time.Second)
	h.sched.MarkDirty(t.Context(), "a") // recomputes at 5s
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "a") // deferred until 15s
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "b") // deferred until 10s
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

	h.sched.MarkDirty(t.Context(), "a")
	h.sched.MarkDirty(t.Context(), "b")

	assert.Equal(t, []string{"a", "b"}, h.runsSnapshot(),
		"distinct sessions should not throttle each other")
}

func TestSignalSchedulerFlushAllRunsEverythingPending(t *testing.T) {
	t.Parallel()
	h := newSchedulerHarness(10 * time.Second)

	h.sched.MarkDirty(t.Context(), "a")
	h.sched.MarkDirty(t.Context(), "b")
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "a")
	h.sched.MarkDirty(t.Context(), "b")
	require.Len(t, h.runsSnapshot(), 2, "second marks should defer")

	h.sched.FlushAll()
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

	h.sched.MarkDirty(t.Context(), "s1")
	require.Zero(t, h.armedCount())

	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	require.Equal(t, 1, h.armedCount(),
		"first deferral should arm the flush timer")
	h.sched.MarkDirty(t.Context(), "s1")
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

	h.sched.MarkDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	require.Len(t, h.runsSnapshot(), 1)

	require.Equal(t, 1, h.armedCount(),
		"deferral should have armed the flush timer")
	h.sched.Stop()
	assert.Len(t, h.runsSnapshot(), 2,
		"stop should flush pending recomputes")
	assert.Zero(t, h.armedCount(),
		"stop should cancel the pending flush timer")

	h.sched.MarkDirty(t.Context(), "s1")
	assert.Len(t, h.runsSnapshot(), 3,
		"marks after stop should recompute inline")
	assert.Zero(t, h.armedCount(),
		"stopped scheduler must not arm new timers")

	h.sched.Stop() // double-stop must not panic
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
		sched := NewSignalScheduler(10*time.Second,
			func(context.Context, string) {},
			func(flush func()) {
				startedOnce.Do(func() { close(started) })
				<-release
				flush()
			},
		)
		sched.Now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return clock
		}
		var timerCB func()
		sched.AfterFunc = func(_ time.Duration, f func()) func() bool {
			timerCB = f
			return func() bool { return false }
		}

		sched.MarkDirty(t.Context(), "s1") // leading edge, inline
		sched.MarkDirty(t.Context(), "s1") // defers and arms the timer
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
			sched.Stop()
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

	h.sched.MarkDirty(t.Context(), "s1")
	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	require.Len(t, h.runsSnapshot(), 1, "second mark should defer")

	h.sched.FlushAllInline(t.Context())
	assert.Equal(t, []string{"s1", "s1"}, h.runsSnapshot(),
		"inline flush should recompute every pending session")
	assert.Empty(t, h.deferredSnapshot(),
		"inline flush must not use the deferred path")

	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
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

	h.sched.MarkDirty(t.Context(), "s1")
	assert.Empty(t, h.deferredSnapshot(),
		"leading-edge run must use the inline path")

	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	h.advance(9 * time.Second)
	h.sched.tick()
	assert.Equal(t, []string{"s1"}, h.deferredSnapshot(),
		"tick flushes must use the deferred path")

	h.advance(1 * time.Second)
	h.sched.MarkDirty(t.Context(), "s1")
	h.sched.FlushAll()
	assert.Equal(t, []string{"s1", "s1"}, h.deferredSnapshot(),
		"flushAll must use the deferred path")

	h.sched.Stop()
	h.sched.MarkDirty(t.Context(), "s1")
	assert.Equal(t, []string{"s1", "s1"}, h.deferredSnapshot(),
		"stopped pass-through marks must stay inline")
	assert.Len(t, h.runsSnapshot(), 4,
		"every mark and flush must still recompute exactly once")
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
		sched := NewSignalScheduler(
			50*time.Millisecond, run,
			func(flush func()) { flush() },
		)

		sched.MarkDirty(t.Context(), "s1")
		sched.MarkDirty(t.Context(), "s1")
		synctest.Sleep(50 * time.Millisecond)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 2, runs,
			"deferred recompute should flush via the real timer")
	})
}

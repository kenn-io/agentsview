package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/kit/stacktest"
)

// newTestLoop wires a pushLoop with caller-controlled timers.
func newTestLoop(push func(context.Context, pushReason) error) (
	*pushLoop, chan time.Time, chan time.Time,
) {
	return newBatchTestLoop(func(ctx context.Context, reason pushReason, _ *filewatch.WatchBatch) error {
		return push(ctx, reason)
	})
}

func newBatchTestLoop(
	push func(context.Context, pushReason, *filewatch.WatchBatch) error,
) (*pushLoop, chan time.Time, chan time.Time) {
	fire := make(chan time.Time, 1)
	floor := make(chan time.Time, 1)
	l := &pushLoop{
		debounce: time.Minute, // irrelevant; after is stubbed
		dirty:    make(chan struct{}, 1),
		floor:    floor,
		after:    func(time.Duration) <-chan time.Time { return fire },
		push:     push,
	}
	return l, fire, floor
}

func receivePushLoopValue[T any](t *testing.T, values <-chan T) T {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(time.Second):
		stacktest.Dump(t)
		require.FailNow(t, "timed out waiting for push loop value")
		var zero T
		return zero
	}
}

func TestPushLoopBatchCoalescesUnion(t *testing.T) {
	t.Parallel()
	pushed := make(chan *filewatch.WatchBatch, 1)
	loop, fire, _ := newBatchTestLoop(func(
		_ context.Context, _ pushReason, batch *filewatch.WatchBatch,
	) error {
		pushed <- batch
		return nil
	})
	go loop.Run(t.Context())

	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{"/sessions/b", "/sessions/a"}})
	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{"/sessions/a", "/sessions/c"}})
	fire <- time.Now()

	batch := receivePushLoopValue(t, pushed)
	require.NotNil(t, batch)
	assert.Equal(t, []string{"/sessions/a", "/sessions/b", "/sessions/c"}, batch.Paths)
}

func TestPushLoopUnscopedDirtySupersedesPendingBatch(t *testing.T) {
	t.Parallel()
	pushed := make(chan *filewatch.WatchBatch, 1)
	loop, fire, _ := newBatchTestLoop(func(
		_ context.Context, _ pushReason, batch *filewatch.WatchBatch,
	) error {
		pushed <- batch
		return nil
	})
	go loop.Run(t.Context())

	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{"/sessions/changed"}})
	loop.NotifyDirty()
	fire <- time.Now()

	assert.Nil(t, receivePushLoopValue(t, pushed))
}

func TestPushLoopIntervalTaskSupersedesPendingBatchAndLeavesLaterBatchQueued(t *testing.T) {
	t.Parallel()
	type attempt struct {
		reason pushReason
		batch  *filewatch.WatchBatch
	}
	attempts := make(chan attempt, 2)
	intervalStarted := make(chan struct{})
	releaseInterval := make(chan struct{})
	loop, fire, floor := newBatchTestLoop(func(
		_ context.Context, reason pushReason, batch *filewatch.WatchBatch,
	) error {
		attempts <- attempt{reason: reason, batch: batch}
		if reason == reasonInterval {
			close(intervalStarted)
			<-releaseInterval
		}
		return nil
	})
	go loop.Run(t.Context())

	covered := loop.NotifyBatchWithAck(filewatch.WatchBatch{
		Paths: []string{"/sessions/before-interval"},
	})
	floor <- time.Now()

	interval := receivePushLoopValue(t, attempts)
	assert.Equal(t, reasonInterval, interval.reason)
	assert.Nil(t, interval.batch)
	<-intervalStarted

	later := loop.NotifyBatchWithAck(filewatch.WatchBatch{
		Paths: []string{"/sessions/after-interval"},
	})
	close(releaseInterval)
	require.NoError(t, receivePushLoopValue(t, covered))

	fire <- time.Now()
	change := receivePushLoopValue(t, attempts)
	assert.Equal(t, reasonChange, change.reason)
	require.NotNil(t, change.batch)
	assert.Equal(t, []string{"/sessions/after-interval"}, change.batch.Paths)
	require.NoError(t, receivePushLoopValue(t, later))
}

func TestPushLoopFailedIntervalTaskRetriesUnscopedBeforeLaterBatch(t *testing.T) {
	t.Parallel()
	type attempt struct {
		reason pushReason
		batch  *filewatch.WatchBatch
	}
	attempts := make(chan attempt, 3)
	pushCount := 0
	loop, fire, floor := newBatchTestLoop(func(
		_ context.Context, reason pushReason, batch *filewatch.WatchBatch,
	) error {
		pushCount++
		attempts <- attempt{reason: reason, batch: batch}
		if pushCount == 1 {
			return errors.New("target unavailable")
		}
		return nil
	})
	go loop.Run(t.Context())

	covered := loop.NotifyBatchWithAck(filewatch.WatchBatch{
		Paths: []string{"/sessions/before-interval"},
	})
	floor <- time.Now()
	first := receivePushLoopValue(t, attempts)
	assert.Equal(t, reasonInterval, first.reason)
	assert.Nil(t, first.batch)

	later := loop.NotifyBatchWithAck(filewatch.WatchBatch{
		Paths: []string{"/sessions/after-interval"},
	})
	fire <- time.Now()
	retry := receivePushLoopValue(t, attempts)
	assert.Equal(t, reasonInterval, retry.reason)
	assert.Nil(t, retry.batch)
	require.NoError(t, receivePushLoopValue(t, covered))

	fire <- time.Now()
	change := receivePushLoopValue(t, attempts)
	assert.Equal(t, reasonChange, change.reason)
	require.NotNil(t, change.batch)
	assert.Equal(t, []string{"/sessions/after-interval"}, change.batch.Paths)
	require.NoError(t, receivePushLoopValue(t, later))
}

func TestPushLoopFailedBatchRestoresAndMergesConcurrentArrival(t *testing.T) {
	t.Parallel()
	attempts := make(chan *filewatch.WatchBatch, 2)
	releaseFirst := make(chan struct{})
	call := 0
	loop, fire, _ := newBatchTestLoop(func(
		_ context.Context, _ pushReason, batch *filewatch.WatchBatch,
	) error {
		call++
		attempts <- batch
		if call == 1 {
			<-releaseFirst
			return errors.New("target unavailable")
		}
		return nil
	})
	go loop.Run(t.Context())

	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{"/sessions/first"}})
	fire <- time.Now()
	first := receivePushLoopValue(t, attempts)
	require.NotNil(t, first)
	assert.Equal(t, []string{"/sessions/first"}, first.Paths)
	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{"/sessions/second"}})
	close(releaseFirst)
	fire <- time.Now()

	second := receivePushLoopValue(t, attempts)
	require.NotNil(t, second)
	assert.Equal(t, []string{"/sessions/first", "/sessions/second"}, second.Paths)
}

func TestPushLoopOverflowBatchSurvivesRetry(t *testing.T) {
	t.Parallel()
	attempts := make(chan *filewatch.WatchBatch, 2)
	call := 0
	loop, fire, _ := newBatchTestLoop(func(
		_ context.Context, _ pushReason, batch *filewatch.WatchBatch,
	) error {
		call++
		attempts <- batch
		if call == 1 {
			return errors.New("target unavailable")
		}
		return nil
	})
	go loop.Run(t.Context())

	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{
		"/sessions/" + strings.Repeat("x", 2<<20),
	}})
	fire <- time.Now()
	first := receivePushLoopValue(t, attempts)
	assert.Equal(t, &filewatch.WatchBatch{FullSync: true, LostEvents: true, Reasons: 2}, first)
	fire <- time.Now()
	second := receivePushLoopValue(t, attempts)
	assert.Equal(t, &filewatch.WatchBatch{FullSync: true, LostEvents: true, Reasons: 2}, second)
}

func TestPushLoopShutdownFlushClaimsPendingBatch(t *testing.T) {
	t.Parallel()
	type attempt struct {
		reason pushReason
		batch  *filewatch.WatchBatch
	}
	pushed := make(chan attempt, 1)
	loop, _, _ := newBatchTestLoop(func(
		_ context.Context, reason pushReason, batch *filewatch.WatchBatch,
	) error {
		pushed <- attempt{reason: reason, batch: batch}
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	go loop.Run(ctx)
	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{"/sessions/final"}})
	cancel()

	got := receivePushLoopValue(t, pushed)
	assert.Equal(t, reasonShutdown, got.reason)
	require.NotNil(t, got.batch)
	assert.Equal(t, []string{"/sessions/final"}, got.batch.Paths)
}

func TestPushLoopBatchPromotionLogContainsOnlyAggregateReason(t *testing.T) {
	var output bytes.Buffer
	originalWriter := log.Writer()
	originalFlags := log.Flags()
	originalPrefix := log.Prefix()
	log.SetOutput(&output)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(originalWriter)
		log.SetFlags(originalFlags)
		log.SetPrefix(originalPrefix)
	})

	loop, _, _ := newBatchTestLoop(func(
		context.Context, pushReason, *filewatch.WatchBatch,
	) error {
		return nil
	})
	secretPath := "/sessions/private-name-" + strings.Repeat("x", 2<<20)
	loop.NotifyBatch(filewatch.WatchBatch{Paths: []string{secretPath}})

	assert.Contains(t, output.String(), "reason=byte_limit")
	assert.Contains(t, output.String(), "promotion_count=1")
	assert.NotContains(t, output.String(), "private-name")
}

func TestPushLoop_DirtyTriggersOnePush(t *testing.T) {
	t.Parallel()
	pushed := make(chan pushReason, 4)
	l, fire, _ := newTestLoop(func(_ context.Context, r pushReason) error {
		pushed <- r
		return nil
	})
	ctx := t.Context()
	go l.Run(ctx)

	l.NotifyDirty()
	fire <- time.Now()

	select {
	case r := <-pushed:
		assert.Equal(t, reasonChange, r)
	case <-time.After(time.Second):
		require.FailNow(t, "expected a push")
	}
}

func TestPushLoop_BurstCoalesces(t *testing.T) {
	t.Parallel()
	pushed := make(chan pushReason, 8)
	l, fire, _ := newTestLoop(func(_ context.Context, r pushReason) error {
		pushed <- r
		return nil
	})
	ctx := t.Context()
	go l.Run(ctx)

	// Many dirty signals before the timer fires -> one push.
	for range 5 {
		l.NotifyDirty()
	}
	fire <- time.Now()

	select {
	case <-pushed:
	case <-time.After(time.Second):
		require.FailNow(t, "expected a push")
	}
	select {
	case <-pushed:
		require.FailNow(t, "expected exactly one push for a burst")
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the fake timer fired once, so no second push may follow
	}
}

func TestPushLoop_FloorPushesWithoutDirty(t *testing.T) {
	t.Parallel()
	pushed := make(chan pushReason, 4)
	l, _, floor := newTestLoop(func(_ context.Context, r pushReason) error {
		pushed <- r
		return nil
	})
	ctx := t.Context()
	go l.Run(ctx)

	floor <- time.Now()

	select {
	case r := <-pushed:
		assert.Equal(t, reasonInterval, r)
	case <-time.After(time.Second):
		require.FailNow(t, "expected an interval push")
	}
}

func TestPushLoop_ErrorDoesNotStopLoop(t *testing.T) {
	t.Parallel()
	pushed := make(chan pushReason, 4)
	calls := 0
	l, fire, _ := newTestLoop(func(_ context.Context, r pushReason) error {
		calls++
		pushed <- r
		if calls == 1 {
			return errors.New("pg down")
		}
		return nil
	})
	ctx := t.Context()
	go l.Run(ctx)

	l.NotifyDirty()
	fire <- time.Now()
	<-pushed // first (errored); also synchronizes the loop draining fire before the next send

	l.NotifyDirty()
	fire <- time.Now()
	select {
	case <-pushed: // second succeeds -> loop survived the error
	case <-time.After(time.Second):
		require.FailNow(t, "loop did not survive a push error")
	}
}

func TestPushLoop_NotifyDirtyWithAckWaitsForSuccessfulRetry(t *testing.T) {
	t.Parallel()
	attempts := make(chan pushReason, 2)
	pushErr := errors.New("target unavailable")
	call := 0
	l, fire, _ := newTestLoop(func(_ context.Context, reason pushReason) error {
		call++
		attempts <- reason
		if call == 1 {
			return pushErr
		}
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go l.Run(ctx)

	ack := l.NotifyDirtyWithAck()
	fire <- time.Now()
	require.Equal(t, reasonChange, <-attempts)
	select {
	case err := <-ack:
		require.Fail(t, "failed push acknowledged dirty generation", "%v", err)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the failed push must never acknowledge the dirty generation
	}

	// Failure retains the dirty generation and rearms debounce without a
	// second producer notification.
	fire <- time.Now()
	require.Equal(t, reasonChange, <-attempts)
	require.NoError(t, <-ack)
}

func TestPushLoop_NotifyDirtyWithAckIsNonBlockingAndCoalescesWaiters(t *testing.T) {
	t.Parallel()
	l, fire, _ := newTestLoop(func(context.Context, pushReason) error { return nil })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go l.Run(ctx)

	first := l.NotifyDirtyWithAck()
	second := l.NotifyDirtyWithAck()
	assert.NotNil(t, first)
	assert.NotNil(t, second)
	fire <- time.Now()
	require.NoError(t, <-first)
	require.NoError(t, <-second)
}

func TestPushLoop_RunWithWakeQueuesChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(chan struct{}, 1)
		var reasons []pushReason
		loop := &pushLoop{
			debounce: time.Second,
			dirty:    make(chan struct{}, 1),
			floor:    make(chan time.Time),
			after:    time.After,
			push: func(
				_ context.Context, reason pushReason, _ *filewatch.WatchBatch,
			) error {
				reasons = append(reasons, reason)
				return nil
			},
			promotionCounts: make(map[filewatch.WatchBatchPromotionReason]int),
		}
		go loop.RunWithWake(ctx, wake)

		wake <- struct{}{}
		time.Sleep(time.Second)
		synctest.Wait()

		require.Equal(t, []pushReason{reasonChange}, reasons)
	})
}

func TestPushLoop_ConsecutiveFailuresBackOffCappedAndReset(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		start := time.Now()
		var attempts []time.Duration
		calls := 0
		loop := &pushLoop{
			debounce:        10 * time.Second,
			maxRetry:        35 * time.Second,
			dirty:           make(chan struct{}, 1),
			floor:           make(chan time.Time),
			after:           time.After,
			promotionCounts: make(map[filewatch.WatchBatchPromotionReason]int),
			push: func(context.Context, pushReason, *filewatch.WatchBatch) error {
				calls++
				attempts = append(attempts, time.Since(start))
				if calls <= 4 {
					return errors.New("pg down")
				}
				return nil
			},
		}
		go loop.Run(ctx)

		loop.NotifyDirty()
		time.Sleep(12 * time.Second)
		// Dirty signals arriving mid-backoff coalesce without shortening the delay.
		loop.NotifyDirty()
		time.Sleep(103 * time.Second)
		synctest.Wait()

		// Once a push succeeds, subsequent changes return to normal debounce.
		loop.NotifyDirty()
		time.Sleep(10 * time.Second)
		synctest.Wait()

		assert.Equal(t, []time.Duration{
			10 * time.Second,
			20 * time.Second,
			40 * time.Second,
			75 * time.Second,
			110 * time.Second,
			125 * time.Second,
		}, attempts)
	})
}

func TestPushLoop_NewPushLoopWithLabelBackoffAndCap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		start := time.Now()
		var attempts []time.Duration
		calls := 0
		loop, ticker := newPushLoopWithLabel(
			"pg watch",
			30*time.Second,
			15*time.Minute,
			func(context.Context, pushReason, *filewatch.WatchBatch) error {
				calls++
				attempts = append(attempts, time.Since(start))
				if calls <= 7 {
					return errors.New("pg ping failed")
				}
				return nil
			},
		)
		defer ticker.Stop()

		loop.enqueueUnscoped(reasonStartup, nil, false)
		loop.runNextTask(ctx, false)
		go loop.Run(ctx)

		time.Sleep(46 * time.Minute)
		synctest.Wait()

		// Post-recovery dirty uses the 30s debounce again.
		loop.NotifyDirty()
		time.Sleep(30 * time.Second)
		synctest.Wait()

		assert.Equal(t, []time.Duration{
			0,
			30 * time.Second,
			90 * time.Second,
			210 * time.Second,
			450 * time.Second,
			15*time.Minute + 30*time.Second,
			30*time.Minute + 30*time.Second,
			45*time.Minute + 30*time.Second,
			46*time.Minute + 30*time.Second,
		}, attempts)
	})
}

// A push that keeps failing for longer than the floor interval leaves an
// overdue tick buffered. The tick must keep its periodic work queued but wait
// for the retry delay instead of retrying the expensive push at once.
func TestPushLoop_SlowFailureOverdueFloorTickWaitsForRetryDelay(t *testing.T) {
	for _, drainDirty := range []bool{true, false} {
		name := "dirty signal pending"
		if drainDirty {
			name = "only floor tick pending"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				const (
					slowFailure = 50 * time.Second
					interval    = 30 * time.Second
					debounce    = 10 * time.Second
				)
				type attempt struct {
					at     time.Duration
					reason pushReason
					batch  *filewatch.WatchBatch
				}
				start := time.Now()
				var (
					mu       sync.Mutex
					attempts []attempt
				)
				loop, ticker := newPushLoopWithLabel(
					"pg watch", debounce, interval,
					func(_ context.Context, reason pushReason, batch *filewatch.WatchBatch) error {
						mu.Lock()
						attempts = append(attempts, attempt{
							at: time.Since(start), reason: reason, batch: batch,
						})
						count := len(attempts)
						mu.Unlock()
						if count <= 2 {
							time.Sleep(slowFailure)
							return errors.New("pg unreachable")
						}
						return nil
					},
				)
				defer ticker.Stop()

				ack := loop.NotifyDirtyWithAck()
				<-loop.dirty
				loop.enqueueUnscoped(reasonStartup, nil, false)
				// The startup push outlasts the floor interval and fails, so a
				// tick is overdue by the time the loop starts.
				loop.runNextTask(ctx, false)
				if drainDirty {
					<-loop.dirty
				}
				go loop.Run(ctx)

				// The startup failure already used 50s. Floor ticks at 60s and
				// 90s land during the slow retry; neither may shorten the 10s
				// then 20s retry delays. Run until just before the 160s tick.
				time.Sleep(100 * time.Second)
				synctest.Wait()

				mu.Lock()
				recorded := append([]attempt(nil), attempts...)
				mu.Unlock()
				assert.Equal(t, []attempt{
					{at: 0, reason: reasonStartup},
					{at: 60 * time.Second, reason: reasonInterval},
					{at: 130 * time.Second, reason: reasonInterval},
				}, recorded, "retries start only after each full backoff delay")
				require.NoError(t, <-ack,
					"the preserved task still acknowledges its waiter after the retry succeeds")
			})
		})
	}
}

// An overdue floor tick that arrives while a retry delay is pending queues
// unscoped periodic work behind that delay: nothing runs early, and the work
// runs once the delay expires.
func TestPushLoop_FloorTickDuringBackoffQueuesPeriodicWorkUntilRetryDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu       sync.Mutex
			attempts []time.Duration
			reasons  []pushReason
		)
		start := time.Now()
		floor := make(chan time.Time, 1)
		loop := &pushLoop{
			debounce:        10 * time.Second,
			maxRetry:        time.Minute,
			dirty:           make(chan struct{}, 1),
			floor:           floor,
			after:           time.After,
			promotionCounts: make(map[filewatch.WatchBatchPromotionReason]int),
			push: func(_ context.Context, reason pushReason, _ *filewatch.WatchBatch) error {
				mu.Lock()
				attempts = append(attempts, time.Since(start))
				reasons = append(reasons, reason)
				count := len(attempts)
				mu.Unlock()
				if count == 1 {
					return errors.New("pg unreachable")
				}
				return nil
			},
		}

		loop.enqueueUnscoped(reasonStartup, nil, false)
		loop.runNextTask(ctx, false)
		<-loop.dirty
		go loop.Run(ctx)

		snapshot := func() ([]time.Duration, []pushReason) {
			mu.Lock()
			defer mu.Unlock()
			return append([]time.Duration(nil), attempts...), append([]pushReason(nil), reasons...)
		}

		floor <- time.Now()
		synctest.Wait()
		gotAttempts, _ := snapshot()
		assert.Equal(t, []time.Duration{0}, gotAttempts,
			"an overdue floor tick must not retry before the delay expires")
		pending, _ := pushLoopPendingState(loop)
		assert.True(t, pending, "the failed work stays queued behind the delay")

		time.Sleep(9 * time.Second)
		synctest.Wait()
		gotAttempts, _ = snapshot()
		assert.Equal(t, []time.Duration{0}, gotAttempts, "retry delay has not elapsed")

		time.Sleep(time.Second)
		synctest.Wait()
		gotAttempts, gotReasons := snapshot()
		assert.Equal(t, []time.Duration{0, 10 * time.Second}, gotAttempts)
		assert.Equal(t, []pushReason{reasonStartup, reasonInterval}, gotReasons,
			"the periodic work queued by the overdue tick runs at the retry delay")
		pending, _ = pushLoopPendingState(loop)
		assert.False(t, pending, "the successful retry drains the queue")
	})
}

func TestPushWatchFallbackCoverageMarksLoopDirty(t *testing.T) {
	t.Parallel()
	loop, _, _ := newTestLoop(func(context.Context, pushReason) error { return nil })

	require.NoError(t,
		loop.NotifyCoverageDegraded([]string{"/root-a", "/root-a", "/root-b"}))
	pending, waiters := func() (bool, int) {
		return pushLoopPendingState(loop)
	}()
	assert.True(t, pending,
		"coverage degradation must mark the loop dirty for the next push")
	assert.Zero(t, waiters,
		"coverage degradation must not enqueue ack waiters")
}

func TestPushLoop_ShutdownFlushes(t *testing.T) {
	t.Parallel()
	pushed := make(chan pushReason, 4)
	l, _, _ := newTestLoop(func(_ context.Context, r pushReason) error {
		pushed <- r
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	go l.Run(ctx)

	cancel()
	select {
	case r := <-pushed:
		assert.Equal(t, reasonShutdown, r)
	case <-time.After(time.Second):
		require.FailNow(t, "expected a shutdown flush push")
	}
}

func TestPushLoop_ShutdownFlushHonorsTimeout(t *testing.T) {
	t.Parallel()
	gotDeadline := make(chan bool, 1)
	l, _, _ := newTestLoop(func(ctx context.Context, _ pushReason) error {
		_, ok := ctx.Deadline()
		gotDeadline <- ok
		return nil
	})
	l.flushTimeout = time.Second
	ctx, cancel := context.WithCancel(t.Context())
	go l.Run(ctx)
	cancel()

	select {
	case ok := <-gotDeadline:
		if !ok {
			require.FailNow(t, "shutdown flush ctx should carry a deadline when flushTimeout > 0")
		}
	case <-time.After(time.Second):
		require.FailNow(t, "expected a shutdown flush push")
	}
}

func TestPushLoop_FailedRetryCappedAtIntervalWhenDebounceExceedsInterval(t *testing.T) {
	t.Run("preserves change debounce before and after backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			const (
				debounce = time.Hour
				interval = 5 * time.Minute
			)
			start := time.Now()
			var (
				mu       sync.Mutex
				attempts []time.Duration
			)
			loop := &pushLoop{
				debounce:        debounce,
				maxRetry:        interval,
				dirty:           make(chan struct{}, 1),
				floor:           make(chan time.Time),
				after:           time.After,
				promotionCounts: make(map[filewatch.WatchBatchPromotionReason]int),
				push: func(context.Context, pushReason, *filewatch.WatchBatch) error {
					mu.Lock()
					defer mu.Unlock()
					attempts = append(attempts, time.Since(start))
					if len(attempts) <= 2 {
						return errors.New("pg down")
					}
					return nil
				},
			}
			snapshot := func() []time.Duration {
				mu.Lock()
				defer mu.Unlock()
				return append([]time.Duration(nil), attempts...)
			}
			go loop.Run(ctx)

			// First normal change push waits the full 1h debounce.
			loop.NotifyDirty()
			time.Sleep(59 * time.Minute)
			synctest.Wait()
			assert.Empty(t, snapshot(), "normal change push must keep the 1h debounce")

			time.Sleep(time.Minute)
			synctest.Wait()
			assert.Equal(t, []time.Duration{time.Hour}, snapshot())

			// First and second retries cap at the 5m positive periodic interval.
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			assert.Equal(t, []time.Duration{time.Hour, time.Hour + 5*time.Minute}, snapshot())

			time.Sleep(5 * time.Minute)
			synctest.Wait()
			assert.Equal(t, []time.Duration{
				time.Hour,
				time.Hour + 5*time.Minute,
				time.Hour + 10*time.Minute,
			}, snapshot())

			// After recovery, the next normal change push waits the 1h debounce again.
			loop.NotifyDirty()
			time.Sleep(59 * time.Minute)
			synctest.Wait()
			assert.Len(t, snapshot(), 3, "post-recovery change must keep the 1h debounce")

			time.Sleep(time.Minute)
			synctest.Wait()
			assert.Equal(t, []time.Duration{
				time.Hour,
				time.Hour + 5*time.Minute,
				time.Hour + 10*time.Minute,
				2*time.Hour + 10*time.Minute,
			}, snapshot())
		})
	})

	t.Run("newPushLoopWithLabel caps initial and repeated retries at interval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			start := time.Now()
			var (
				mu       sync.Mutex
				attempts []time.Duration
			)
			loop, ticker := newPushLoopWithLabel(
				"pg watch",
				time.Hour,
				5*time.Minute,
				func(context.Context, pushReason, *filewatch.WatchBatch) error {
					mu.Lock()
					defer mu.Unlock()
					attempts = append(attempts, time.Since(start))
					if len(attempts) <= 2 {
						return errors.New("pg down")
					}
					return nil
				},
			)
			defer ticker.Stop()

			loop.enqueueUnscoped(reasonStartup, nil, false)
			loop.runNextTask(ctx, false)
			go loop.Run(ctx)

			time.Sleep(10 * time.Minute)
			synctest.Wait()

			mu.Lock()
			got := append([]time.Duration(nil), attempts...)
			mu.Unlock()
			assert.Equal(t, []time.Duration{
				0,
				5 * time.Minute,
				10 * time.Minute,
			}, got)
		})
	})
}

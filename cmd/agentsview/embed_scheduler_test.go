package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/embedmodel"
	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/vector"
)

// --- fake embedManager ---

// fakeEmbedManager records every TryBuild call and returns scripted
// (started, err) results in order, repeating the last scripted result once
// the script is exhausted (default: started=true, err=nil).
type fakeEmbedManager struct {
	mu      sync.Mutex
	calls   []vector.BuildRequest
	results []fakeTryBuildResult
	paused  bool
}

type fakeTryBuildResult struct {
	started bool
	err     error
}

type blockingEmbedManager struct {
	started     chan struct{}
	startedOnce sync.Once
	release     chan struct{}
	releasedFn  sync.Once
	calls       atomic.Int32
}

func (b *blockingEmbedManager) TryBuild(
	_ context.Context, _ vector.BuildRequest,
) (bool, error) {
	b.calls.Add(1)
	b.startedOnce.Do(func() { close(b.started) })
	<-b.release
	return true, nil
}

func (b *blockingEmbedManager) releaseOnce() {
	b.releasedFn.Do(func() { close(b.release) })
}

func (b *blockingEmbedManager) BuildState() (<-chan struct{}, bool) { return nil, false }

func (f *fakeEmbedManager) BuildState() (<-chan struct{}, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, f.paused
}

func (f *fakeEmbedManager) TryBuild(
	_ context.Context, req vector.BuildRequest,
) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	idx := len(f.calls) - 1
	if idx < len(f.results) {
		r := f.results[idx]
		return r.started, r.err
	}
	if len(f.results) > 0 {
		r := f.results[len(f.results)-1]
		return r.started, r.err
	}
	return true, nil
}

func (f *fakeEmbedManager) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeEmbedManager) callsSnapshot() []vector.BuildRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]vector.BuildRequest(nil), f.calls...)
}

func TestEmbedSchedulerContinuousNotificationsAreEmbedded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mgr := &fakeEmbedManager{}
		s := newEmbedScheduler(mgr, 30*time.Second, 0, false, nil)
		go s.Run(t.Context())
		defer s.Stop()

		for range 6 {
			s.Notify()
			synctest.Sleep(5 * time.Second)
		}
		synctest.Wait()
		assert.Equal(t, 1, mgr.callCount())
	})
}

func TestEmbedSchedulerFollowsOwnBuildImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mgr := &blockingEmbedManager{
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		s := newEmbedScheduler(mgr, 30*time.Second, 0, false, nil)
		go s.Run(t.Context())
		defer s.Stop()
		s.Notify()
		synctest.Sleep(30 * time.Second)
		synctest.Wait()
		<-mgr.started
		s.Notify()
		mgr.releaseOnce()
		synctest.Wait()
		assert.EqualValues(t, 2, mgr.calls.Load())
	})
}

type collisionEmbedManager struct {
	done  chan struct{}
	calls chan struct{}
	busy  atomic.Bool
}

func (m *collisionEmbedManager) TryBuild(_ context.Context, _ vector.BuildRequest) (bool, error) {
	m.calls <- struct{}{}
	return !m.busy.Load(), nil
}

func (m *collisionEmbedManager) BuildState() (<-chan struct{}, bool) {
	if m.busy.Load() {
		return m.done, false
	}
	return nil, false
}

func TestEmbedSchedulerRemembersFinishedBuildBeforeReceivingNotification(t *testing.T) {
	tests := []struct {
		name               string
		runBeforeBuildEnds bool
		fullDirtyQueue     bool
	}{
		{name: "run waits for build", runBeforeBuildEnds: true},
		{name: "run starts after build ends"},
		{name: "full queue when build ends", fullDirtyQueue: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mgr := &collisionEmbedManager{done: make(chan struct{}), calls: make(chan struct{}, 2)}
				s := newEmbedScheduler(mgr, 30*time.Second, 0, false, nil)
				if tt.runBeforeBuildEnds {
					mgr.busy.Store(true)
					go s.Run(t.Context())
					s.Notify()
					synctest.Wait()
				} else {
					if tt.fullDirtyQueue {
						s.Notify()
					}
					mgr.busy.Store(true)
					s.Notify()
				}
				mgr.busy.Store(false)
				close(mgr.done)
				if !tt.runBeforeBuildEnds {
					go s.Run(t.Context())
				}
				defer s.Stop()
				synctest.Wait()
				assert.Len(t, mgr.calls, 1)
			})
		})
	}
}

func TestEmbedSchedulerCollisionWaitsForBuild(t *testing.T) {
	for _, backstop := range []bool{false, true} {
		t.Run(fmt.Sprintf("backstop=%t", backstop), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mgr := &collisionEmbedManager{done: make(chan struct{}), calls: make(chan struct{}, 2)}
				s := newEmbedScheduler(mgr, 30*time.Second, 0, false, nil)
				ticks := make(chan time.Time, 1)
				go s.run(t.Context(), ticks)
				defer s.Stop()
				if !backstop {
					s.Notify()
					synctest.Wait()
				}
				mgr.busy.Store(true)
				if backstop {
					ticks <- time.Now()
				}
				<-mgr.calls
				synctest.Sleep(5 * time.Second)
				mgr.busy.Store(false)
				close(mgr.done)
				synctest.Wait()
				assert.Len(t, mgr.calls, 1)
			})
		})
	}
}

// waitForSchedulerCondition polls cond until it is true or 2s pass, failing
// the test with msg otherwise. Avoids fixed sleeps that would either flake
// under load or slow the suite down needlessly.
func waitForSchedulerCondition(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	waitForSchedulerConditionWithin(t, 2*time.Second, cond, msg)
}

func waitForSchedulerConditionWithin(
	t *testing.T, timeout time.Duration, cond func() bool, msg string,
) {
	t.Helper()
	require.Eventually(t, cond, timeout, time.Millisecond, msg)
}

func TestEmbedSchedulerBurstOfNotifyProducesExactlyOneBuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := &fakeEmbedManager{}
		s := newEmbedScheduler(fake, 20*time.Millisecond, 0, false, nil)

		// Queue the whole burst before Run starts so the test exercises the
		// scheduler's documented pre-reader coalescing without racing the debounce
		// interval on slow or coarsely scheduled runners.
		for range 10 {
			s.Notify()
		}

		go s.Run(t.Context())
		defer s.Stop()

		synctest.Sleep(60 * time.Millisecond)
		assert.Equal(t, 1, fake.callCount(), "a burst of Notify must collapse to one build")
		assert.Equal(t, []vector.BuildRequest{{}}, fake.callsSnapshot())
	})
}

// TestEmbedSchedulerIncludeAutomatedThreadsIntoBuildRequests asserts the
// scheduler's configured include-automated scope rides along on every
// BuildRequest it issues -- both the debounced after-sync path and the
// backstop ticker -- so scheduled builds stay config-authoritative rather
// than silently reverting to includeAutomated=false.
func TestEmbedSchedulerIncludeAutomatedThreadsIntoBuildRequests(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbedManager{}
	s := newEmbedScheduler(fake, 5*time.Millisecond, 20*time.Millisecond, true, nil)

	ctx := t.Context()
	go s.Run(ctx)
	defer s.Stop()

	s.Notify()
	waitForSchedulerCondition(t, func() bool { return fake.callCount() >= 1 },
		"expected a debounced build")

	waitForSchedulerCondition(t, func() bool { return fake.callCount() >= 2 },
		"expected a backstop build")

	for _, req := range fake.callsSnapshot() {
		assert.True(t, req.IncludeAutomated,
			"every scheduler-issued BuildRequest must carry the configured scope")
	}
}

func TestEmbedSchedulerCollisionRetryUsesPauseState(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%t", paused), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &fakeEmbedManager{
					results: []fakeTryBuildResult{{started: false}, {started: true}},
					paused:  paused,
				}
				s := newEmbedScheduler(fake, 15*time.Millisecond, 0, false, nil)
				go s.Run(t.Context())
				defer s.Stop()

				s.Notify()
				synctest.Sleep(15 * time.Millisecond)
				synctest.Wait()
				if paused {
					assert.Equal(t, 1, fake.callCount(),
						"paused retries must wait for the debounce interval")
					synctest.Sleep(15 * time.Millisecond)
					synctest.Wait()
				}
				assert.Equal(t, []vector.BuildRequest{{}, {}}, fake.callsSnapshot())
			})
		})
	}
}

func TestEmbedSchedulerBackstopTickIssuesBackstopBuild(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbedManager{}
	// A very long debounce so only the backstop ticker can fire a build.
	s := newEmbedScheduler(fake, time.Hour, 20*time.Millisecond, false, nil)

	ctx := t.Context()
	go s.Run(ctx)
	defer s.Stop()

	waitForSchedulerCondition(t, func() bool { return fake.callCount() >= 1 },
		"expected a backstop build")
	calls := fake.callsSnapshot()
	require.NotEmpty(t, calls)
	assert.True(t, calls[0].Backstop, "backstop tick must set BuildRequest.Backstop")
}

func TestEmbedSchedulerBuildsHoldIdleWorkLease(t *testing.T) {
	tests := []struct {
		name     string
		debounce time.Duration
		backstop time.Duration
		notify   bool
	}{
		{name: "debounced", debounce: 5 * time.Millisecond, notify: true},
		{name: "backstop", debounce: time.Hour, backstop: 5 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mgr := &blockingEmbedManager{
					started: make(chan struct{}),
					release: make(chan struct{}),
				}
				idled := make(chan struct{})
				tracker := server.NewIdleTracker(50*time.Millisecond, func() { close(idled) })
				s := newEmbedScheduler(
					mgr, tt.debounce, tt.backstop, false, tracker,
				)
				ctx := t.Context()
				go tracker.Run(ctx)
				go s.Run(ctx)
				defer s.Stop()
				defer mgr.releaseOnce()

				if tt.notify {
					s.Notify()
				}
				<-mgr.started
				select {
				case <-idled:
					require.Fail(t, "daemon idled while an embedding build was in flight")
				case <-time.After(200 * time.Millisecond):
				}
				mgr.releaseOnce()
				select {
				case <-idled:
				case <-time.After(2 * time.Second):
					require.Fail(t, "daemon never idled after the embedding build completed")
				}
			})
		})
	}
}

func TestEmbedSchedulerDebouncedBuildRetriesReleaseIdleLease(
	t *testing.T,
) {
	buildErr := errors.New("embedding request rejected")
	for _, tt := range []struct {
		name     string
		retryErr error
	}{
		{name: "fail then succeed"},
		{name: "fail twice", retryErr: buildErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &fakeEmbedManager{results: []fakeTryBuildResult{
					{started: true, err: buildErr},
					{started: true, err: tt.retryErr},
				}}
				idled := make(chan struct{})
				ctx, cancel := context.WithCancel(t.Context())
				tracker := server.NewIdleTracker(15*time.Millisecond, func() {
					close(idled)
					cancel()
				})
				s := newEmbedScheduler(fake, 20*time.Millisecond, 0, false, tracker)
				s.Notify()
				go tracker.Run(ctx)
				go s.Run(ctx)
				defer s.Stop()

				select {
				case <-idled:
				case <-time.After(2 * time.Second):
					require.Fail(t, "daemon never idled after the bounded retry")
				}
				assert.Equal(t, []vector.BuildRequest{{}, {}}, fake.callsSnapshot(),
					"one notification should get one bounded retry")
			})
		})
	}
}

func TestEmbedSchedulerPendingBackstopRetriesBeforeNextTick(
	t *testing.T,
) {
	tests := []struct {
		name   string
		result fakeTryBuildResult
	}{
		{
			name: "failed build",
			result: fakeTryBuildResult{
				started: true, err: errors.New("embedding endpoint unavailable"),
			},
		},
		{name: "colliding build", result: fakeTryBuildResult{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := &fakeEmbedManager{results: []fakeTryBuildResult{
					tt.result,
					{started: true},
				}}
				idled := make(chan struct{})
				ctx, cancel := context.WithCancel(t.Context())
				tracker := server.NewIdleTracker(300*time.Millisecond, func() {
					close(idled)
					cancel()
				})
				s := newEmbedScheduler(
					fake, 200*time.Millisecond, time.Second, false, tracker,
				)
				go s.Run(ctx)
				defer s.Stop()

				waitForSchedulerCondition(t, func() bool { return fake.callCount() >= 1 },
					"expected the initial backstop attempt")
				// Start idle observation only after the deliberately delayed backstop
				// acquires its lease. Otherwise the idle timeout can cancel the test
				// before the first tick when the tick interval is kept well clear of
				// the retry and idle deadlines.
				go tracker.Run(ctx)
				waitForSchedulerConditionWithin(t, 500*time.Millisecond,
					func() bool { return fake.callCount() >= 2 },
					"a pending backstop must retry before the next backstop tick")
				select {
				case <-idled:
				case <-time.After(2 * time.Second):
					require.Fail(t, "daemon never idled after the backstop retry succeeded")
				}
				calls := fake.callsSnapshot()
				require.Len(t, calls, 2)
				assert.True(t, calls[0].Backstop)
				assert.True(t, calls[1].Backstop)
			})
		})
	}
}

func TestEmbedSchedulerRepeatedBackstopFailuresReleaseIdleLease(
	t *testing.T,
) {
	synctest.Test(t, func(t *testing.T) {
		buildErr := errors.New("embedding request rejected")
		fake := &fakeEmbedManager{results: []fakeTryBuildResult{
			{started: true, err: buildErr},
			{started: true, err: buildErr},
		}}
		idled := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		tracker := server.NewIdleTracker(30*time.Millisecond, func() {
			close(idled)
			cancel()
		})
		s := newEmbedScheduler(
			fake, 20*time.Millisecond, 200*time.Millisecond, false, tracker,
		)
		go s.Run(ctx)
		defer s.Stop()

		// Finish the first tick and its retry without letting runner delays
		// advance the clock to a second periodic tick.
		synctest.Sleep(220 * time.Millisecond)
		// Start idle observation after the backstop work; otherwise an idle
		// daemon could reap before the first deliberately delayed test tick.
		go tracker.Run(ctx)
		select {
		case <-idled:
		case <-time.After(150 * time.Millisecond):
			require.Fail(t, "repeated backstop failures retained the idle lease")
		}
		assert.Equal(t, []vector.BuildRequest{{Backstop: true}, {Backstop: true}},
			fake.callsSnapshot(), "one backstop tick should get one bounded retry")
	})
}

func TestEmbedSchedulerNotificationsDoNotRenewPendingRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := &fakeEmbedManager{results: []fakeTryBuildResult{{started: true, err: errors.New("embedding request rejected")}}}
		s := newEmbedScheduler(fake, 30*time.Second, 0, false, nil)
		go s.Run(t.Context())
		defer s.Stop()

		s.Notify()
		synctest.Sleep(30 * time.Second)
		synctest.Wait()
		require.Equal(t, 1, fake.callCount())
		for range 5 {
			s.Notify()
			synctest.Wait()
			synctest.Sleep(5 * time.Second)
		}
		synctest.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Equal(t, 2, fake.callCount())
		synctest.Sleep(30 * time.Second)
		synctest.Wait()
		assert.Equal(t, 2, fake.callCount())
	})
}

func TestEmbedSchedulerMissingLocalModelWaitsForNewWork(t *testing.T) {
	missingModel := fmt.Errorf("prepare: %w", errLocalModelMissing)
	t.Run("one attempt per signal and one log line", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLogOutput(t)
			fake := &fakeEmbedManager{results: []fakeTryBuildResult{
				{started: true, err: missingModel},
				{started: true, err: missingModel},
				{started: true, err: missingModel},
				{started: true},
				{started: true, err: missingModel},
			}}
			ticks := make(chan time.Time, 1)
			s := newEmbedScheduler(fake, 30*time.Second, 0, false, nil)
			go s.run(t.Context(), ticks)
			defer s.Stop()

			s.Notify()
			synctest.Sleep(10 * time.Minute)
			synctest.Wait()
			assert.Equal(t, 1, fake.callCount(), "a missing model must not retry on its own")

			s.Notify()
			synctest.Sleep(30 * time.Second)
			synctest.Wait()
			ticks <- time.Now()
			synctest.Sleep(10 * time.Minute)
			synctest.Wait()
			assert.Equal(t, 3, fake.callCount(), "each notification or tick gets one attempt")
			assert.Equal(t, 1, strings.Count(logs.String(), errLocalModelMissing.Error()),
				"repeated attempts log the missing model error once")

			s.Notify()
			synctest.Sleep(30 * time.Second)
			synctest.Wait()
			s.Notify()
			synctest.Sleep(30 * time.Second)
			synctest.Wait()
			assert.Equal(t, 5, fake.callCount())
			assert.Equal(t, 2, strings.Count(logs.String(), errLocalModelMissing.Error()),
				"a successful build re-arms the missing model log")
		})
	})
	t.Run("releases the idle lease", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEmbedManager{results: []fakeTryBuildResult{{started: true, err: missingModel}}}
			idled := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			tracker := server.NewIdleTracker(time.Minute, func() {
				close(idled)
				cancel()
			})
			s := newEmbedScheduler(fake, 30*time.Second, 0, false, tracker)
			s.Notify()
			go tracker.Run(ctx)
			go s.Run(ctx)
			defer s.Stop()

			select {
			case <-idled:
			case <-time.After(2 * time.Minute):
				require.Fail(t, "daemon never idled after a missing model")
			}
			assert.Equal(t, 1, fake.callCount())
		})
	})
}

func TestEmbedSchedulerLaterBackstopStartsFreshLifecycle(t *testing.T) {
	t.Parallel()
	buildErr := errors.New("embedding request rejected")
	fake := &fakeEmbedManager{results: []fakeTryBuildResult{
		{started: true, err: buildErr},
		{started: true, err: buildErr},
		{started: true},
	}}
	ticks := make(chan time.Time, 1)
	s := newEmbedScheduler(fake, 200*time.Millisecond, 0, false, nil)
	go s.run(t.Context(), ticks)
	defer s.Stop()

	ticks <- time.Now()
	waitForSchedulerCondition(t, func() bool { return fake.callCount() >= 1 },
		"expected the first backstop attempt")
	ticks <- time.Now()
	waitForSchedulerCondition(t, func() bool { return fake.callCount() >= 2 },
		"expected exactly one bounded retry")
	assert.Equal(t, 2, fake.callCount(),
		"a tick during the retry lifecycle must be coalesced")

	ticks <- time.Now()
	waitForSchedulerCondition(t, func() bool { return fake.callCount() >= 3 },
		"a later backstop tick must start a fresh lifecycle")
	assert.Equal(t, []vector.BuildRequest{
		{Backstop: true}, {Backstop: true}, {Backstop: true},
	}, fake.callsSnapshot())
}

func TestEmbedSchedulerExhaustedBackstopCarriesIntoNextNotification(
	t *testing.T,
) {
	for _, deferOnBattery := range []bool{false, true} {
		t.Run(fmt.Sprintf("battery_backstop=%t", deferOnBattery), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				buildErr := errors.New("embedding request rejected")
				fake := &fakeEmbedManager{results: []fakeTryBuildResult{
					{started: true, err: buildErr},
					{started: true, err: buildErr},
					{started: true},
				}}
				s := newEmbedScheduler(
					fake, 20*time.Millisecond, 200*time.Millisecond, false, nil,
				)
				var battery atomic.Bool
				s.onBattery = battery.Load
				s.batteryDeferredPath = filepath.Join(t.TempDir(), "deferred")
				go s.Run(t.Context())
				defer s.Stop()

				// Finish the failed tick and its retry before the next periodic tick.
				synctest.Sleep(250 * time.Millisecond)
				require.Equal(t, 2, fake.callCount(),
					"expected the failed backstop and its bounded retry")
				if deferOnBattery {
					battery.Store(true)
					synctest.Sleep(151 * time.Millisecond)
					synctest.Wait()
					require.FileExists(t, s.batteryDeferredPath)
					battery.Store(false)
				}
				s.Notify()
				synctest.Sleep(20 * time.Millisecond)

				assert.Equal(t, []vector.BuildRequest{
					{Backstop: true}, {Backstop: true}, {Backstop: true},
				}, fake.callsSnapshot(),
					"retry exhaustion must preserve full-reconciliation intent")
			})
		})
	}
}

// A backstop that collides with another build retries with its full-reconciliation intent.
func TestEmbedSchedulerDroppedBackstopRetriesAfterCollision(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fake := &fakeEmbedManager{
			results: []fakeTryBuildResult{
				{started: false, err: nil}, // the backstop tick collides with a build elsewhere
				{started: true, err: nil},  // the automatic retry recovers it
			},
		}
		s := newEmbedScheduler(fake, 10*time.Millisecond, 500*time.Millisecond, false, nil)
		go s.Run(t.Context())
		defer s.Stop()

		synctest.Sleep(500 * time.Millisecond)

		// Let the automatic retry finish without a new notification, keeping
		// the clock before the next periodic backstop tick.
		synctest.Sleep(50 * time.Millisecond)

		calls := fake.callsSnapshot()
		require.Len(t, calls, 2, "the dropped backstop must be retried exactly once, not repeatedly")
		assert.True(t, calls[0].Backstop, "the original (dropped) backstop tick request")
		assert.True(t, calls[1].Backstop,
			"the retry must carry the pending backstop forward")

		// Once the recovered build actually succeeded, the pending flag must
		// clear: a further, unrelated debounced build must not keep carrying
		// Backstop: true forever.
		s.Notify()
		synctest.Sleep(50 * time.Millisecond)

		calls = fake.callsSnapshot()
		require.Len(t, calls, 3)
		assert.False(t, calls[2].Backstop,
			"the recovered backstop must not leak into a later unrelated debounced build")
	})
}

// TestEmbedSchedulerBackstopTickStartedButFailedKeepsPendingBackstop is the
// fix-5 regression test: a backstop tick whose TryBuild call actually started
// but then returned an error must not clear pendingBackstop -- the
// reconciliation it carried never completed, so it must be retried on the
// very next debounced build rather than silently deferred to the next
// backstop interval (24h in production).
func TestEmbedSchedulerBackstopTickStartedButFailedKeepsPendingBackstop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		buildErr := errors.New("embeddings endpoint unreachable")
		fake := &fakeEmbedManager{
			results: []fakeTryBuildResult{
				{started: true, err: buildErr}, // the backstop tick starts but fails
				{started: true, err: nil},      // the following debounced build recovers it
			},
		}
		s := newEmbedScheduler(fake, 10*time.Millisecond, 500*time.Millisecond, false, nil)
		go s.Run(t.Context())
		defer s.Stop()

		synctest.Sleep(500 * time.Millisecond)
		require.Equal(t, 1, fake.callCount(), "expected the backstop tick to fail")

		// Let the automatic retry finish without a new notification, keeping
		// the clock before the next periodic backstop tick.
		synctest.Sleep(50 * time.Millisecond)

		calls := fake.callsSnapshot()
		require.Len(t, calls, 2, "the failed backstop must be retried exactly once, not repeatedly")
		assert.True(t, calls[0].Backstop, "the original (started-but-failed) backstop tick request")
		assert.True(t, calls[1].Backstop,
			"the debounced build must carry the failed backstop forward instead of dropping it")

		// Once the recovered build actually succeeded, the pending flag must
		// clear: a further, unrelated debounced build must not keep carrying
		// Backstop: true forever.
		s.Notify()
		synctest.Sleep(50 * time.Millisecond)

		calls = fake.callsSnapshot()
		require.Len(t, calls, 3)
		assert.False(t, calls[2].Backstop,
			"the recovered backstop must not leak into a later unrelated debounced build")
	})
}

// TestEmbedSchedulerDebouncedBuildStartedButFailedKeepsPendingBackstop is the
// regression test for the retry path: a retry that starts but fails must
// keep the pending backstop until a later build succeeds.
func TestEmbedSchedulerFollowUpBuildStartedButFailedKeepsPendingBackstop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		buildErr := errors.New("embeddings endpoint unreachable")
		fake := &fakeEmbedManager{
			results: []fakeTryBuildResult{
				{started: false, err: nil},     // the backstop tick collides with a build elsewhere
				{started: true, err: buildErr}, // the automatic retry starts but fails
				{started: true, err: nil},      // a further debounced build finally succeeds
			},
		}
		s := newEmbedScheduler(fake, 10*time.Millisecond, 500*time.Millisecond, false, nil)
		go s.Run(t.Context())
		defer s.Stop()

		synctest.Sleep(500 * time.Millisecond)

		// Both retries are automatic. Extra notifications could arrive after
		// recovery and trigger an unrelated build. Advance past the retries,
		// but stop before the next periodic backstop tick.
		synctest.Sleep(50 * time.Millisecond)

		calls := fake.callsSnapshot()
		require.Len(t, calls, 3)
		assert.True(t, calls[0].Backstop, "the original (dropped) backstop tick request")
		assert.True(t, calls[1].Backstop, "the recovering (started-but-failed) debounced build")
		assert.True(t, calls[2].Backstop,
			"a started-but-failed build must not clear pendingBackstop: the retry must still carry it")
	})
}

func TestEmbedSchedulerStopTerminatesRun(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbedManager{}
	s := newEmbedScheduler(fake, time.Hour, 0, false, nil)

	go s.Run(t.Context())

	// Stop blocks until Run has actually exited, so its returning at all
	// (within a generous timeout) is the proof Run terminated.
	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Stop did not return; Run likely never terminated")
	}
}

func TestEmbedSchedulerNotifyNeverBlocksWithoutAReader(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbedManager{}
	s := newEmbedScheduler(fake, time.Hour, 0, false, nil)

	done := make(chan struct{})
	go func() {
		for range 100 {
			s.Notify()
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Notify blocked with no Run consuming dirty")
	}
}

// --- embedding sync emitter ---

type recordingEmitter struct {
	mu     sync.Mutex
	scopes []string
}

func (e *recordingEmitter) Emit(scope string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.scopes = append(e.scopes, scope)
}

func (e *recordingEmitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.scopes)
}

func TestEmbeddingSyncEmitterForwardsThenNotifiesBothStores(t *testing.T) {
	t.Parallel()
	primary := &recordingEmitter{}
	var notifications []bool
	wrapEmbeddingSyncEmitter(primary, func(recall bool) {
		assert.Equal(t, []string{"sessions"}, primary.scopes)
		notifications = append(notifications, recall)
	}).Emit("sessions")
	assert.Equal(t, []bool{false, true}, notifications)
}

func TestLiveVectorServingNotify(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("run_after_sync=%t", enabled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, err := config.Default()
				require.NoError(t, err)
				cfg.Vector.Embed.RunAfterSync = new(enabled)
				fake := &fakeEmbedManager{}
				scheduler := newEmbedScheduler(fake, time.Millisecond, 0, false, nil)
				go scheduler.Run(t.Context())
				defer scheduler.Stop()
				recalls := 0
				owner := &liveVectorServing{cfg: cfg, serving: vectorServing{
					Scheduler: scheduler, RecallMutationNotify: func() { recalls++ },
				}}
				owner.Notify(false)
				synctest.Sleep(2 * time.Millisecond)
				if enabled {
					assert.Equal(t, 1, fake.callCount())
				} else {
					assert.Zero(t, fake.callCount())
				}
				assert.Zero(t, recalls)
				owner.Notify(true)
				synctest.Sleep(2 * time.Millisecond)
				assert.Equal(t, 1, recalls)
				if enabled {
					assert.Equal(t, 1, fake.callCount())
				} else {
					assert.Zero(t, fake.callCount())
				}
			})
		})
	}
}

var _ db.ProjectConceptSearcher = searcherAdapter{}

// --- searcherAdapter error taxonomy ---

func TestTranslateSearchErrorMapsVectorErrorsToSemanticUnavailable(t *testing.T) {
	t.Run("no active generation", func(t *testing.T) {
		err := translateSearchError(vector.ErrNoActiveGeneration)
		assert.ErrorIs(t, err, db.ErrSemanticUnavailable)
	})
	t.Run("building", func(t *testing.T) {
		err := translateSearchError(&vector.BuildingError{Percent: 62})
		require.ErrorIs(t, err, db.ErrSemanticUnavailable)
		unavailable, ok := errors.AsType[*db.SemanticUnavailableError](err)
		require.True(t, ok)
		assert.Equal(t, "index is building: 62% complete", unavailable.Reason)
	})
	t.Run("other error passes through", func(t *testing.T) {
		boom := errors.New("boom")
		assert.Same(t, boom, translateSearchError(boom))
	})
	t.Run("local model failures keep logs out of search notes", func(t *testing.T) {
		old := localEmbeddingEndpoint
		t.Cleanup(func() { localEmbeddingEndpoint = old })
		localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
			return "", errors.New("startup failed; log /example:\nserver output")
		}
		_, discoveryErr := resolveLocalEmbeddings(t.Context(), embedlocal.Granite30MModel, config.VectorEmbeddingsServerConfig{}, embedconfig.RoleQuery, nil, nil)
		installErr := queryInstallError(t.Context(), errors.New("install lock failed"))
		for _, cause := range []error{discoveryErr, installErr} {
			got := translateSearchError(&vector.QueryEncodeError{Err: cause})
			require.ErrorIs(t, got, db.ErrSemanticTransient)
			assert.ErrorIs(t, got, cause)
		}
	})
	t.Run("query encode failure maps to semantic transient, not unavailable", func(t *testing.T) {
		queryErr := &vector.QueryEncodeError{Err: errors.New("dial tcp: connection refused")}
		got := translateSearchError(queryErr)
		require.ErrorIs(t, got, db.ErrSemanticTransient)
		require.NotErrorIs(t, got, db.ErrSemanticUnavailable,
			"a query-time endpoint failure must not read as semantic search being disabled")
		assert.Contains(t, got.Error(), "connection refused")
	})
	t.Run("query encode failure preserves the underlying cause chain", func(t *testing.T) {
		queryErr := &vector.QueryEncodeError{
			Err: fmt.Errorf("encoding query: %w", context.Canceled),
		}
		got := translateSearchError(queryErr)
		require.ErrorIs(t, got, db.ErrSemanticTransient)
		assert.ErrorIs(t, got, context.Canceled,
			"context errors must stay matchable so cancellation handling still fires")
	})
	t.Run("mirror version mismatch maps to semantic unavailable with rebuild message", func(t *testing.T) {
		got := translateSearchError(
			fmt.Errorf("checking embedding index staleness: %w", vector.ErrMirrorVersionMismatch))
		require.ErrorIs(t, got, db.ErrSemanticUnavailable)
		unavailable, ok := errors.AsType[*db.SemanticUnavailableError](got)
		require.True(t, ok)
		assert.Contains(t, unavailable.Reason, "embeddings build")
	})
}

func TestTranslateRecallSearchErrorUsesRecallRemediation(t *testing.T) {
	t.Run("mirror version mismatch", func(t *testing.T) {
		err := translateRecallSearchError(vector.ErrMirrorVersionMismatch)

		require.ErrorIs(t, err, db.ErrSemanticUnavailable)
		assert.Contains(t, err.Error(), "embeddings build --store recall")
	})
	t.Run("building", func(t *testing.T) {
		err := translateRecallSearchError(&vector.BuildingError{Percent: 37})

		require.ErrorIs(t, err, db.ErrSemanticUnavailable)
		assert.Contains(t, err.Error(), "recall index is building: 37% complete")
		assert.NotContains(t, err.Error(), "agentsview index embeddings build",
			"an in-progress Recall build should not recommend another store build")
	})
}

func TestRecallSearcherNoActiveGenerationNamesRecallBuild(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	cfg := vectorTestConfig(dataDir)
	ix, err := vector.OpenSpec(
		t.Context(), cfg.Vector.ResolvedDBPath(dataDir),
		vector.RecallIndexSpec(), false, cfg.Vector.Embeddings.MaxInputChars,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	searcher := recallSearcherAdapter{ix: ix, database: database, cfg: cfg}

	_, _, _, err = searcher.SearchRecall(t.Context(), "database pool", 5)

	require.Error(t, err)
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), "embeddings build --store recall")
}

// TestSearcherAdapterVersionMismatchedIndexReturnsSemanticUnavailable is the
// adapter-level regression test for the mirror version gate: a
// searcherAdapter over a read-only vectors.db written by a different mirror
// schema version must return an error matching db.ErrSemanticUnavailable and
// mentioning the rebuild remediation — not a raw SQL error or a wrong
// staleness verdict from StaleActive querying an incompatible mirror.
func TestSearcherAdapterVersionMismatchedIndexReturnsSemanticUnavailable(t *testing.T) {
	dataDir := t.TempDir()
	cfg := vectorTestConfig(dataDir)
	path := cfg.Vector.ResolvedDBPath(dataDir)

	// Create a current vectors.db, then restamp it as written by the
	// previous mirror schema version, simulating a file left behind by an
	// older agentsview build.
	seed, err := vector.Open(t.Context(), path, false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	require.NoError(t, seed.Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `UPDATE vector_meta SET value = '2' WHERE key = 'mirror_schema_version'`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	ix, err := vector.Open(t.Context(), path, true, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err, "read-only Open must succeed against a mismatched vectors.db")
	defer ix.Close()

	enc, err := newVectorQueryEncoder(cfg.Vector.Embeddings, "")
	require.NoError(t, err)
	adapter := newSearcherAdapter(ix, enc.Encode, vectorSpace(
		cfg.Vector.Embeddings, vectorGeneration(cfg.Vector.Embeddings),
	))

	_, err = dbtest.SemanticSearch(t.Context(), adapter, "any query", 5)
	require.Error(t, err)
	require.ErrorIs(t, err, db.ErrSemanticUnavailable,
		"a version-mismatched index must surface the semantic-unavailable taxonomy")
	assert.Contains(t, err.Error(), "embeddings build",
		"the error must tell the user to rebuild the index")
}

func TestHybridFallbackBeforeFirstBuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	cfg := vectorTestConfig(dir)
	ix, err := vector.Open(t.Context(), cfg.Vector.ResolvedDBPath(dir), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	database.SetVectorSearcher(newSearcherAdapter(ix, fakePushEncoder(), generationSpace(kitvec.Generation{Model: "test", Dimensions: 4})))

	page, err := service.NewDirectBackend(database, nil).SearchContent(t.Context(), service.ContentSearchRequest{Pattern: "needle", Mode: "hybrid", KeywordFallback: true})
	require.NoError(t, err)
	assert.Equal(t, "hybrid_keyword", page.EffectiveMode)
	assert.Contains(t, page.Note, "not been built")
	assert.Contains(t, page.Note, "agentsview index embeddings build")
	assert.NotContains(t, page.Note, "Turn on")
}

func TestSearcherAdapterStaleIndexSuggestsAutomaticRebuild(t *testing.T) {
	ctx := t.Context()
	cfg := enabledVectorConfig(t)
	ix, err := vector.Open(ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	gen := kitvec.Generation{Model: "old-model", Dimensions: 4}
	_, err = ix.Build(ctx, testPushUnitSource(), fakePushEncoder(), gen, vector.BuildOptions{})
	require.NoError(t, err)
	adapter := newSearcherAdapter(ix, fakePushEncoder(), generationSpace(kitvec.Generation{Model: "new-model", Dimensions: 4}))
	_, _, err = adapter.PrepareSemanticSearch(ctx, "query")
	require.ErrorContains(t, err, "if it isn't rebuilding automatically, run 'agentsview index embeddings build'")

	_, err = ix.EnsureGeneration(ctx, kitvec.Generation{Model: "new-model", Dimensions: 4}, sqlitevec.StateBuilding)
	require.NoError(t, err)
	_, _, err = adapter.PrepareSemanticSearch(ctx, "query")
	require.ErrorContains(t, err, "index is building: 0% complete")
	require.ErrorContains(t, err, "if it isn't rebuilding automatically, run 'agentsview index embeddings build'")

	err = staleIndexError(ctx, ix, adapter.space, translateRecallSearchError,
		"if it isn't rebuilding automatically, run 'agentsview index embeddings build --store recall'")
	require.ErrorContains(t, err, "recall index is building: 0% complete")
	require.ErrorContains(t, err, "if it isn't rebuilding automatically, run 'agentsview index embeddings build --store recall'")
}

func TestSearcherAdapterProjectConceptKeepsWindowAcrossWrites(t *testing.T) {
	ctx := t.Context()
	cfg := enabledVectorConfig(t)
	ix, err := vector.Open(ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	gen := kitvec.Generation{Model: "fake-model", Dimensions: 4}
	vectors := map[string][]float32{"query": {1, 0, 0, 0}, "best": {1, 0, 0, 0}, "first": {1, 0.2, 0, 0}, "second": {1, 0.5, 0, 0}}
	enc := func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i, text := range texts {
			out[i] = vectors[text]
		}
		return out, nil
	}
	source := fakePushUnitSource{units: []db.EmbeddableUnit{
		{SessionID: "first", Kind: "user", SourceUUID: "u1", Content: "first"},
		{SessionID: "second", Kind: "user", SourceUUID: "u2", Content: "second"},
	}}
	_, err = ix.Build(ctx, source, enc, gen, vector.BuildOptions{})
	require.NoError(t, err)
	adapter := newSearcherAdapter(ix, enc, generationSpace(gen))
	search, _, err := adapter.PrepareProjectConceptSearch(ctx, "query")
	require.NoError(t, err)
	first, _, err := search(ctx, 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	assert.Equal(t, "first", first[0].SessionID)

	source.units = append(source.units, db.EmbeddableUnit{SessionID: "new", Kind: "user", SourceUUID: "u3", Content: "best"})
	_, err = ix.Build(ctx, source, enc, gen, vector.BuildOptions{})
	require.NoError(t, err)
	kept, _, err := search(ctx, 2)
	require.NoError(t, err)
	require.Len(t, kept, 2)
	assert.Equal(t, []string{"first", "second"}, []string{kept[0].SessionID, kept[1].SessionID})
}

func TestSearcherAdapterActivityCandidateExpansion(t *testing.T) {
	cfg := enabledVectorConfig(t)
	ix, err := vector.Open(t.Context(), cfg.Vector.ResolvedDBPath(cfg.DataDir), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	gen := kitvec.Generation{Model: "fake-model", Dimensions: 4}
	_, err = ix.Build(t.Context(), testPushUnitSource(), fakePushEncoder(), gen, vector.BuildOptions{})
	require.NoError(t, err)
	encodes := 0
	adapter := newSearcherAdapter(ix, func(ctx context.Context, texts []string) ([][]float32, error) {
		encodes++
		assert.Equal(t, []string{"query"}, texts)
		return fakePushEncoder()(ctx, texts)
	}, generationSpace(gen))
	search, _, err := adapter.PrepareSemanticSearch(t.Context(), "query")
	require.NoError(t, err)
	_, exhausted, err := search(t.Context(), 200)
	require.NoError(t, err)
	assert.True(t, exhausted)
	t.Run("engine ceiling", func(t *testing.T) {
		encodes = 0
		hits, err := db.SelectSurvivingVectorHits(t.Context(), db.ContentSearchFilter{
			Pattern: "query", Limit: 4, ExcludeActiveSince: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		}, adapter, 5000, func(_ context.Context, _ db.ContentSearchFilter, ids []string) (map[string]bool, error) {
			allowed := make(map[string]bool, len(ids))
			for _, id := range ids {
				allowed[id] = false
			}
			return allowed, nil
		})
		require.NoError(t, err)
		assert.Empty(t, hits)
		assert.Equal(t, 1, encodes)
	})
}

func TestSearcherAdapterSemanticReadinessCoverageAndCompatibility(t *testing.T) {
	cfg := enabledVectorConfig(t)
	path := cfg.Vector.ResolvedDBPath(cfg.DataDir)
	ix, err := vector.Open(t.Context(), path, false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	gen := kitvec.Generation{Model: "fake-model", Dimensions: 4}
	_, err = ix.Build(
		t.Context(), testPushUnitSource(), fakePushEncoder(), gen, vector.BuildOptions{},
	)
	require.NoError(t, err)
	adapter := newSearcherAdapter(ix, fakePushEncoder(), generationSpace(gen))

	ready, err := adapter.SemanticReadiness(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "ready", ready.State)
	assert.EqualValues(t, 3, ready.Embedded)
	assert.Zero(t, ready.Missing)

	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `DELETE FROM message_vectors_stamps WHERE rowid IN (SELECT rowid FROM message_vectors_stamps LIMIT 1)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	partial, err := adapter.SemanticReadiness(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "partial", partial.State)
	assert.Equal(t, "index_incomplete", partial.Reason)
	assert.EqualValues(t, 2, partial.Embedded)
	assert.EqualValues(t, 1, partial.Missing)

	mismatched := newSearcherAdapter(ix, fakePushEncoder(), generationSpace(kitvec.Generation{
		Model: "different-model", Dimensions: 4,
	}))
	status, err := mismatched.SemanticReadiness(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "unavailable", status.State)
	assert.Equal(t, "configuration_mismatch", status.Reason)
}

func TestSearcherAdapterServesBuiltGenerationBesideOlderModel(t *testing.T) {
	ctx := t.Context()
	ix, err := vector.Open(ctx, filepath.Join(t.TempDir(), "vectors.db"), false, 4000)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	nomic := kitvec.Generation{Model: embedlocal.TextModel, Dimensions: 4}
	granite := kitvec.Generation{Model: embedlocal.Granite30MModel, Dimensions: 4}
	_, err = ix.Build(ctx, testPushUnitSource(), fakePushEncoder(), nomic, vector.BuildOptions{})
	require.NoError(t, err)
	_, err = ix.Build(ctx, testPushUnitSource(), fakePushEncoder(), granite, vector.BuildOptions{})
	require.NoError(t, err)
	adapter := newSearcherAdapter(ix, fakePushEncoder(), generationSpace(granite))
	search, _, err := adapter.PrepareSemanticSearch(ctx, "needle")
	require.NoError(t, err)
	hits, _, err := search(ctx, 5)
	require.NoError(t, err)
	assert.NotEmpty(t, hits)
}

func TestMigrateLocalModelSkipsCompletedMigration(t *testing.T) {
	setTestHome(t, t.TempDir())
	ix, err := vector.Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"), false, 4000)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	_, err = ix.EnsureGeneration(t.Context(), kitvec.Generation{Model: embedlocal.TextModel, Dimensions: 768}, sqlitevec.StateRetired)
	require.NoError(t, err)
	_, err = ix.EnsureGeneration(t.Context(), kitvec.Generation{Model: embedlocal.Granite30MModel, Dimensions: 384}, sqlitevec.StateActive)
	require.NoError(t, err)
	oldInstall := installLocalEmbeddings
	t.Cleanup(func() { installLocalEmbeddings = oldInstall })
	downloaded, notified := false, false
	installLocalEmbeddings = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		if opts.Confirm != nil {
			downloaded = true
		}
		return embedlocal.Installation{}, nil
	}
	migrateLocalModel(t.Context(), nil, func() { notified = true }, time.Millisecond, ix)
	assert.False(t, downloaded)
	assert.False(t, notified)
}

func TestMigrateLocalModel(t *testing.T) {
	oldInstall := installLocalEmbeddings
	t.Cleanup(func() { installLocalEmbeddings = oldInstall })
	for _, tc := range []struct {
		name, model              string
		state                    sqlitevec.State
		nomic                    bool
		wantDownload, wantNotify bool
		failFirst                bool
	}{
		{"active nomic", embedlocal.TextModel, sqlitevec.StateActive, false, true, true, false},
		{"active nomic latest", "nomic-embed-text:latest", sqlitevec.StateActive, false, true, true, false},
		{"active nomic v1.5", "nomic-embed-text:v1.5", sqlitevec.StateActive, false, true, true, false},
		{"building nomic", embedlocal.TextModel, sqlitevec.StateBuilding, false, true, true, false},
		{"installed nomic", "", "", true, true, true, false},
		{"installed Nomic, first download fails", "", "", true, true, true, true},
		{"retired nomic", embedlocal.TextModel, sqlitevec.StateRetired, false, false, false, false},
		{"fresh install", "", "", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			ix, err := vector.Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"), false, 4000)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, ix.Close()) })
			if tc.model != "" {
				gen := kitvec.Generation{Model: tc.model, Dimensions: 768}
				_, err := ix.EnsureGeneration(t.Context(), gen, tc.state)
				require.NoError(t, err)
			}
			downloaded, notified := false, false
			attempts := 0
			installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				if opts.Model == embedlocal.Granite30MModel {
					assert.False(t, opts.SkipGPUPacks)
					attempts++
					if tc.failFirst && attempts == 1 {
						return embedlocal.Installation{}, errors.New("temporary failure")
					}
					approved, err := opts.Confirm(ctx, 1)
					require.NoError(t, err)
					require.True(t, approved)
					downloaded = true
					return embedlocal.Installation{DataDir: opts.DataDir}, nil
				}
				if opts.Model == embedlocal.TextModel && tc.nomic {
					return embedlocal.Installation{}, nil
				}
				return embedlocal.Installation{}, errors.New("missing or corrupt model")
			}
			migrateLocalModel(t.Context(), nil, func() { notified = true }, time.Millisecond, ix)
			assert.Equal(t, tc.wantDownload, downloaded)
			assert.Equal(t, tc.wantNotify, notified)
			if tc.failFirst {
				assert.Equal(t, 2, attempts)
			}
		})
	}
}

// generationSpace describes gen the way vectorSpace does for configured
// embeddings: gen's own fingerprint is the descriptor's legacy entry.
func generationSpace(gen kitvec.Generation) embedmodel.Descriptor {
	return vectorSpace(config.VectorEmbeddingsConfig{
		Model: gen.Model, Dimension: gen.Dimensions,
	}, gen)
}

// --- integration: real serve/server construction path ---

// vectorTestConfig returns a config.Config with a small-but-valid [vector]
// section (accepted by config.Validate) pointed at an embeddings endpoint
// that is never actually called in these tests — setupVectorServing only
// constructs the encoder, it does not exercise it.
func vectorTestConfig(dataDir string) config.Config {
	return config.Config{
		DataDir: dataDir,
		DBPath:  filepath.Join(dataDir, "sessions.db"),
		Vector: config.VectorConfig{
			Enabled: true,
			Embeddings: config.VectorEmbeddingsConfig{
				Model:         "test-model",
				Dimension:     3,
				MaxInputChars: 1000,
				Servers: map[string]config.VectorEmbeddingsServerConfig{
					"local": {
						Endpoint:    "http://127.0.0.1:1/v1",
						BatchSize:   10,
						Concurrency: 1,
						Timeout:     "5s",
						MaxRetries:  1,
					},
				},
			},
			Embed: config.VectorEmbedConfig{
				BackstopInterval: "24h",
				Recall:           true,
			},
		},
	}
}

// listenLoopback opens a loopback listener on an OS-assigned port,
// returning it alongside the port so a caller can set cfg.Port to it
// before constructing the server: the host-check middleware validates
// the Host header against cfg.Host:cfg.Port exactly, so the request's
// destination port must be known up front rather than assigned by
// httptest.NewServer after the fact.
func listenLoopback(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return ln, ln.Addr().(*net.TCPAddr).Port
}

// startTestServer serves handler on ln (already bound to the port cfg.Port
// was set to) and returns an *httptest.Server whose URL and lifecycle
// helpers work as usual.
func startTestServer(t *testing.T, ln net.Listener, handler http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(handler)
	require.NoError(t, ts.Listener.Close())
	ts.Listener = ln
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

func liveVectorServingFixture(t *testing.T, cfg config.Config, database *db.DB, serving vectorServing) *liveVectorServing {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &liveVectorServing{
		ctx: ctx, cancel: cancel,
		cfg: cfg, database: database, serving: serving,
		reload: func() (config.Config, error) { return cfg, nil },
		push:   &vectorPushSource{cfg: cfg},
	}
}

func TestServingReportsSearchEndpoint(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	ln, port := listenLoopback(t)
	cfg := vectorTestConfig(dataDir)
	cfg.Host, cfg.Port = "127.0.0.1", port
	ix, err := vector.OpenSpec(t.Context(), cfg.Vector.ResolvedDBPath(dataDir), vector.MessageIndexSpec(), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	_, err = ix.EnsureGeneration(t.Context(), vectorGeneration(cfg.Vector.Embeddings), sqlitevec.StateActive)
	require.NoError(t, err)
	require.NoError(t, ix.Close())
	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vs.Close()) })
	started, err := vs.recallManager.TryBuild(t.Context(), vector.BuildRequest{})
	require.NoError(t, err)
	require.True(t, started)
	changed := cfg.Vector.Embeddings.Servers["local"]
	changed.Endpoint = "https://example.com/changed"
	cfg.Vector.Embeddings.Servers["local"] = changed
	srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
	ts := startTestServer(t, ln, srv.Handler())
	for _, store := range []string{"messages", "recall"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/embeddings/generations?store="+store, nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		var body struct {
			Generations []vector.GenerationInfo `json:"generations"`
		}
		require.NoError(t, json.UnmarshalRead(resp.Body, &body))
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Len(t, body.Generations, 1)
		assert.Equal(t, "http://127.0.0.1:1/v1", body.Generations[0].SearchEndpoint)
	}
}

func TestEmbeddingsTableDoesNotProbeEndpoint(t *testing.T) {
	dataDir := testDataDir(t)
	writeTestConfig(t, dataDir, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\n[vector.embeddings.servers.local]\nlocal = true\n")
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	ix, err := vector.Open(t.Context(), cfg.Vector.ResolvedDBPath(dataDir), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	_, err = ix.EnsureGeneration(t.Context(), vectorGeneration(cfg.Vector.Embeddings), sqlitevec.StateActive)
	require.NoError(t, err)
	require.NoError(t, ix.Close())

	oldEndpoint := localEmbeddingEndpoint
	t.Cleanup(func() { localEmbeddingEndpoint = oldEndpoint })
	var probes atomic.Int32
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
		probes.Add(1)
		return "http://127.0.0.1:1/v1", nil
	}

	t.Run("direct", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, runEmbeddingsList(t.Context(), &out, false, "messages"))
		assert.Contains(t, out.String(), "nomic-embed-text")
		assert.Zero(t, probes.Load(), "table must not probe the endpoint")
	})

	t.Run("daemon", func(t *testing.T) {
		probes.Store(0)
		database := dbtest.OpenTestDBAt(t, cfg.DBPath)
		ln, port := listenLoopback(t)
		cfg.Host, cfg.Port = "127.0.0.1", port
		vs, err := setupVectorServing(t.Context(), cfg, database, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, vs.Close()) })
		srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
		ts := startTestServer(t, ln, srv.Handler())
		endpoint := serverEndpoint(t, ts)
		writeDaemonRuntimeForTest(t, dataDir, endpoint.Host, endpoint.Port, "test", false)
		var out bytes.Buffer
		require.NoError(t, runEmbeddingsList(t.Context(), &out, false, "messages"))
		assert.Contains(t, out.String(), "nomic-embed-text")
		assert.Zero(t, probes.Load(), "table must not probe the endpoint")
	})
}

func TestRecallSchedulerBackstopRemovesArchivedEntryVectors(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSession(t, database, "s1", "agentsview")
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO recall_extract_generations
				(fingerprint, state, model, segmenter, params_json)
			VALUES ('extract-active', 'active', 'extract-model', 'turns-v1', '{}')`)
		return err
	}))
	_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "recall-entry", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Database pool", Body: "Reuse idle connections.",
		SourceSessionID: "s1", SourceRunID: "extract-active",
	})
	require.NoError(t, err)

	stub := newEmbeddingsStubServer(t, 3)
	t.Cleanup(stub.Close)
	cfg := vectorTestConfig(dataDir)
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer
	cfg.Vector.Embed.BackstopInterval = "20ms"

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.NotNil(t, vs.RecallScheduler)
	require.NotNil(t, vs.Close)
	go vs.RecallScheduler.Run(t.Context())
	t.Cleanup(func() {
		vs.RecallScheduler.Stop()
		require.NoError(t, vs.Close())
	})

	embeddedCount := func() int64 {
		generations, err := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		if err != nil || len(generations) == 0 {
			return -1
		}
		return generations[0].Embedded
	}
	waitForSchedulerCondition(t, func() bool { return embeddedCount() == 1 },
		"recall backstop never embedded the accepted entry")

	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE recall_entries SET status = 'archived' WHERE id = 'recall-entry'",
		)
		return err
	}))
	waitForSchedulerCondition(t, func() bool { return embeddedCount() == 0 },
		"recall backstop did not remove the archived entry vector")
}

func TestRecallSchedulerSyncRemovesDeletedEntryWithoutExtraction(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSession(t, database, "s1", "agentsview")
	_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "recall-entry", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Database pool", Body: "Reuse idle connections.",
		SourceSessionID: "s1", ExtractorMethod: "import-v1",
	})
	require.NoError(t, err)

	stub := newEmbeddingsStubServer(t, 3)
	t.Cleanup(stub.Close)
	cfg := vectorTestConfig(dataDir)
	cfg.Vector.Embed.BackstopInterval = "0s"
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.NotNil(t, vs.RecallScheduler)
	require.NotNil(t, vs.Close)
	vs.RecallScheduler.debounce = 10 * time.Millisecond
	go vs.RecallScheduler.Run(t.Context())
	t.Cleanup(func() {
		vs.RecallScheduler.Stop()
		require.NoError(t, vs.Close())
	})

	embeddedCount := func() int64 {
		generations, listErr := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		if listErr != nil || len(generations) == 0 {
			return -1
		}
		return generations[0].Embedded
	}
	waitForSchedulerCondition(t, func() bool { return embeddedCount() == 1 },
		"startup reconciliation did not embed the accepted entry")

	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, deleteErr := tx.ExecContext(t.Context(), "DELETE FROM recall_entries WHERE id = 'recall-entry'")
		return deleteErr
	}))
	emitter := wrapEmbeddingSyncEmitter(
		&recordingEmitter{}, liveVectorServingFixture(t, cfg, database, vs).Notify,
	)
	emitter.Emit("sync")

	waitForSchedulerCondition(t, func() bool { return embeddedCount() == 0 },
		"successful sync did not remove the deleted Recall vector")
}

func TestRecallSchedulerSessionDeletionRemovesImportedEntryWithoutExtraction(t *testing.T) {
	for _, tc := range []struct {
		name       string
		path       string
		wantStatus int
	}{
		{name: "permanent delete", path: "/api/v1/sessions/s1/permanent", wantStatus: http.StatusNoContent},
		{name: "empty trash", path: "/api/v1/trash", wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			dbtest.SeedSession(t, database, "s1", "agentsview")
			_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{
				ID: "imported-entry", Type: "fact", Scope: "project", Status: "accepted",
				Title: "Imported policy", Body: "Remove this with its source session.",
				SourceSessionID: "s1", ExtractorMethod: "import-v1",
			})
			require.NoError(t, err)
			require.NoError(t, database.SoftDeleteSession(t.Context(), "s1"))

			stub := newEmbeddingsStubServer(t, 3)
			t.Cleanup(stub.Close)
			ln, port := listenLoopback(t)
			cfg := vectorTestConfig(dataDir)
			cfg.Host, cfg.Port = "127.0.0.1", port
			cfg.Vector.Embed.BackstopInterval = "0s"
			embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
			embeddingsServer.Endpoint = stub.URL + "/v1"
			cfg.Vector.Embeddings.Servers["local"] = embeddingsServer

			vs, err := setupVectorServing(t.Context(), cfg, database, nil)
			require.NoError(t, err)
			require.NotNil(t, vs.RecallScheduler)
			require.NotNil(t, vs.Close)
			vs.RecallScheduler.debounce = 10 * time.Millisecond
			go vs.RecallScheduler.Run(t.Context())
			t.Cleanup(func() {
				vs.RecallScheduler.Stop()
				require.NoError(t, vs.Close())
			})

			embeddedCount := func() int64 {
				generations, listErr := directListGenerations(
					t.Context(), cfg, vector.RecallIndexSpec(), true,
				)
				if listErr != nil || len(generations) == 0 {
					return -1
				}
				return generations[0].Embedded
			}
			waitForSchedulerCondition(t, func() bool { return embeddedCount() == 1 },
				"startup reconciliation did not embed the imported entry")

			srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
			ts := startTestServer(t, ln, srv.Handler())
			req, err := http.NewRequestWithContext(
				t.Context(), http.MethodDelete, ts.URL+tc.path, nil,
			)
			require.NoError(t, err)
			req.Header.Set("Origin", ts.URL)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tc.wantStatus, resp.StatusCode)

			waitForSchedulerCondition(t, func() bool { return embeddedCount() == 0 },
				"session deletion did not remove the imported Recall vector")
		})
	}
}

func TestMessageSchedulerQueuesBuildOnSessionDeletion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path         string
		wantStatus   int
		runAfterSync bool
		wantQueued   int
	}{
		{name: "permanent delete", path: "/api/v1/sessions/s1/permanent", wantStatus: http.StatusNoContent, runAfterSync: true, wantQueued: 1},
		{name: "empty trash", path: "/api/v1/trash", wantStatus: http.StatusOK, runAfterSync: true, wantQueued: 1},
		{name: "run after sync disabled", path: "/api/v1/sessions/s1/permanent", wantStatus: http.StatusNoContent, runAfterSync: false, wantQueued: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			dbtest.SeedSession(t, database, "s1", "agentsview")
			require.NoError(t, database.SoftDeleteSession(t.Context(), "s1"))

			ln, port := listenLoopback(t)
			cfg := vectorTestConfig(dataDir)
			cfg.Host, cfg.Port = "127.0.0.1", port
			runAfterSync := tc.runAfterSync
			cfg.Vector.Embed.RunAfterSync = &runAfterSync

			vs, err := setupVectorServing(t.Context(), cfg, database, nil)
			require.NoError(t, err)
			require.NotNil(t, vs.Scheduler)
			t.Cleanup(func() { require.NoError(t, vs.Close()) })
			require.Empty(t, vs.Scheduler.dirty, "setup must not queue a message build")

			srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
			ts := startTestServer(t, ln, srv.Handler())
			req, err := http.NewRequestWithContext(
				t.Context(), http.MethodDelete, ts.URL+tc.path, nil,
			)
			require.NoError(t, err)
			req.Header.Set("Origin", ts.URL)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, tc.wantStatus, resp.StatusCode)

			assert.Len(t, vs.Scheduler.dirty, tc.wantQueued)
		})
	}
}

func TestRecallSchedulerStartupBuildsOfflineImportedCorpus(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSession(t, database, "s1", "agentsview")
	_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "offline-import", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Offline policy", Body: "Refresh this entry after daemon restart.",
		SourceSessionID: "s1", ExtractorMethod: "import-v1",
	})
	require.NoError(t, err)

	stub := newEmbeddingsStubServer(t, 3)
	t.Cleanup(stub.Close)
	cfg := vectorTestConfig(dataDir)
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.NotNil(t, vs.RecallScheduler)
	require.NotNil(t, vs.Close)
	vs.RecallScheduler.debounce = 10 * time.Millisecond
	go vs.RecallScheduler.Run(t.Context())
	t.Cleanup(func() {
		vs.RecallScheduler.Stop()
		require.NoError(t, vs.Close())
	})

	waitForSchedulerCondition(t, func() bool {
		generations, err := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		return err == nil && len(generations) == 1 && generations[0].Embedded == 1
	}, "daemon startup did not reconcile an offline imported recall entry")
}

func TestRecallSchedulerStartupDoesNotDependOnRunAfterSync(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSession(t, database, "s1", "agentsview")
	_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "offline-import", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Offline policy", Body: "Refresh Recall independently of session sync.",
		SourceSessionID: "s1", ExtractorMethod: "import-v1",
	})
	require.NoError(t, err)

	stub := newEmbeddingsStubServer(t, 3)
	t.Cleanup(stub.Close)
	cfg := vectorTestConfig(dataDir)
	disabled := false
	cfg.Vector.Embed.RunAfterSync = &disabled
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.NotNil(t, vs.RecallScheduler)
	require.NotNil(t, vs.RecallMutationNotify,
		"non-sync Recall mutations must still schedule a refresh")
	require.NotNil(t, vs.Close)
	vs.RecallScheduler.debounce = 10 * time.Millisecond
	go vs.RecallScheduler.Run(t.Context())
	t.Cleanup(func() {
		vs.RecallScheduler.Stop()
		require.NoError(t, vs.Close())
	})

	waitForSchedulerCondition(t, func() bool {
		generations, listErr := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		return listErr == nil && len(generations) == 1 && generations[0].Embedded == 1
	}, "Recall startup reconciliation must not depend on run_after_sync")

	_, err = database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "runtime-import", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Runtime policy", Body: "Refresh this non-sync mutation too.",
		SourceSessionID: "s1", ExtractorMethod: "import-v1",
	})
	require.NoError(t, err)
	vs.RecallMutationNotify()
	waitForSchedulerCondition(t, func() bool {
		generations, listErr := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		return listErr == nil && len(generations) == 1 && generations[0].Embedded == 2
	}, "a non-sync Recall mutation must refresh when run_after_sync is disabled")
}

// laggedRecallSearch is a Recall index built over two accepted entries and
// served with a revision lag bound.
type laggedRecallSearch struct {
	database     *db.DB
	mgr          *vector.Manager
	searcher     recallSearcherAdapter
	queryEncoder kitvec.EncodeFunc
}

func newLaggedRecallSearch(t *testing.T, maxLag int) laggedRecallSearch {
	t.Helper()
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSession(t, database, "s1", "agentsview")
	for _, entry := range []db.RecallEntry{
		{ID: "entry-1", Title: "Database pool", Body: "Reuse idle connections."},
		{ID: "entry-2", Title: "Connection reuse", Body: "Keep idle connections open."},
	} {
		entry.Type, entry.Scope, entry.Status = "fact", "project", "accepted"
		entry.SourceSessionID, entry.ExtractorMethod = "s1", "import-v1"
		_, err := database.InsertRecallEntry(t.Context(), entry)
		require.NoError(t, err)
	}

	stub := newEmbeddingsStubServer(t, 3)
	t.Cleanup(stub.Close)
	cfg := vectorTestConfig(dataDir)
	cfg.Vector.RecallMaxRevisionLag = maxLag
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer

	ix, err := vector.OpenSpec(
		t.Context(), cfg.Vector.ResolvedDBPath(dataDir),
		vector.RecallIndexSpec(), false, cfg.Vector.Embeddings.MaxInputChars,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ix.Close()) })
	encoders, err := vectorDocumentEncoderSet(cfg.Vector.Embeddings)
	require.NoError(t, err)
	queryEncoder, err := newVectorQueryEncoder(cfg.Vector.Embeddings, "")
	require.NoError(t, err)
	mgr := embeddingManager(ix, database, encoders, cfg, vector.RecallIndexSpec().Name, queryEncoder.Endpoint)
	started, err := mgr.TryBuild(t.Context(), vector.BuildRequest{})
	require.NoError(t, err)
	require.True(t, started)

	searcher := recallSearcherAdapter{
		ix: ix, enc: queryEncoder.Encode, database: database, cfg: cfg,
	}
	return laggedRecallSearch{
		database: database, mgr: mgr, searcher: searcher, queryEncoder: queryEncoder.Encode,
	}
}

func (l laggedRecallSearch) mutate(ctx context.Context, stmt string) error {
	return l.database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, stmt)
		return err
	})
}

func TestRecallSearchServesIndexWithinRevisionLag(t *testing.T) {
	l := newLaggedRecallSearch(t, 2)
	searcher := l.searcher
	writeDuringSearch := func(stmt string) kitvec.EncodeFunc {
		return func(ctx context.Context, texts []string) ([][]float32, error) {
			if err := l.mutate(ctx, stmt); err != nil {
				return nil, err
			}
			return l.queryEncoder(ctx, texts)
		}
	}

	// Without a bound, a corpus revision landing during the search refuses.
	strict := searcher
	strict.cfg.Vector.RecallMaxRevisionLag = 0
	strict.enc = writeDuringSearch(`UPDATE recall_entries SET title = 'Pool policy' WHERE id = 'entry-1'`)
	_, _, _, err := strict.SearchRecall(t.Context(), "connection reuse", 5)
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), "changed during search")

	// With a bound of 2, one more revision during the search is still served.
	searcher.enc = writeDuringSearch(`UPDATE recall_entries SET status = 'rejected' WHERE id = 'entry-2'`)
	_, _, _, err = searcher.SearchRecall(t.Context(), "connection reuse", 5)
	require.NoError(t, err, "two revisions behind is within a lag of 2")
	reportedEndpoint := func() string {
		gens, err := l.mgr.Generations(t.Context())
		require.NoError(t, err)
		require.Len(t, gens, 1)
		return gens[0].SearchEndpoint
	}
	assert.NotEmpty(t, reportedEndpoint(), "a searchable index reports its endpoint")

	// One more revision puts the index past the bound.
	searcher.enc = l.queryEncoder
	require.NoError(t, l.mutate(t.Context(), `UPDATE recall_entries SET body = 'Cap the pool.' WHERE id = 'entry-1'`))
	_, _, _, err = searcher.SearchRecall(t.Context(), "connection reuse", 5)
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), "embeddings build --store recall")
	assert.Empty(t, reportedEndpoint(), "an index search refuses reports no endpoint")

	started, err := l.mgr.TryBuild(t.Context(), vector.BuildRequest{})
	require.NoError(t, err)
	require.True(t, started)
	_, _, _, err = searcher.SearchRecall(t.Context(), "connection reuse", 5)
	require.NoError(t, err)
}

func TestRecallRevisionFresh(t *testing.T) {
	tests := []struct {
		name      string
		maxLag    int
		completed string
		want      string
		fresh     bool
	}{
		{name: "any lag without a bound", maxLag: 0, completed: "counter-v1:5", want: "counter-v1:6"},
		{name: "lag within the bound", maxLag: 3, completed: "counter-v1:5", want: "counter-v1:8", fresh: true},
		{name: "lag past the bound", maxLag: 3, completed: "counter-v1:5", want: "counter-v1:9"},
		{name: "index ahead of the corpus", maxLag: 3, completed: "counter-v1:9", want: "counter-v1:5"},
		{name: "legacy watermarks still need equality", maxLag: 3, completed: "2026-01-01T00:00:00Z", want: "2026-01-01T00:00:01Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg config.Config
			cfg.Vector.RecallMaxRevisionLag = tt.maxLag
			a := recallSearcherAdapter{cfg: cfg}
			assert.Equal(t, tt.fresh, a.revisionFresh(tt.completed, tt.want))
		})
	}
}

func TestRecallSchedulerRequiresExplicitOptInForAutomaticBuilds(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSession(t, database, "s1", "agentsview")
	_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "offline-import", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Offline policy", Body: "Do not send this entry automatically.",
		SourceSessionID: "s1", ExtractorMethod: "import-v1",
	})
	require.NoError(t, err)

	stub := newEmbeddingsStubServer(t, 3)
	t.Cleanup(stub.Close)
	ln, port := listenLoopback(t)
	cfg := vectorTestConfig(dataDir)
	cfg.Host, cfg.Port = "127.0.0.1", port
	cfg.Vector.Embed.Recall = false
	cfg.Vector.Embed.BackstopInterval = "20ms"
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.NotNil(t, vs.RecallScheduler)
	require.NotNil(t, vs.Close)
	vs.RecallScheduler.debounce = 10 * time.Millisecond
	go vs.RecallScheduler.Run(t.Context())
	t.Cleanup(func() {
		vs.RecallScheduler.Stop()
		require.NoError(t, vs.Close())
	})

	assert.Never(t, func() bool {
		generations, listErr := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		return listErr != nil || len(generations) != 0
	}, 100*time.Millisecond, 5*time.Millisecond,
		"Recall content must not be embedded automatically without explicit opt-in")

	srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
	ts := startTestServer(t, ln, srv.Handler())
	input := strings.NewReader(`
{"candidate_id":"second-import","type":"fact","scope":"repository","title":"Import policy","body":"Keep imports manual too.","project":"agentsview","agent":"codex","session_id":"import-session","label":"correct","transferable":true,"provenance_ok":true,"evidence":{"ordinal_start":0,"ordinal_end":0}}
`)
	req, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost,
		ts.URL+"/api/v1/recall/import?allow_placeholder_sessions=true", input,
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", ts.URL)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var imported db.RecallImportResult
	require.NoError(t, json.UnmarshalRead(resp.Body, &imported))
	assert.Equal(t, 1, imported.Imported)

	assert.Never(t, func() bool {
		generations, listErr := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		return listErr != nil || len(generations) != 0
	}, 100*time.Millisecond, 5*time.Millisecond,
		"manual-only configuration must not build Recall embeddings after an import")
}

func TestRecallImportSchedulesEmbeddingRefresh(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO recall_extract_generations
				(fingerprint, state, model, segmenter, params_json)
			VALUES ('extract-active', 'active', 'extract-model', 'turns-v1', '{}')`)
		return err
	}))

	stub := newEmbeddingsStubServer(t, 3)
	t.Cleanup(stub.Close)
	ln, port := listenLoopback(t)
	cfg := vectorTestConfig(dataDir)
	cfg.Host, cfg.Port = "127.0.0.1", port
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.NotNil(t, vs.RecallScheduler)
	require.NotNil(t, vs.Close)
	vs.RecallScheduler.debounce = 10 * time.Millisecond
	go vs.RecallScheduler.Run(t.Context())
	t.Cleanup(func() {
		vs.RecallScheduler.Stop()
		require.NoError(t, vs.Close())
	})

	srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
	ts := startTestServer(t, ln, srv.Handler())
	input := strings.NewReader(`
{"candidate_id":"imported-entry","type":"fact","scope":"repository","title":"Database pool","body":"Reuse idle connections.","project":"agentsview","agent":"codex","session_id":"import-session","label":"correct","transferable":true,"provenance_ok":true,"evidence":{"ordinal_start":0,"ordinal_end":0}}
`)
	req, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost,
		ts.URL+"/api/v1/recall/import?allow_placeholder_sessions=true", input,
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", ts.URL)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var imported db.RecallImportResult
	require.NoError(t, json.UnmarshalRead(resp.Body, &imported))
	assert.Equal(t, 1, imported.Imported)

	waitForSchedulerCondition(t, func() bool {
		generations, err := directListGenerations(
			t.Context(), cfg, vector.RecallIndexSpec(), true,
		)
		return err == nil && len(generations) == 1 && generations[0].Embedded == 1
	}, "a corpus-changing import did not schedule recall embedding")
}

// TestEmbeddingsDaemonClientBuildSucceedsThroughRealMiddleware drives a POST
// build request from embeddingsDaemonClient (the same client `embeddings
// build` uses to talk to a running daemon) through the server's real
// middleware chain (srv.Handler(), not a bare mux), proving the CSRF guard
// in internal/server/server.go's corsMiddleware does not reject it. Every
// other embeddings-daemon-dispatch test in embeddings_test.go serves off an
// httptest.NewServeMux() directly, bypassing that middleware entirely, which
// is exactly how the missing Origin header regression went unnoticed.
func TestEmbeddingsDaemonClientBuildSucceedsThroughRealMiddleware(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))

	ln, port := listenLoopback(t)
	cfg := vectorTestConfig(dataDir)
	cfg.Host, cfg.Port = "127.0.0.1", port
	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, vs.Close()) }()

	srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
	ts := startTestServer(t, ln, srv.Handler())

	client := embeddingsDaemonClient{baseURL: ts.URL}
	err = client.startBuild(t.Context(), vector.BuildRequest{})
	require.NoError(t, err,
		"a POST build must succeed once the client sets Origin to satisfy the CSRF guard")
}

// TestVectorServingCloseCancelsAPIStartedRecallBuild pins the shutdown
// contract for detached API builds: Close cancels an in-flight build rather
// than waiting for it, because a document build may be waiting out provider
// rate limits indefinitely (EncoderConfig.RetryRateLimits) and progress is
// durable across restarts anyway.
func TestVectorServingCloseCancelsAPIStartedRecallBuild(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSession(t, database, "s1", "agentsview")
	_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "manual-entry", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Manual build", Body: "Keep the index open.", SourceSessionID: "s1",
	})
	require.NoError(t, err)

	encodeStarted := make(chan struct{})
	encodeRelease := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	releaseEncode := func() { releaseOnce.Do(func() { close(encodeRelease) }) }
	defer releaseEncode()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
			return
		}
		startedOnce.Do(func() { close(encodeStarted) })
		<-encodeRelease
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{
				"index": i, "embedding": []float32{1, 0, 0},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		// Best-effort: once Close cancels the build, the client has already
		// aborted this request and the write fails with a dead connection.
		_ = json.MarshalWrite(w, map[string]any{"data": data})
	}))
	t.Cleanup(stub.Close)

	ln, port := listenLoopback(t)
	cfg := vectorTestConfig(dataDir)
	cfg.Host, cfg.Port = "127.0.0.1", port
	cfg.Vector.Embed.Recall = false
	embeddingsServer := cfg.Vector.Embeddings.Servers["local"]
	embeddingsServer.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = embeddingsServer
	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	var closeOnce sync.Once
	var vectorCloseErr error
	closeVectorServing := func() error {
		closeOnce.Do(func() { vectorCloseErr = vs.Close() })
		return vectorCloseErr
	}
	t.Cleanup(func() { require.NoError(t, closeVectorServing()) })

	srv := server.New(cfg, database, nil, liveVectorServingFixture(t, cfg, database, vs).ServerOptions()...)
	ts := startTestServer(t, ln, srv.Handler())
	client := embeddingsDaemonClient{baseURL: ts.URL}
	require.NoError(t, client.startBuild(t.Context(), vector.BuildRequest{
		Store: vector.RecallIndexSpec().Name,
	}))
	select {
	case <-encodeStarted:
	case <-time.After(time.Second):
		require.Fail(t, "manual Recall build never reached the encoder")
	}

	// The encoder is never released before Close: Close itself must cancel
	// the detached build to return.
	closeDone := make(chan error, 1)
	go func() { closeDone <- closeVectorServing() }()
	select {
	case closeErr := <-closeDone:
		require.NoError(t, closeErr)
	case <-time.After(10 * time.Second):
		require.Fail(t, "vector serving did not cancel the in-flight API build on Close")
	}
}

// TestSetupVectorServingDisablesWhenWriteLockHeld asserts a held
// vectors.write.lock (simulating a concurrent direct `embeddings build`)
// makes setupVectorServing degrade to a fully-disabled vectorServing after a
// short retry window, rather than blocking or failing daemon startup, and
// that it logs a clear warning explaining why.
func TestSetupVectorServingDisablesWhenWriteLockHeld(t *testing.T) {
	origInterval, origTimeout := vectorsWriteLockRetryInterval, vectorsWriteLockRetryTimeout
	vectorsWriteLockRetryInterval = time.Millisecond
	vectorsWriteLockRetryTimeout = 10 * time.Millisecond
	t.Cleanup(func() {
		vectorsWriteLockRetryInterval = origInterval
		vectorsWriteLockRetryTimeout = origTimeout
	})

	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	cfg := vectorTestConfig(dataDir)

	held, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
	require.NoError(t, err)
	defer func() { require.NoError(t, held.Close()) }()

	logBuf := captureLogOutput(t)

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err, "a held lock must degrade, not fail, daemon startup")
	assert.Nil(t, vs.Scheduler)
	assert.Nil(t, vs.Close)
	assert.Contains(t, logBuf.String(), "vectors.write.lock")
	assert.Contains(t, logBuf.String(), "disabling vector serving")

	// The degraded run still carries one server option: the unavailability
	// reason, so the embeddings routes' 501s explain the lock conflict and
	// the restart remedy instead of the generic "manager not available"
	// (the reason-to-501 threading itself is pinned in internal/server's
	// TestEmbeddingsUnavailableReasonReplacesGeneric501).
	assert.Len(t, vs.ServerOpts, 1)
}

// TestSetupVectorServingAcquiresAndReleasesWriteLock asserts a free
// vectors.write.lock is acquired for the daemon's lifetime and released by
// Close, so a second setupVectorServing call after Close succeeds rather
// than finding the lock still held.
func TestSetupVectorServingAcquiresAndReleasesWriteLock(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	cfg := vectorTestConfig(dataDir)

	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.NotNil(t, vs.Close)

	// While vs holds the lock, a competing direct acquire must fail.
	_, lockErr := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
	require.Error(t, lockErr, "setupVectorServing must hold vectors.write.lock while running")

	require.NoError(t, vs.Close())

	// Once released, a fresh acquire — standing in for a second
	// setupVectorServing call — must succeed.
	held, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
	require.NoError(t, err, "Close must release vectors.write.lock")
	require.NoError(t, held.Close())
}

func TestSetupVectorServingDisabled(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db")}
	vs, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	assert.Nil(t, vs.manager)
	assert.Nil(t, vs.Scheduler)
	assert.Nil(t, vs.Close)
}

// --- installDirectVectorSearcher (direct, non-daemon CLI path) ---

func TestInstallDirectVectorSearcherNoOpWhenVectorDisabled(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))

	cfg := config.Config{DataDir: dataDir}
	closeFn := installDirectVectorSearcher(t.Context(), cfg, database)
	assert.Nil(t, closeFn)
	assert.False(t, database.HasSemantic())
}

func TestInstallDirectVectorSearcherNoOpWhenVectorsDBMissing(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))

	cfg := vectorTestConfig(dataDir)
	closeFn := installDirectVectorSearcher(t.Context(), cfg, database)
	assert.Nil(t, closeFn)
	assert.False(t, database.HasSemantic(),
		"no searcher wired means callers see db.ErrSemanticUnavailable naturally")
}

func TestInstallDirectVectorSearcherWiresSearcherWhenVectorsDBExists(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	cfg := vectorTestConfig(dataDir)

	// Create vectors.db up front, as a prior `embeddings build` would.
	seed, err := vector.Open(t.Context(), cfg.Vector.ResolvedDBPath(dataDir), false, 1000)
	require.NoError(t, err)
	require.NoError(t, seed.Close())

	closeFn := installDirectVectorSearcher(t.Context(), cfg, database)
	require.NotNil(t, closeFn)
	defer func() { assert.NoError(t, closeFn()) }()

	assert.True(t, database.HasSemantic(),
		"an existing vectors.db must wire a read-only searcher for direct CLI reads")
}

// TestInstallDirectVectorSearcherDegradesOnCorruptVectorsDB is a regression
// test for a bug where a corrupt or incompatible vectors.db broke direct
// service construction entirely, taking down unrelated commands like
// `session list` that never touch the vector index. A garbage vectors.db
// file must degrade to "no searcher installed" rather than propagate an
// error, leaving non-semantic reads unaffected and semantic search falling
// back to the standard unavailable error.
func TestInstallDirectVectorSearcherDegradesOnCorruptVectorsDB(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	cfg := vectorTestConfig(dataDir)

	// Not a SQLite file at all — simulates corruption or an incompatible
	// build rather than a partially-written one.
	vectorsPath := cfg.Vector.ResolvedDBPath(dataDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(vectorsPath), 0o755))
	require.NoError(t, os.WriteFile(vectorsPath, []byte("not a sqlite database"), 0o644))

	closeFn := installDirectVectorSearcher(t.Context(), cfg, database)
	assert.Nil(t, closeFn,
		"a corrupt vectors.db must not return a handle to close")
	assert.False(t, database.HasSemantic(),
		"a corrupt vectors.db must degrade to no searcher, not fail construction")

	_, err := database.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "query",
		Mode:    "semantic",
		Limit:   5,
	})
	assert.ErrorIs(t, err, db.ErrSemanticUnavailable,
		"semantic search must return the standard unavailable error once degraded")
}

// TestInstallDirectVectorSearcherVersionMismatchServesRebuildRequired pins
// the direct-install path's handling of a version-mismatched vectors.db:
// the read-only open succeeds, so the searcher must be WIRED (not silently
// dropped by the corrupt-file degradation branch) and semantic search over
// HTTP must answer with the 501 rebuild-required taxonomy whose body names
// the incompatible-version remediation — not the generic "not enabled"
// message and not an empty page.
func TestInstallDirectVectorSearcherVersionMismatchServesRebuildRequired(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	cfg := vectorTestConfig(dataDir)
	path := cfg.Vector.ResolvedDBPath(dataDir)

	// Create a current vectors.db, then restamp it as written by the
	// previous mirror schema version.
	seed, err := vector.Open(t.Context(), path, false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	require.NoError(t, seed.Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `UPDATE vector_meta SET value = '2' WHERE key = 'mirror_schema_version'`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	closeFn := installDirectVectorSearcher(t.Context(), cfg, database)
	require.NotNil(t, closeFn,
		"a version-mismatched vectors.db must wire a searcher, not silently unwire semantic search")
	defer func() { assert.NoError(t, closeFn()) }()
	require.True(t, database.HasSemantic())

	ln, port := listenLoopback(t)
	cfg.Host, cfg.Port = "127.0.0.1", port
	srv := server.New(cfg, database, nil)
	ts := startTestServer(t, ln, srv.Handler())

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		ts.URL+"/api/v1/search/content?pattern=anything&mode=semantic", nil)
	require.NoError(t, err)
	req.Header.Set("X-AgentsView-Search-Intent", "semantic")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode,
		"body: %s", body)
	assert.Contains(t, string(body), "incompatible version",
		"the error body must carry the rebuild-required remediation")
	assert.Contains(t, string(body), "embeddings build",
		"the error body must tell the user how to rebuild")
}

func TestEmbedSchedulerDefersBuildOnBatteryUntilAC(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		notify, backstop, replay bool
	}{
		{name: "notify", notify: true},
		{name: "backstop", backstop: true},
		{name: "notify then backstop", notify: true, backstop: true},
		{name: "restart", replay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, idleExit := range []bool{false, true} {
				if idleExit && !tc.notify {
					continue
				}
				t.Run(fmt.Sprintf("idle_exit=%t", idleExit), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var tracker *server.IdleTracker
						idled := make(chan struct{})
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						if idleExit {
							tracker = server.NewIdleTracker(2*time.Second, func() { close(idled) })
							go tracker.Run(ctx)
						}
						mgr := &fakeEmbedManager{}
						var battery atomic.Bool
						battery.Store(true)
						s := newEmbedScheduler(mgr, time.Second, 0, false, tracker)
						s.onBattery = battery.Load
						s.batteryDeferredPath = filepath.Join(t.TempDir(), "deferred")
						if tc.replay {
							require.NoError(t, os.WriteFile(s.batteryDeferredPath, nil, 0o600))
						}
						ticks := make(chan time.Time)
						go s.run(ctx, ticks)
						defer s.Stop()
						if tc.notify {
							s.Notify()
							synctest.Wait()
						}
						if tc.backstop {
							ticks <- time.Now()
						}
						synctest.Sleep(4 * time.Second)
						synctest.Wait()
						assert.Zero(t, mgr.callCount())
						assert.FileExists(t, s.batteryDeferredPath)
						if idleExit {
							select {
							case <-idled:
							default:
								assert.Fail(t, "battery-deferred work kept the daemon alive")
							}
							return
						}
						synctest.Sleep(3 * batteryRecheckInterval)
						synctest.Wait()
						assert.Zero(t, mgr.callCount())
						battery.Store(false)
						synctest.Sleep(batteryRecheckInterval)
						synctest.Wait()
						assert.Equal(t, []vector.BuildRequest{{Backstop: tc.backstop || tc.replay}}, mgr.callsSnapshot())
						assert.NoFileExists(t, s.batteryDeferredPath)
					})
				})
			}
		})
	}
}

func TestMessageSchedulerAutomaticBuildSettings(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		runAfterSync, wantMarker bool
		backstop                 string
	}{
		{name: "both enabled", runAfterSync: true, backstop: "24h", wantMarker: true},
		{name: "after sync only", runAfterSync: true, backstop: "0", wantMarker: true},
		{name: "backstop only", backstop: "24h", wantMarker: true},
		{name: "automatic builds disabled", backstop: "0"},
		{name: "automatic builds disabled with off", backstop: "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			cfg := vectorTestConfig(dataDir)
			cfg.Vector.Embed.Recall = false
			cfg.Vector.Embed.RunAfterSync = new(tc.runAfterSync)
			cfg.Vector.Embed.BackstopInterval = tc.backstop
			vs, err := setupVectorServing(t.Context(), cfg, database, nil)
			require.NoError(t, err)
			defer vs.Close()
			if tc.wantMarker {
				assert.Equal(t, cfg.Vector.ResolvedDBPath(cfg.DataDir)+".battery-deferred", vs.Scheduler.batteryDeferredPath)
			} else {
				assert.Empty(t, vs.Scheduler.batteryDeferredPath)
			}
		})
	}
}

func TestEmbedSchedulerFiltersAgents(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	for _, agent := range []string{"claude", "codex"} {
		dbtest.SeedSessionWithMessages(t, database, agent, "project",
			[]db.Message{dbtest.UserMsg(agent, 0, agent+" question"), dbtest.AsstMsg(agent, 1, agent+" answer")},
			func(s *db.Session) { s.Agent = agent })
	}
	cfg := vectorTestConfig(dataDir)
	cfg.Vector.Agents = []string{"claude"}
	cfg.Vector.Roles = []string{"user"}
	ix, err := vector.OpenSpec(t.Context(), cfg.Vector.ResolvedDBPath(dataDir), vector.MessageIndexSpec(), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	defer ix.Close()
	var mu sync.Mutex
	var encoded []string
	enc := func(_ context.Context, texts []string) ([][]float32, error) {
		mu.Lock()
		encoded = append(encoded, texts...)
		mu.Unlock()
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = []float32{1, 0, 0}
		}
		return out, nil
	}
	encoders := vector.EncoderSet{Default: "test", ByName: map[string]vector.ManagedEncoder{"test": {Encode: enc, Settings: vector.EncodeSettings{BatchSize: 10}}}}
	mgr := embeddingManager(ix, database, encoders, cfg, vector.MessageIndexSpec().Name, nil)
	scheduler := newEmbedScheduler(mgr, time.Millisecond, 0, false, nil)
	go scheduler.Run(t.Context())
	defer scheduler.Stop()
	scheduler.Notify()
	waitForSchedulerCondition(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(encoded) == 1
	}, "after-sync build did not encode")
	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, encoded[0], "claude question")
}

func TestSetupVectorServingMigratesBuildingNomic(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	writeTestConfig(t, dir, "[vector]\nenabled = true\n")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	cfg.Vector.Embed.Recall = true
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	ix, err := vector.Open(t.Context(), cfg.Vector.ResolvedDBPath(dir), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	old := cfg.Vector.Embeddings
	old.Model = embedlocal.TextModel
	_, err = ix.EnsureGeneration(t.Context(), vectorGeneration(old), sqlitevec.StateBuilding)
	require.NoError(t, err)
	require.NoError(t, ix.Close())
	oldInstall, oldEndpoint := installLocalEmbeddings, localEmbeddingEndpoint
	t.Cleanup(func() { installLocalEmbeddings, localEmbeddingEndpoint = oldInstall, oldEndpoint })
	started, resume := make(chan struct{}), make(chan struct{})
	installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		if opts.Confirm == nil {
			return embedlocal.Installation{}, errors.New("missing")
		}
		require.Equal(t, embedlocal.Granite30MModel, opts.Model)
		close(started)
		select {
		case <-resume:
			return embedlocal.Installation{DataDir: opts.DataDir}, nil
		case <-ctx.Done():
			return embedlocal.Installation{}, ctx.Err()
		}
	}
	localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		if opts.DataDir == "" || opts.Model != embedlocal.Granite30MModel {
			return "", embedlocal.ErrNotFound
		}
		return "http://127.0.0.1:1/v1", nil
	}
	serving, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, serving.Close()) })
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "migration did not start")
	}
	select {
	case release := <-serving.Scheduler.dirty:
		release()
		require.FailNow(t, "build queued before download finished")
	default:
	}
	// Consume the startup notification while the download is in flight.
	select {
	case release := <-serving.RecallScheduler.dirty:
		release()
	case <-time.After(5 * time.Second):
		require.FailNow(t, "startup did not queue a recall build")
	}
	close(resume)
	select {
	case release := <-serving.RecallScheduler.dirty:
		release()
	case <-time.After(5 * time.Second):
		require.FailNow(t, "migration did not queue a recall build")
	}
	select {
	case release := <-serving.Scheduler.dirty:
		release()
	case <-time.After(5 * time.Second):
		require.FailNow(t, "migration did not queue a build")
	}
}

func TestSetupVectorServingMigratesRecallOnlyNomic(t *testing.T) {
	setTestHome(t, t.TempDir())
	dir := testDataDir(t)
	writeTestConfig(t, dir, "[vector]\nenabled = true\n")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	cfg.Vector.Embed.Recall = true
	cfg.Vector.Embed.RunAfterSync = new(false)
	cfg.Vector.Embed.BackstopInterval = "0s"
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	ix, err := vector.OpenSpec(t.Context(), cfg.Vector.ResolvedDBPath(dir), vector.RecallIndexSpec(), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	old := cfg.Vector.Embeddings
	old.Model = embedlocal.TextModel
	_, err = ix.EnsureGeneration(t.Context(), vectorGeneration(old), sqlitevec.StateBuilding)
	require.NoError(t, err)
	require.NoError(t, ix.Close())
	oldInstall, oldEndpoint := installLocalEmbeddings, localEmbeddingEndpoint
	t.Cleanup(func() { installLocalEmbeddings, localEmbeddingEndpoint = oldInstall, oldEndpoint })
	started, resume := make(chan struct{}), make(chan struct{})
	installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		if opts.Confirm == nil {
			return embedlocal.Installation{}, errors.New("missing")
		}
		require.Equal(t, embedlocal.Granite30MModel, opts.Model)
		close(started)
		select {
		case <-resume:
			return embedlocal.Installation{DataDir: opts.DataDir}, nil
		case <-ctx.Done():
			return embedlocal.Installation{}, ctx.Err()
		}
	}
	localEmbeddingEndpoint = func(_ context.Context, opts embedlocal.Options) (string, error) {
		if opts.DataDir == "" || opts.Model != embedlocal.Granite30MModel {
			return "", embedlocal.ErrNotFound
		}
		return "http://127.0.0.1:1/v1", nil
	}
	serving, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, serving.Close()) })
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "migration did not start")
	}
	select {
	case release := <-serving.Scheduler.dirty:
		release()
		require.FailNow(t, "build queued before download finished")
	default:
	}
	// Consume the startup notification while the download is in flight.
	select {
	case release := <-serving.RecallScheduler.dirty:
		release()
	case <-time.After(5 * time.Second):
		require.FailNow(t, "startup did not queue a recall build")
	}
	close(resume)
	select {
	case release := <-serving.RecallScheduler.dirty:
		release()
	case <-time.After(5 * time.Second):
		require.FailNow(t, "migration did not queue a recall build")
	}
	select {
	case release := <-serving.Scheduler.dirty:
		release()
		require.FailNow(t, "migration queued a disabled message build")
	default:
	}
}

func TestSetupVectorServingMigratesOnlyAutomaticIndexes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		recall bool
		idle   vector.IndexSpec
	}{
		{"manual message index", true, vector.MessageIndexSpec()},
		{"disabled recall index", false, vector.RecallIndexSpec()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			writeTestConfig(t, dir, "[vector]\nenabled = true\n")
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			cfg.Vector.Embed.Recall = tc.recall
			// Only one of the two indexes is built automatically.
			cfg.Vector.Embed.RunAfterSync = new(!tc.recall)
			cfg.Vector.Embed.BackstopInterval = "0s"
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			ix, err := vector.OpenSpec(t.Context(), cfg.Vector.ResolvedDBPath(dir), tc.idle, false, cfg.Vector.Embeddings.MaxInputChars)
			require.NoError(t, err)
			old := cfg.Vector.Embeddings
			old.Model = embedlocal.TextModel
			_, err = ix.EnsureGeneration(t.Context(), vectorGeneration(old), sqlitevec.StateBuilding)
			require.NoError(t, err)
			require.NoError(t, ix.Close())
			oldInstall := installLocalEmbeddings
			t.Cleanup(func() { installLocalEmbeddings = oldInstall })
			downloads := make(chan bool, 1)
			installLocalEmbeddings = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				downloads <- opts.Model == embedlocal.Granite30MModel
				return embedlocal.Installation{}, errors.New("missing")
			}
			serving, err := setupVectorServing(t.Context(), cfg, database, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, serving.Close()) })
			select {
			case download := <-downloads:
				assert.False(t, download, "an index that isn't built automatically started a migration")
			case <-time.After(5 * time.Second):
				require.FailNow(t, "migration check did not run")
			}
		})
	}
}

func TestMigrationRetryAllowsIdleShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setTestHome(t, t.TempDir())
		ix, err := vector.Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"), false, 4000)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, ix.Close()) })
		_, err = ix.EnsureGeneration(t.Context(), kitvec.Generation{Model: embedlocal.TextModel, Dimensions: 768}, sqlitevec.StateBuilding)
		require.NoError(t, err)
		oldInstall := installLocalEmbeddings
		t.Cleanup(func() { installLocalEmbeddings = oldInstall })
		attempted := make(chan struct{}, 1)
		installLocalEmbeddings = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			if opts.Confirm != nil {
				require.Equal(t, embedlocal.Granite30MModel, opts.Model)
				attempted <- struct{}{}
			}
			return embedlocal.Installation{}, errors.New("download failed")
		}
		idled := make(chan struct{})
		tracker := server.NewIdleTracker(50*time.Millisecond, func() { close(idled) })
		ctx, cancel := context.WithCancel(t.Context())
		trackerDone, migrated := make(chan struct{}), make(chan struct{})
		go func() { defer close(trackerDone); tracker.Run(ctx) }()
		go func() {
			defer close(migrated)
			migrateLocalModel(ctx, tracker, func() {}, time.Hour, ix)
		}()
		t.Cleanup(func() { cancel(); <-trackerDone; <-migrated })
		<-attempted
		<-idled
	})
}

func TestManualLocalModelRepair(t *testing.T) {
	oldInspect, oldInstall := inspectLocalEmbeddings, installLocalEmbeddings
	t.Cleanup(func() { inspectLocalEmbeddings, installLocalEmbeddings = oldInspect, oldInstall })
	t.Run("retry and external restore", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dir := testDataDir(t)
			writeTestConfig(t, dir, "[vector]\nenabled=true\n[vector.embeddings]\nmodel='nomic-embed-text'\ndimension=768\n[vector.embed]\nrun_after_sync=false\nbackstop_interval='off'\n")
			cfg, err := config.LoadReadOnly()
			require.NoError(t, err)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			attempts := 0
			restored := false
			inspectLocalEmbeddings = func(_ context.Context, opts embedlocal.Options) (embedlocal.Status, error) {
				assert.False(t, opts.SkipOllama)
				if restored {
					return embedlocal.Status{}, nil
				}
				return embedlocal.Status{DownloadBytes: 100, OllamaAvailable: attempts == 2}, nil
			}
			installLocalEmbeddings = func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				assert.Equal(t, embedlocal.TextModel, opts.Model)
				if ok, err := opts.Confirm(t.Context(), 100); !ok {
					return embedlocal.Installation{}, err
				}
				assert.True(t, opts.SkipGPUPacks)
				attempts++
				if attempts == 1 {
					return embedlocal.Installation{}, errors.New("network offline")
				}
				return embedlocal.Installation{}, nil
			}
			owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
			require.NoError(t, err)
			defer func() { require.NoError(t, owner.Close()) }()
			if _, err := embedassets.CurrentBundle(); err != nil {
				assert.Nil(t, owner.repairDone, "Ollama discovery must work without a downloadable server")
				return
			}

			synctest.Wait()
			status, err := owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.False(t, status.Installing)
			assert.Equal(t, "AgentsView couldn't check or download the search model and will keep trying: network offline", status.Error)
			assert.Empty(t, status.Action)
			synctest.Sleep(time.Minute)
			synctest.Wait()
			assert.Equal(t, 2, attempts)
			status, err = owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.False(t, status.Installing)
			assert.Empty(t, status.Error)
			synctest.Sleep(time.Minute)
			synctest.Wait()
			assert.Equal(t, 2, attempts, "Ollama already serves Nomic")

			// Lose the model again, then restore the files outside the daemon.
			attempts = 0
			synctest.Sleep(time.Minute)
			synctest.Wait()
			require.Equal(t, 1, attempts)
			restored = true
			synctest.Sleep(time.Minute)
			synctest.Wait()
			status, err = owner.SetupStatus(t.Context())
			require.NoError(t, err)
			assert.Empty(t, status.Error)
			assert.Equal(t, 1, attempts)
		})
	})
	t.Run("restore before the next check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
				return embedlocal.Status{DownloadBytes: 100}, nil
			}
			installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				approved, _ := opts.Confirm(ctx, 100)
				assert.False(t, approved, "a working server should not be upgraded")
				return embedlocal.Installation{Executable: "cached"}, nil
			}
			fake := &fakeEmbedManager{results: []fakeTryBuildResult{{started: true, err: errLocalModelMissing}, {started: true}}}
			scheduler := newEmbedScheduler(fake, time.Second, 0, false, nil)
			ctx, cancel := context.WithCancel(t.Context())
			owner := &liveVectorServing{ctx: ctx, repairDone: make(chan struct{}), serving: vectorServing{Scheduler: scheduler, RecallScheduler: newEmbedScheduler(&fakeEmbedManager{}, time.Second, 0, false, nil)}}
			go scheduler.Run(ctx)
			go owner.repairLocalModel(embedlocal.Options{Model: embedlocal.Granite30MModel})
			defer func() { cancel(); <-owner.repairDone; scheduler.Stop() }()
			synctest.Wait()
			scheduler.Notify()
			synctest.Sleep(time.Second)
			synctest.Wait()
			assert.Equal(t, 1, fake.callCount())
			synctest.Sleep(2 * time.Minute)
			synctest.Wait()
			assert.Equal(t, 2, fake.callCount(), "only the skipped build should be replayed")
		})
	})
}

func TestStockOllamaMigratesWithoutRestart(t *testing.T) {
	if _, err := embedassets.CurrentBundle(); err != nil {
		t.Skip(err)
	}
	for _, scenario := range []string{"offline", "aborted switch", "save failure", "open failure", "manual recall"} {
		t.Run(scenario, func(t *testing.T) { testStockOllamaMigration(t, scenario) })
	}
}

func testStockOllamaMigration(t *testing.T, scenario string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		setTestHome(t, t.TempDir())
		t.Setenv("LLAMA_CACHE", t.TempDir())
		dir := testDataDir(t)
		const stock = "[vector]\nenabled=true\n[vector.embeddings]\nmodel='nomic-embed-text'\ndimension=768\n[vector.embeddings.servers.local]\nendpoint='http://localhost:11434/v1'\n"
		writeTestConfig(t, dir, stock)
		cfg, err := config.LoadReadOnly()
		require.NoError(t, err)
		database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
		if scenario == "manual recall" {
			ix, err := vector.OpenSpec(t.Context(), cfg.Vector.ResolvedDBPath(dir), vector.RecallIndexSpec(), false, cfg.Vector.Embeddings.MaxInputChars)
			require.NoError(t, err)
			_, err = ix.EnsureGeneration(t.Context(), vectorGeneration(cfg.Vector.Embeddings), sqlitevec.StateActive)
			require.NoError(t, err)
			require.NoError(t, ix.Close())
		}
		inspect := inspectLocalEmbeddings
		defer func() { inspectLocalEmbeddings = inspect }()
		inspectLocalEmbeddings = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
		old := installLocalEmbeddings
		defer func() { installLocalEmbeddings = old }()
		attempts := 0
		installLocalEmbeddings = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
			if opts.Model != embedlocal.Granite30MModel {
				return embedlocal.Installation{}, errors.New("not installed")
			}
			ok, err := opts.Confirm(ctx, 100)
			if !ok {
				return embedlocal.Installation{}, err
			}
			attempts++
			if attempts == 1 {
				return embedlocal.Installation{}, errors.New("offline")
			}
			return embedlocal.Installation{}, nil
		}
		owner, err := newLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
		require.NoError(t, err)
		defer func() { require.NoError(t, owner.Close()) }()
		synctest.Wait()
		assert.Equal(t, 1, attempts)
		assert.Equal(t, "nomic-embed-text", owner.cfg.Vector.Embeddings.Model)
		status, err := owner.SetupStatus(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "AgentsView couldn't check or download the search model and will keep trying: offline", status.Error)
		ollama := owner.Manager("")
		require.NotNil(t, ollama)
		retry := scenario == "save failure" || scenario == "open failure"
		if retry {
			if scenario == "save failure" {
				writeTestConfig(t, dir, "[invalid")
			} else {
				owner.cfg.Vector.DBPath = dir
			}
			synctest.Sleep(time.Minute)
			synctest.Wait()
			assert.Same(t, ollama, owner.Manager(""))
			assert.NotEmpty(t, owner.RepairError())
			if scenario == "save failure" {
				writeTestConfig(t, dir, stock)
			} else {
				reloaded, err := config.LoadReadOnly()
				require.NoError(t, err)
				require.Equal(t, embedlocal.Granite30MModel, reloaded.Vector.Embeddings.Model)
				owner.cfg.Vector.DBPath = cfg.Vector.DBPath
			}
		}
		if scenario == "aborted switch" {
			release, _, err := owner.PauseBuilds(t.Context(), nil)
			require.NoError(t, err)
			synctest.Sleep(time.Minute)
			synctest.Wait()
			assert.Same(t, ollama, owner.Manager(""))
			release()
		}
		synctest.Sleep(time.Minute)
		synctest.Wait()
		if !retry {
			assert.Equal(t, 2, attempts)
		}
		require.NotNil(t, owner.Manager(""))
		require.NotSame(t, ollama, owner.Manager(""))
		assert.Equal(t, embedlocal.Granite30MModel, owner.cfg.Vector.Embeddings.Model)
		_, server, err := owner.cfg.Vector.Embeddings.Server("")
		require.NoError(t, err)
		assert.True(t, server.Local)
		status, err = owner.SetupStatus(t.Context())
		require.NoError(t, err)
		assert.Empty(t, status.Error)
		if scenario == "manual recall" {
			fake := &fakeEmbedManager{}
			owner.serving.RecallScheduler.mgr = fake
			synctest.Sleep(embedDebounceInterval)
			synctest.Wait()
			assert.Equal(t, 1, fake.callCount(), "Granite should start rebuilding the manual Recall index")
		}
		// The empty cache simulates losing the model after migration.
		reloaded, err := config.LoadReadOnly()
		require.NoError(t, err)
		assert.Equal(t, embedlocal.Granite30MModel, reloaded.Vector.Embeddings.Model)
	})
}

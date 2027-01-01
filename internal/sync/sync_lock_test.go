package sync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestEngineSyncLockYieldWithoutWaitersKeepsLock(t *testing.T) {
	t.Parallel()
	var lock engineSyncLock
	lock.Lock()
	ran := false
	assert.False(t, lock.yield(func() { ran = true }))
	assert.False(t, ran, "beforeRelease runs only when the lock changes hands")
	assert.False(t, lock.TryLock(), "a yield with no waiters must keep the lock held")
	lock.Unlock()
}

// TestEngineSyncLockYieldHandsLockToBlockedWaiter pins the handoff that
// sync.Mutex alone does not give: the yielding holder resumes only after the
// goroutine already blocked in Lock has run its critical section.
func TestEngineSyncLockYieldHandsLockToBlockedWaiter(t *testing.T) {
	t.Parallel()
	var lock engineSyncLock
	lock.Lock()
	order := make(chan string, 3)
	waiterDone := make(chan struct{})
	go func() {
		defer close(waiterDone)
		lock.Lock()
		order <- "waiter"
		lock.Unlock()
	}()
	require.Eventually(t, func() bool { return lock.waiting() == 1 },
		10*time.Second, time.Millisecond)

	assert.True(t, lock.yield(func() { order <- "before-release" }))
	order <- "holder"
	lock.Unlock()
	testutil.RequireReceiveWithin(t, waiterDone, 10*time.Second)

	got := []string{<-order, <-order, <-order}
	assert.Equal(t, []string{"before-release", "waiter", "holder"}, got)
	assert.Zero(t, lock.waiting())
}

// TestEngineSyncLockYieldAdmitsEveryCallerWaitingAtTheBoundary covers a short
// maintenance call and a watcher sync that are both waiting when a poll pass
// yields. Both must run, oldest first, before the yielder resumes; the first
// one finishing must not let the yielder back in ahead of the second.
func TestEngineSyncLockYieldAdmitsEveryCallerWaitingAtTheBoundary(t *testing.T) {
	t.Parallel()
	var lock engineSyncLock
	lock.Lock()
	order := make(chan string, 4)
	var done [2]chan struct{}
	for i, name := range []string{"maintenance", "watcher"} {
		done[i] = make(chan struct{})
		go func() {
			defer close(done[i])
			lock.Lock()
			order <- name
			lock.Unlock()
		}()
		// Queue them in a known order.
		require.Eventually(t, func() bool { return lock.waiting() == i+1 },
			10*time.Second, time.Millisecond)
	}

	assert.True(t, lock.yield(nil))
	order <- "holder"
	lock.Unlock()
	for _, ch := range done {
		testutil.RequireReceiveWithin(t, ch, 10*time.Second)
	}

	got := []string{<-order, <-order, <-order}
	assert.Equal(t, []string{"maintenance", "watcher", "holder"}, got,
		"callers waiting at the yield run oldest first, before the yielder resumes")
}

// TestEngineSyncLockOverlappingYieldsAllResume covers two grouped passes on
// one engine that both yield while another sync waits. Each yield must hand
// the lock on and resume later; neither may strand the other.
func TestEngineSyncLockOverlappingYieldsAllResume(t *testing.T) {
	t.Parallel()
	var lock engineSyncLock
	lock.Lock() // pass A
	order := make(chan string, 8)
	passBDone := make(chan struct{})
	syncDone := make(chan struct{})
	go func() {
		defer close(passBDone)
		lock.Lock()
		order <- "B-group-1"
		lock.yield(nil)
		order <- "B-group-2"
		lock.Unlock()
	}()
	require.Eventually(t, func() bool { return lock.waiting() == 1 },
		10*time.Second, time.Millisecond)
	go func() {
		defer close(syncDone)
		lock.Lock()
		order <- "sync"
		lock.Unlock()
	}()
	require.Eventually(t, func() bool { return lock.waiting() == 2 },
		10*time.Second, time.Millisecond)

	assert.True(t, lock.yield(nil))
	order <- "A-group-2"
	lock.Unlock()
	testutil.RequireReceiveWithin(t, passBDone, 10*time.Second)
	testutil.RequireReceiveWithin(t, syncDone, 10*time.Second)

	got := make([]string, 0, 4)
	for range 4 {
		got = append(got, <-order)
	}
	assert.Equal(t, []string{"B-group-1", "sync"}, got[:2],
		"the passes' next groups wait for the sync queued at the first yield")
	assert.ElementsMatch(t, []string{"A-group-2", "B-group-2"}, got[2:])
	assert.Zero(t, lock.waiting())
	assert.True(t, lock.TryLock(), "the lock is free once both passes finish")
	lock.Unlock()
}

func TestEngineSyncLockLiveYieldAheadOfMaintenance(t *testing.T) {
	waitFor := func(t *testing.T, lock *engineSyncLock, count int) {
		t.Helper()
		require.Eventually(t, func() bool { return lock.waiting() == count }, 10*time.Second, time.Millisecond)
	}
	t.Run("ordinary-first", func(t *testing.T) {
		var lock engineSyncLock
		lock.Lock()
		entered := make(chan struct{})
		done := make(chan struct{})
		go func() { lock.Lock(); close(entered); lock.Unlock(); close(done) }()
		waitFor(t, &lock, 1)
		assert.False(t, lock.yieldLive(nil))
		lock.Unlock()
		testutil.RequireReceiveWithin(t, entered, 10*time.Second)
		testutil.RequireReceiveWithin(t, done, 10*time.Second)
	})
	t.Run("live-first", func(t *testing.T) {
		var lock engineSyncLock
		lock.Lock()
		arrivals := lock.liveArrivals()
		order := make(chan string, 3)
		done := make(chan struct{}, 2)
		go func() { lock.LockLive(); order <- "live"; lock.Unlock(); done <- struct{}{} }()
		waitFor(t, &lock, 1)
		testutil.RequireReceiveWithin(t, arrivals, 10*time.Second)
		go func() { lock.Lock(); order <- "maintenance"; lock.Unlock(); done <- struct{}{} }()
		waitFor(t, &lock, 2)
		require.True(t, lock.yieldLive(nil))
		order <- "holder"
		lock.Unlock()
		testutil.RequireReceiveWithin(t, done, 10*time.Second)
		testutil.RequireReceiveWithin(t, done, 10*time.Second)
		assert.Equal(t, []string{"live", "holder", "maintenance"}, []string{<-order, <-order, <-order})
	})
	t.Run("live-waiters-before-ordinary", func(t *testing.T) {
		var lock engineSyncLock
		lock.Lock()
		order := make(chan string, 3)
		done := make(chan struct{}, 3)
		go func() { lock.Lock(); order <- "maintenance"; lock.Unlock(); done <- struct{}{} }()
		waitFor(t, &lock, 1)
		for i, name := range []string{"live-a", "live-b"} {
			go func() { lock.LockLive(); order <- name; lock.Unlock(); done <- struct{}{} }()
			waitFor(t, &lock, i+2)
		}
		require.True(t, lock.liveWaiting())
		lock.Unlock()
		for range 3 {
			testutil.RequireReceiveWithin(t, done, 10*time.Second)
		}
		assert.Equal(t, []string{"live-a", "live-b", "maintenance"}, []string{<-order, <-order, <-order})
	})
	t.Run("later-live-after-suspended-holder", func(t *testing.T) {
		var lock engineSyncLock
		lock.Lock()
		order := make(chan string, 3)
		done := make(chan struct{}, 2)
		holding, release := make(chan struct{}), make(chan struct{})
		go func() {
			lock.LockLive()
			order <- "live-a"
			close(holding)
			<-release
			lock.Unlock()
			done <- struct{}{}
		}()
		waitFor(t, &lock, 1)
		resumed := make(chan bool, 1)
		go func() { resumed <- lock.yieldLive(nil) }()
		testutil.RequireReceiveWithin(t, holding, 10*time.Second)
		// The holder is suspended behind live-a; live-b arrives after it yielded.
		go func() { lock.LockLive(); order <- "live-b"; lock.Unlock(); done <- struct{}{} }()
		waitFor(t, &lock, 2)
		close(release)
		require.True(t, testutil.RequireReceiveWithin(t, resumed, 10*time.Second))
		order <- "holder"
		lock.Unlock()
		testutil.RequireReceiveWithin(t, done, 10*time.Second)
		testutil.RequireReceiveWithin(t, done, 10*time.Second)
		assert.Equal(t, []string{"live-a", "holder", "live-b"}, []string{<-order, <-order, <-order})
	})
}

func TestEngineSyncLockCancelWaiter(t *testing.T) {
	t.Parallel()
	for _, race := range []bool{false, true} {
		var lock engineSyncLock
		lock.Lock()
		ctx, cancel := context.WithCancel(t.Context())
		first := make(chan error, 1)
		order := make(chan string, 2)
		go func() {
			err := lock.lock(ctx, true)
			if err == nil {
				lock.Unlock()
			}
			first <- err
		}()
		require.Eventually(t, func() bool { return lock.waiting() == 1 }, 5*time.Second, time.Millisecond)
		for i, name := range []string{"ordinary", "live"} {
			go func() {
				if name == "live" {
					lock.LockLive()
				} else {
					lock.Lock()
				}
				order <- name
				lock.Unlock()
			}()
			require.Eventually(t, func() bool { return lock.waiting() == i+2 }, 5*time.Second, time.Millisecond)
		}
		cancel()
		if race {
			lock.Unlock()
			if err := testutil.RequireReceiveWithin(t, first, 5*time.Second); err != nil {
				require.ErrorIs(t, err, context.Canceled)
			}
		} else {
			require.ErrorIs(t, testutil.RequireReceiveWithin(t, first, 5*time.Second), context.Canceled)
			assert.Equal(t, 2, lock.waiting())
			lock.Unlock()
		}
		assert.Equal(t, "live", testutil.RequireReceiveWithin(t, order, 5*time.Second))
		assert.Equal(t, "ordinary", testutil.RequireReceiveWithin(t, order, 5*time.Second))
		require.Eventually(t, lock.TryLock, 5*time.Second, time.Millisecond)
		lock.Unlock()
	}
}

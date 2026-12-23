package kept

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
)

func TestFlightsSharesBuildAfterOneWaiterCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		group := &Flights[activity.CandidateArtifacts]{}
		started := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseBuild := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseBuild)
		var builds atomic.Int32
		build := func(ctx context.Context) (activity.CandidateArtifacts, error) {
			if builds.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				return activity.CandidateArtifacts{Sessions: []activity.SessionRow{{SessionID: "ok"}}}, nil
			case <-ctx.Done():
				return activity.CandidateArtifacts{}, ctx.Err()
			}
		}
		firstCtx, cancelFirst := context.WithCancel(t.Context())
		firstDone := make(chan error, 1)
		go func() {
			_, err := group.Do(firstCtx, "same", build)
			firstDone <- err
		}()
		<-started
		type result struct {
			artifacts activity.CandidateArtifacts
			err       error
		}
		secondDone := make(chan result, 1)
		go func() {
			artifacts, err := group.Do(t.Context(), "same", build)
			secondDone <- result{artifacts: artifacts, err: err}
		}()
		synctest.Wait()
		group.mu.Lock()
		sameFlight := group.flights["same"]
		sameWaiters := 0
		if sameFlight != nil {
			sameWaiters = sameFlight.waiters
		}
		group.mu.Unlock()
		require.NotNil(t, sameFlight)
		require.Equal(t, 2, sameWaiters)
		cancelFirst()
		require.ErrorIs(t, <-firstDone, context.Canceled)
		releaseBuild()
		second := <-secondDone
		require.NoError(t, second.err)
		require.Equal(t, "ok", second.artifacts.Sessions[0].SessionID)
		require.Equal(t, int32(1), builds.Load())
	})
}

func TestFlightsCancelsAbandonedBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		group := &Flights[activity.CandidateArtifacts]{}
		buildCanceled := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := group.Do(ctx, "abandoned", func(ctx context.Context) (
				activity.CandidateArtifacts, error,
			) {
				<-ctx.Done()
				close(buildCanceled)
				return activity.CandidateArtifacts{}, ctx.Err()
			})
			done <- err
		}()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		synctest.Wait()
		select {
		case <-buildCanceled:
		default:
			require.FailNow(t, "abandoned build was not canceled")
		}
	})
}

func TestFlightsStopWaitsForAbandonedBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		group := &Flights[int]{}
		started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := group.Do(ctx, "cache", func(ctx context.Context) (int, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-release
				return 0, ctx.Err()
			})
			result <- err
		}()
		<-started
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		<-canceled
		stopped := make(chan error, 1)
		go func() { stopped <- group.Stop(t.Context()) }()
		synctest.Wait()
		select {
		case <-stopped:
			require.FailNow(t, "Stop returned before the abandoned load finished")
		default:
		}
		_, err := group.Do(t.Context(), "new", func(context.Context) (int, error) { return 0, nil })
		require.ErrorIs(t, err, ErrStopped)
		close(release)
		require.NoError(t, <-stopped)
	})
}

func TestFlightsStartsFreshAfterLastWaiterCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		group := &Flights[activity.CandidateArtifacts]{}
		firstStarted := make(chan struct{})
		firstCanceled := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondStarted := make(chan struct{})
		releaseSecond := make(chan struct{})
		var releaseFirstOnce, releaseSecondOnce sync.Once
		t.Cleanup(func() {
			releaseFirstOnce.Do(func() { close(releaseFirst) })
			releaseSecondOnce.Do(func() { close(releaseSecond) })
		})
		var builds atomic.Int32
		build := func(ctx context.Context) (activity.CandidateArtifacts, error) {
			switch builds.Add(1) {
			case 1:
				close(firstStarted)
				<-ctx.Done()
				close(firstCanceled)
				<-releaseFirst
				return activity.CandidateArtifacts{}, ctx.Err()
			case 2:
				close(secondStarted)
				<-releaseSecond
				return activity.CandidateArtifacts{
					Sessions: []activity.SessionRow{{SessionID: "fresh"}},
				}, nil
			default:
				return activity.CandidateArtifacts{
					Sessions: []activity.SessionRow{{SessionID: "duplicate"}},
				}, nil
			}
		}

		firstCtx, cancelFirst := context.WithCancel(t.Context())
		firstDone := make(chan error, 1)
		go func() {
			_, err := group.Do(firstCtx, "same", build)
			firstDone <- err
		}()
		synctest.Wait()
		select {
		case <-firstStarted:
		default:
			require.FailNow(t, "first build did not start")
		}
		group.mu.Lock()
		firstFlight := group.flights["same"]
		group.mu.Unlock()
		require.NotNil(t, firstFlight)

		cancelFirst()
		require.ErrorIs(t, <-firstDone, context.Canceled)
		synctest.Wait()
		select {
		case <-firstCanceled:
		default:
			require.FailNow(t, "abandoned build was not canceled")
		}

		type result struct {
			artifacts activity.CandidateArtifacts
			err       error
		}
		secondDone := make(chan result, 1)
		go func() {
			artifacts, err := group.Do(t.Context(), "same", build)
			secondDone <- result{artifacts: artifacts, err: err}
		}()
		synctest.Wait()
		select {
		case <-secondStarted:
		default:
			require.FailNow(t, "replacement request joined the canceled flight")
		}
		group.mu.Lock()
		secondFlight := group.flights["same"]
		group.mu.Unlock()
		require.NotNil(t, secondFlight)
		require.NotSame(t, firstFlight, secondFlight)

		releaseFirstOnce.Do(func() { close(releaseFirst) })
		synctest.Wait()
		select {
		case <-firstFlight.done:
		default:
			require.FailNow(t, "canceled flight did not exit")
		}
		group.mu.Lock()
		currentFlight := group.flights["same"]
		group.mu.Unlock()
		require.Same(t, secondFlight, currentFlight,
			"old build completion must not delete its replacement")

		thirdDone := make(chan result, 1)
		go func() {
			artifacts, err := group.Do(t.Context(), "same", build)
			thirdDone <- result{artifacts: artifacts, err: err}
		}()
		synctest.Wait()
		group.mu.Lock()
		currentFlight = group.flights["same"]
		currentWaiters := secondFlight.waiters
		group.mu.Unlock()
		require.Same(t, secondFlight, currentFlight)
		require.Equal(t, 2, currentWaiters)
		releaseSecondOnce.Do(func() { close(releaseSecond) })

		for _, completed := range []result{<-secondDone, <-thirdDone} {
			require.NoError(t, completed.err)
			require.Len(t, completed.artifacts.Sessions, 1)
			require.Equal(t, "fresh", completed.artifacts.Sessions[0].SessionID)
		}
		require.Equal(t, int32(2), builds.Load())
	})
}

// holdProbe is a one-place Flights whose build reports whether it still runs.
type holdProbe struct {
	group   Flights[string]
	placed  atomic.Int32
	builds  atomic.Int32
	stopped atomic.Int32
	finish  chan struct{}
}

func newHoldProbe() *holdProbe {
	p := &holdProbe{finish: make(chan struct{})}
	p.group.Hold = func() (func(), bool) {
		if !p.placed.CompareAndSwap(0, 1) {
			return nil, false
		}
		return func() { p.placed.Store(0) }, true
	}
	return p
}

func (p *holdProbe) build(ctx context.Context) (string, error) {
	p.builds.Add(1)
	select {
	case <-p.finish:
		return "finished", nil
	case <-ctx.Done():
		p.stopped.Add(1)
		return "", ctx.Err()
	}
}

func (p *holdProbe) timeOut(t *testing.T, ctx context.Context, key string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err := p.group.Do(ctx, key, p.build)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	synctest.Wait()
}

func TestFlightsHeldBuild(t *testing.T) {
	t.Run("joined and finished", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newHoldProbe()
			p.timeOut(t, t.Context(), "slow")
			p.timeOut(t, t.Context(), "slow")
			ctx, cancel := context.WithCancel(t.Context())
			left := make(chan error, 1)
			go func() {
				_, err := p.group.Do(ctx, "slow", p.build)
				left <- err
			}()
			synctest.Wait()
			cancel()
			require.ErrorIs(t, <-left, context.Canceled)
			synctest.Wait()
			require.Zero(t, p.stopped.Load())

			// The only place is taken, so another slow build is canceled.
			p.timeOut(t, t.Context(), "other")
			require.Equal(t, int32(1), p.stopped.Load())

			close(p.finish)
			synctest.Wait()
			require.Zero(t, p.placed.Load())
			require.Equal(t, int32(2), p.builds.Load())
		})
	})
	t.Run("another waiter times out first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newHoldProbe()
			ctx, cancel := context.WithCancel(t.Context())
			left := make(chan error, 1)
			go func() {
				_, err := p.group.Do(ctx, "slow", p.build)
				left <- err
			}()
			synctest.Wait()
			p.timeOut(t, t.Context(), "slow")
			cancel()
			require.ErrorIs(t, <-left, context.Canceled)
			synctest.Wait()
			require.Zero(t, p.stopped.Load())

			close(p.finish)
			synctest.Wait()
			require.Zero(t, p.stopped.Load())
			require.Zero(t, p.placed.Load())
			require.Equal(t, int32(1), p.builds.Load())
		})
	})
	t.Run("CancelHeld", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newHoldProbe()
			p.timeOut(t, t.Context(), "slow")
			p.group.CancelHeld()
			synctest.Wait()
			require.Equal(t, int32(1), p.stopped.Load())
			require.Zero(t, p.placed.Load())
		})
	})
	t.Run("NoHold", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newHoldProbe()
			p.timeOut(t, NoHold(t.Context()), "slow")
			require.Equal(t, int32(1), p.stopped.Load())
		})
	})
}

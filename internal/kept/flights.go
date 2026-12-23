package kept

import (
	"context"
	"errors"
	"sync"
)

type sharedFlight[T any] struct {
	cancel    context.CancelFunc
	done      chan struct{}
	waiters   int
	artifacts T
	err       error
	unhold    func() // non-nil once the flight is held
}

type noHoldKey struct{}

// ErrStopped means the owner no longer accepts new shared loads.
var ErrStopped = errors.New("shared loads stopped")

// NoHold marks a waiter whose deadline must not keep a load running, such as
// one whose selection no later request can match.
func NoHold(ctx context.Context) context.Context {
	return context.WithValue(ctx, noHoldKey{}, true)
}

// Flights shares a load until it finishes or its last waiter leaves.
// Its zero value is ready to use.
type Flights[T any] struct {
	// Hold, when set, grants a place for a load once a waiter's deadline
	// passed. A load with a place keeps running and stays joinable until it
	// finishes or CancelHeld stops it. It is called with the group locked.
	// Set it before the first Do call.
	Hold func() (release func(), ok bool)

	mu      sync.Mutex
	flights map[string]*sharedFlight[T]
	active  map[*sharedFlight[T]]struct{}
	stopped bool
}

func (group *Flights[T]) Do(
	ctx context.Context,
	key string,
	build func(context.Context) (T, error),
) (T, error) {
	group.mu.Lock()
	if group.stopped {
		group.mu.Unlock()
		var zero T
		return zero, ErrStopped
	}
	if group.flights == nil {
		group.flights = make(map[string]*sharedFlight[T])
		group.active = make(map[*sharedFlight[T]]struct{})
	}
	flight := group.flights[key]
	if flight == nil {
		// The shared build belongs to no single waiter, so it carries none
		// of their request values. Release cancels it when the last waiter
		// leaves, unless the flight is held.
		buildCtx, cancel := context.WithCancel(context.Background())
		flight = &sharedFlight[T]{
			cancel: cancel, done: make(chan struct{}), waiters: 1,
		}
		group.flights[key] = flight
		group.active[flight] = struct{}{}
		go func(active *sharedFlight[T]) {
			defer cancel()
			active.artifacts, active.err = build(buildCtx)
			group.mu.Lock()
			if group.flights[key] == active {
				delete(group.flights, key)
			}
			if active.unhold != nil {
				active.unhold()
			}
			delete(group.active, active)
			close(active.done)
			group.mu.Unlock()
		}(flight)
	} else {
		flight.waiters++
	}
	group.mu.Unlock()

	select {
	case <-flight.done:
		group.release(key, flight, nil)
		return flight.artifacts, flight.err
	case <-ctx.Done():
		group.release(key, flight, ctx)
		var zero T
		return zero, ctx.Err()
	}
}

// Stop cancels all loads, including abandoned ones, and waits for them to exit.
// Future loads are rejected because the owner is closing.
func (group *Flights[T]) Stop(ctx context.Context) error {
	group.mu.Lock()
	group.stopped = true
	done := make([]<-chan struct{}, 0, len(group.active))
	for flight := range group.active {
		flight.cancel()
		done = append(done, flight.done)
	}
	group.mu.Unlock()
	for _, ch := range done {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// release drops one waiter. canceled is the context of a waiter that gave up,
// and nil for one that received the result.
func (group *Flights[T]) release(
	key string, flight *sharedFlight[T], canceled context.Context,
) {
	group.mu.Lock()
	defer group.mu.Unlock()
	flight.waiters--
	if canceled == nil || flight.unhold != nil {
		return
	}
	current := group.flights[key] == flight
	if current && group.Hold != nil && canceled.Value(noHoldKey{}) == nil &&
		errors.Is(canceled.Err(), context.DeadlineExceeded) {
		if unhold, ok := group.Hold(); ok {
			flight.unhold = unhold
			return
		}
	}
	if flight.waiters > 0 {
		return
	}
	if current {
		delete(group.flights, key)
	}
	flight.cancel()
}

// CancelHeld cancels and unregisters every held load.
func (group *Flights[T]) CancelHeld() {
	group.mu.Lock()
	defer group.mu.Unlock()
	for key, flight := range group.flights {
		if flight.unhold != nil {
			delete(group.flights, key)
			flight.cancel()
		}
	}
}

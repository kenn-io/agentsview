package sync

import (
	"context"
	"errors"
	"time"
)

type writeTurnKey struct{}

type writeTurn struct {
	acquire func(context.Context) (func(), error)
	pass    context.Context
	// grace is how long a canceled pass may still wait for its turn.
	grace   time.Duration
	release func()
	err     error
}

// WithWriteTurn coordinates remote import writes with the archive owner.
func WithWriteTurn(ctx context.Context, acquire func(context.Context) (func(), error)) context.Context {
	return context.WithValue(ctx, writeTurnKey{}, &writeTurn{acquire: acquire, pass: ctx, grace: 5 * time.Second})
}

// WithFreshWriteTurn reuses the archive owner's lock without carrying over
// a failed acquisition from the previous operation.
func WithFreshWriteTurn(ctx context.Context) context.Context {
	if turn := writeTurnFrom(ctx); turn != nil {
		return WithWriteTurn(ctx, turn.acquire)
	}
	return ctx
}

func (t *writeTurn) hold(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if t.err != nil {
		return t.err
	}
	if t.release != nil {
		return nil
	}
	lockCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.pass, func() { time.AfterFunc(t.grace, cancel) })
	release, err := t.acquire(lockCtx)
	stop()
	cancel()
	if err == nil {
		t.release = release
	} else if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
		t.err = err
	}
	return err
}

func (t *writeTurn) drop() {
	if t != nil && t.release != nil {
		t.release()
		t.release = nil
	}
}

func writeTurnFrom(ctx context.Context) *writeTurn {
	t, _ := ctx.Value(writeTurnKey{}).(*writeTurn)
	return t
}

// HoldWriteTurn acquires the archive owner's lock when one is configured.
func HoldWriteTurn(ctx context.Context) (func(), error) {
	t := writeTurnFrom(ctx)
	if err := t.hold(ctx); err != nil {
		return nil, err
	}
	return t.drop, nil
}

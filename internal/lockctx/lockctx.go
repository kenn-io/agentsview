// Package lockctx takes a mutex but stops waiting when a context ends.
package lockctx

import (
	"context"
	"runtime"
	"sync"
)

// Lock takes mu in the lock's normal queue, so the caller is not starved by
// back-to-back holders, and returns ctx.Err() if ctx ends first. On success
// the caller owns mu and must unlock it. A wait that gives up leaves a
// goroutine that unlocks mu once it is granted.
func Lock(ctx context.Context, mu sync.Locker) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lock := mu.Lock
	if tracked, ok := mu.(interface{ LockFrom([]uintptr) }); ok {
		// The helper goroutine's stack cannot identify the work taking the lock.
		var pcs [8]uintptr
		n := runtime.Callers(2, pcs[:])
		lock = func() { tracked.LockFrom(pcs[:n]) }
	}
	locked := make(chan struct{})
	go func() {
		lock()
		close(locked)
	}()
	select {
	case <-locked:
		return nil
	case <-ctx.Done():
		go func() {
			<-locked
			mu.Unlock()
		}()
		return ctx.Err()
	}
}

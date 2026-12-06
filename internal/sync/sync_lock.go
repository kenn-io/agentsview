package sync

import (
	"runtime"
	"strings"
	gosync "sync"
	"sync/atomic"
	"time"
)

// engineSyncLock is the engine's exclusive sync mutex. Blocked callers are
// served strictly first in, first out: Unlock hands ownership straight to the
// oldest waiter instead of letting any goroutine race for it. That order lets
// a long background pass give the lock to live syncs at a safe boundary with
// yield. sync.Mutex cannot do this: an Unlock followed at once by Lock usually
// lets the releasing goroutine take the lock straight back.
//
// The zero value is an unlocked lock.
type engineSyncLock struct {
	state  gosync.Mutex
	locked bool
	// queue holds one channel per blocked Lock call, oldest first. Unlock
	// transfers ownership by closing the head channel.
	queue []chan struct{}
	// owner identifies the current holder for waiting syncs to report. It is
	// registered on every successful acquisition and cleared on release.
	owner atomic.Pointer[syncLockOwner]
}

// syncLockOwner identifies one engine-lock acquisition: the operation that
// holds it, what kind of work that is, and when it was acquired. Instrumented
// syncs replace the automatic identity with their operation ID and kind.
type syncLockOwner struct {
	operation uint64
	kind      syncOperationKind
	acquired  time.Time
}

func (l *engineSyncLock) Lock() {
	l.state.Lock()
	if !l.locked {
		l.locked = true
		l.registerOwner()
		l.state.Unlock()
		return
	}
	turn := make(chan struct{})
	l.queue = append(l.queue, turn)
	l.state.Unlock()
	<-turn
	// Ownership was handed over by Unlock; register now that this goroutine
	// holds the lock. A waiting sync may briefly observe no owner while the
	// lock transfers.
	l.registerOwner()
}

// TryLock takes the lock only when it is free and nobody is queued for it, so
// it never jumps ahead of a blocked caller.
func (l *engineSyncLock) TryLock() bool {
	l.state.Lock()
	defer l.state.Unlock()
	if l.locked {
		return false
	}
	l.locked = true
	l.registerOwner()
	return true
}

func (l *engineSyncLock) Unlock() {
	l.state.Lock()
	defer l.state.Unlock()
	if !l.locked {
		panic("sync: unlock of unlocked engineSyncLock")
	}
	// Clear before handing over so a fully released lock keeps no stale
	// owner, and this release cannot erase the next owner's registration.
	// The next owner registers when it wakes; a waiting sync may briefly
	// observe no owner while the lock transfers between holders.
	l.owner.Store(nil)
	if len(l.queue) == 0 {
		l.locked = false
		return
	}
	next := l.queue[0]
	l.queue[0] = nil
	l.queue = l.queue[1:]
	// Ownership passes to next; locked stays true.
	close(next)
}

// waiting reports how many callers are blocked in Lock.
func (l *engineSyncLock) waiting() int {
	l.state.Lock()
	defer l.state.Unlock()
	return len(l.queue)
}

// yield lets every caller already blocked in Lock run before the caller, which
// must hold the lock, continues. It returns false without releasing the lock
// when nobody is waiting. Otherwise it hands the lock to the oldest waiter and
// queues behind everyone waiting at that moment, so it resumes only after each
// of them has held and released the lock. beforeRelease, when set, runs while
// the lock is still held and only when the lock is about to change hands.
func (l *engineSyncLock) yield(beforeRelease func()) bool {
	if l.waiting() == 0 {
		return false
	}
	if beforeRelease != nil {
		beforeRelease()
	}
	l.Unlock()
	l.Lock()
	return true
}

// registerOwner records the current holder in the lock. The caller is named
// by its Go function, skipping the lock's own helpers so the kind names the
// real work: lockSync and lockSyncWithProgress wrap acquisition for their
// callers, yield re-acquires for its caller, and lockctx takes the lock from a
// helper goroutine whose stack cannot name the waiting caller, so it falls
// back to the generic kind. Failed try-locks never reach this, so the current
// owner stays intact.
func (l *engineSyncLock) registerOwner() {
	acquired := time.Now()
	var pcs [8]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	kind := syncOperationKind("engine_lock")
	for {
		frame, more := frames.Next()
		helper := strings.HasSuffix(frame.Function, ".(*Engine).lockSync") ||
			strings.HasSuffix(frame.Function, ".(*Engine).lockSyncWithProgress") ||
			strings.HasSuffix(frame.Function, ".(*engineSyncLock).yield") ||
			strings.Contains(frame.Function, "/lockctx.")
		if frame.Function != "" && !helper {
			name := frame.Function
			if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
				name = name[slash+1:]
			}
			kind = syncOperationKind(name)
			break
		}
		if !more {
			break
		}
	}
	l.owner.Store(&syncLockOwner{
		operation: syncOperationSequence.Add(1), kind: kind, acquired: acquired,
	})
}

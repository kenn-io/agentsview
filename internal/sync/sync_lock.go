package sync

import (
	"runtime"
	"strings"
	gosync "sync"
	"sync/atomic"
	"time"
)

// engineSyncLock is the engine's exclusive sync mutex. Live waiters precede
// ordinary waiters, with FIFO order within each group. Unlock transfers
// ownership directly, so a background pass can yield at a safe boundary
// without racing to retake the lock.
//
// The zero value is an unlocked lock.
type engineSyncLock struct {
	state  gosync.Mutex
	locked bool
	// queue holds one channel per blocked Lock call, oldest first. Unlock
	// transfers ownership by closing the head channel.
	queue   []syncLockWaiter
	arrival chan struct{}
	// owner identifies the current holder for waiting syncs to report. The
	// holder registers it after every acquisition, and every handover clears
	// it first, so a release cannot erase the next owner's registration.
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

type syncLockWaiter struct {
	turn chan struct{}
	live bool
	// suspended marks a pass waiting in yieldLive. Live callers that arrive
	// after it yielded queue behind it, so each handoff runs only the live
	// work already waiting and the pass is sure to resume.
	suspended bool
}

func (l *engineSyncLock) Lock() { l.lock(false) }

func (l *engineSyncLock) LockLive() { l.lock(true) }

func (l *engineSyncLock) lock(live bool) {
	l.state.Lock()
	if !l.locked {
		l.locked = true
		l.state.Unlock()
		l.registerOwner()
		return
	}
	turn := make(chan struct{})
	waiter := syncLockWaiter{turn: turn, live: live}
	if live {
		index := len(l.queue)
		for i, queued := range l.queue {
			if !queued.live && !queued.suspended {
				index = i
				break
			}
		}
		l.queue = append(l.queue, syncLockWaiter{})
		copy(l.queue[index+1:], l.queue[index:])
		l.queue[index] = waiter
	} else {
		l.queue = append(l.queue, waiter)
	}
	if live && l.arrival != nil {
		select {
		case l.arrival <- struct{}{}:
		default:
		}
	}
	l.state.Unlock()
	<-turn
	// The previous holder cleared its registration before handing over, so a
	// waiting sync may briefly observe no owner until this one registers.
	l.registerOwner()
}

// TryLock takes the lock only when it is free and nobody is queued for it, so
// it never jumps ahead of a blocked caller.
func (l *engineSyncLock) TryLock() bool {
	l.state.Lock()
	if l.locked {
		l.state.Unlock()
		return false
	}
	l.locked = true
	l.state.Unlock()
	l.registerOwner()
	return true
}

func (l *engineSyncLock) Unlock() {
	l.state.Lock()
	defer l.state.Unlock()
	if !l.locked {
		panic("sync: unlock of unlocked engineSyncLock")
	}
	l.owner.Store(nil)
	if len(l.queue) == 0 {
		l.locked = false
		return
	}
	next := l.queue[0]
	l.queue[0] = syncLockWaiter{}
	l.queue = l.queue[1:]
	// Ownership passes to next; locked stays true.
	close(next.turn)
}

// waiting reports how many callers are blocked in Lock.
func (l *engineSyncLock) waiting() int {
	l.state.Lock()
	defer l.state.Unlock()
	return len(l.queue)
}

func (l *engineSyncLock) liveWaiting() bool {
	l.state.Lock()
	defer l.state.Unlock()
	return len(l.queue) > 0 && l.queue[0].live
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

// liveArrivals reports that a live caller joined the queue. The receiver must
// still check yieldLive because the signal can outlive its waiter.
func (l *engineSyncLock) liveArrivals() <-chan struct{} {
	l.state.Lock()
	defer l.state.Unlock()
	if l.arrival == nil {
		l.arrival = make(chan struct{}, 1)
	}
	for _, waiter := range l.queue {
		if waiter.live {
			select {
			case l.arrival <- struct{}{}:
			default:
			}
			break
		}
	}
	return l.arrival
}

// signalLive wakes a pass waiting for live arrivals without queueing a caller.
func (l *engineSyncLock) signalLive() {
	l.state.Lock()
	defer l.state.Unlock()
	if l.arrival == nil {
		l.arrival = make(chan struct{}, 1)
	}
	select {
	case l.arrival <- struct{}{}:
	default:
	}
}

// yieldLive runs the leading live waiters, then resumes the suspended pass
// before any maintenance waiter. Live callers that arrive later wait behind
// the suspended pass, so a stream of live work cannot keep it from resuming.
func (l *engineSyncLock) yieldLive(beforeRelease func()) bool {
	l.state.Lock()
	if len(l.queue) == 0 {
		l.state.Unlock()
		return false
	}
	if !l.queue[0].live {
		l.state.Unlock()
		return false
	}
	boundary := 0
	for boundary < len(l.queue) && l.queue[boundary].live {
		boundary++
	}
	if beforeRelease != nil {
		beforeRelease()
	}
	turn := make(chan struct{})
	l.queue = append(l.queue, syncLockWaiter{})
	copy(l.queue[boundary+1:], l.queue[boundary:])
	l.queue[boundary] = syncLockWaiter{turn: turn, suspended: true}
	l.owner.Store(nil)
	next := l.queue[0]
	l.queue[0] = syncLockWaiter{}
	l.queue = l.queue[1:]
	close(next.turn)
	l.state.Unlock()
	<-turn
	l.registerOwner()
	return true
}

// registerOwner records the calling goroutine as the holder. Only the holder
// calls it, after acquiring, so it runs outside the state mutex. The kind is
// the first caller outside the lock and the engine's lock helpers, so it names
// the real work. lockctx takes the lock from a helper goroutine whose stack
// cannot name the waiting caller, so that path keeps the generic kind.
func (l *engineSyncLock) registerOwner() {
	acquired := time.Now()
	var pcs [12]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	kind := syncOperationKind("engine_lock")
	for {
		frame, more := frames.Next()
		fn := frame.Function
		helper := strings.Contains(fn, ".(*engineSyncLock).") ||
			strings.HasSuffix(fn, ".(*Engine).RunExclusive") ||
			strings.HasSuffix(fn, ".(*Engine).TryRunExclusive") ||
			strings.HasSuffix(fn, ".(*Server).SerializeArchiveWrite") ||
			strings.HasSuffix(fn, ".(*Server).tryArchiveWrite") ||
			strings.HasSuffix(fn, ".(*Engine).lockSync") ||
			strings.HasSuffix(fn, ".(*Engine).lockLiveSync") ||
			strings.HasSuffix(fn, ".(*Engine).lockSyncWithProgress")
		if strings.Contains(fn, "/lockctx.") {
			break
		}
		if fn != "" && !helper {
			kind = functionKind(fn)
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

func functionKind(fn string) syncOperationKind {
	return syncOperationKind(fn[strings.LastIndexByte(fn, '/')+1:])
}

// Capture the caller of RunExclusiveCtx or RunExclusiveFlushed before
// lock acquisition can move to a helper goroutine.
func exclusiveCallerKind() syncOperationKind {
	pc, _, _, _ := runtime.Caller(2)
	return functionKind(runtime.FuncForPC(pc).Name())
}

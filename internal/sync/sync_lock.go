package sync

import gosync "sync"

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
}

type syncLockWaiter struct {
	turn chan struct{}
	live bool
}

func (l *engineSyncLock) Lock() { l.lock(false) }

func (l *engineSyncLock) LockLive() { l.lock(true) }

func (l *engineSyncLock) lock(live bool) {
	l.state.Lock()
	if !l.locked {
		l.locked = true
		l.state.Unlock()
		return
	}
	turn := make(chan struct{})
	waiter := syncLockWaiter{turn: turn, live: live}
	if live {
		index := len(l.queue)
		for i, queued := range l.queue {
			if !queued.live {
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
	return true
}

func (l *engineSyncLock) Unlock() {
	l.state.Lock()
	defer l.state.Unlock()
	if !l.locked {
		panic("sync: unlock of unlocked engineSyncLock")
	}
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
// before any maintenance waiter. Nested live work queues ahead of suspended passes.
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
	l.queue[boundary] = syncLockWaiter{turn: turn}
	next := l.queue[0]
	l.queue[0] = syncLockWaiter{}
	l.queue = l.queue[1:]
	close(next.turn)
	l.state.Unlock()
	<-turn
	return true
}

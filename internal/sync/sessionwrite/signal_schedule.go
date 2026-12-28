// ABOUTME: Per-session debouncer for signal/secret recomputation on
// ABOUTME: the incremental write path (leading-edge run + interval flush).
package sessionwrite

import (
	"context"
	"slices"
	"sync"
	"time"
)

// SignalRecomputeInterval bounds signal recomputation triggered by
// incremental writes. Recomputing signals costs O(session history)
// (full message reload plus regex secret scan), so a streaming session
// recomputes at most once per interval, and a deferred change lands
// once the interval since the session's last recompute has passed.
//
// There is no shorter "gone quiet" flush. The daemon's watcher delivers
// a live session's appends in batches at least sync_interval apart (five
// seconds by default), so every batch would look like the end of a burst
// and recompute the whole history again.
const SignalRecomputeInterval = 10 * time.Second

// SignalScheduler coalesces per-session recompute requests. The
// first request for a session that has not recomputed within the
// interval runs inline immediately (leading edge), further requests
// within the interval are deferred, and a one-shot timer flushes each
// deferred session when its own interval ends. No timer is armed
// while nothing is pending, so an idle scheduler costs nothing.
type SignalScheduler struct {
	Interval time.Duration
	// run recomputes inline from MarkDirty, whose callers already
	// hold the engine's sync lock. exclusive wraps deferred flushes
	// (timer ticks, FlushAll), which run outside any sync operation:
	// it acquires that lock around the whole claim-and-recompute
	// pass, so sessions are never claimed out of the dirty map by a
	// goroutine that then blocks — a concurrent locked flush would
	// see an empty map and push stale rows.
	run       func(ctx context.Context, sessionID string)
	Exclusive func(flush func())
	// flushed, when set, runs outside exclusive after a timer pass
	// that recomputed a session or followed an explicit flush that
	// did. Inline runs happen inside a sync that reports its own
	// changes; an explicit flush may precede work that reports none.
	Flushed func()

	// now and AfterFunc are injectable for deterministic tests.
	// AfterFunc returns a cancel function reporting whether the
	// callback was stopped before it started running.
	Now       func() time.Time
	AfterFunc func(d time.Duration, f func()) (cancel func() bool)

	// inflight counts armed flush timers whose callbacks have not
	// finished, so stop can wait for a recompute already running
	// on the timer goroutine before its owner closes the DB.
	inflight sync.WaitGroup

	Mu    sync.Mutex
	last  map[string]time.Time // sessionID -> last recompute
	dirty map[string]struct{}  // sessions with a deferred recompute
	// unreported records an explicit flush that recomputed sessions
	// but has not yet been reported through flushed.
	unreported  bool
	timerArmed  bool
	timerAt     time.Time
	timerCancel func() bool
	stopped     bool
}

// NewSignalScheduler returns a scheduler that recomputes a session with run at
// most once per interval. Deferred recomputes run inside exclusive.
func NewSignalScheduler(
	interval time.Duration,
	run func(ctx context.Context, sessionID string),
	exclusive func(flush func()),
) *SignalScheduler {
	return &SignalScheduler{
		Interval:  interval,
		run:       run,
		Exclusive: exclusive,
		Now:       time.Now,
		AfterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
		last:  make(map[string]time.Time),
		dirty: make(map[string]struct{}),
	}
}

// MarkDirty requests a signal recompute for the session. It runs
// inline when the session hasn't recomputed within the interval
// (or the scheduler is stopped); otherwise it defers the recompute
// and arms the flush timer.
func (s *SignalScheduler) MarkDirty(ctx context.Context, sessionID string) {
	s.Mu.Lock()
	now := s.Now()
	if s.stopped || now.Sub(s.last[sessionID]) >= s.Interval {
		s.last[sessionID] = now
		delete(s.dirty, sessionID)
		s.Mu.Unlock()
		s.run(ctx, sessionID)
		return
	}
	s.dirty[sessionID] = struct{}{}
	s.armLocked()
	s.Mu.Unlock()
}

// DeferRetry schedules a failed recompute without the leading-edge execution
// of MarkDirty. Shutdown gets only its existing final flush attempt.
func (s *SignalScheduler) DeferRetry(sessionID string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.stopped {
		return
	}
	s.dirty[sessionID] = struct{}{}
	s.armLocked()
}

// tick flushes deferred sessions whose interval has elapsed.
// Callers must not hold the engine's sync lock: the pass runs inside
// exclusive, which takes it before claiming anything.
func (s *SignalScheduler) tick() {
	ran := 0
	// Timer passes have no caller; the scheduler's stop waits for them.
	s.Exclusive(func() { ran = s.flushDue(context.Background(), false) })
	s.Mu.Lock()
	report := ran > 0 || s.unreported
	s.unreported = false
	s.Mu.Unlock()
	if report && s.Flushed != nil {
		s.Flushed()
	}
}

// FlushAll immediately recomputes every deferred session. Callers
// must not hold the engine's sync lock (see tick).
func (s *SignalScheduler) FlushAll() {
	// stop's final flush runs at shutdown, after callers' contexts end.
	s.Exclusive(func() { s.flushDue(context.Background(), true) })
}

// FlushAllInline immediately recomputes every deferred session
// without entering exclusive. For callers already holding the
// engine's sync lock (the context MarkDirty's inline runs execute
// under), where exclusive would deadlock. Recomputed sessions are
// reported by a timer pass, which runs once the caller releases
// the lock, because the caller's own work may report nothing.
func (s *SignalScheduler) FlushAllInline(ctx context.Context) {
	if s.flushDue(ctx, true) == 0 {
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.unreported = true
	s.armLocked()
}

func (s *SignalScheduler) flushDue(ctx context.Context, all bool) int {
	due := s.takeDue(all)
	for _, id := range due {
		s.run(ctx, id)
	}
	return len(due)
}

// Stop cancels the pending flush timer, waits for any timer
// callback already running (so no recompute is still using the DB
// when stop returns), flushes remaining deferred recomputes, and
// puts the scheduler in pass-through mode: later marks recompute
// inline and no timers are armed. Used at engine shutdown; safe to
// call repeatedly.
func (s *SignalScheduler) Stop() {
	s.Mu.Lock()
	s.stopped = true
	cancel := s.timerCancel
	armed := s.timerArmed
	s.timerArmed = false
	s.timerCancel = nil
	s.Mu.Unlock()
	// A successful cancel means the callback will never run, so its
	// inflight slot is released here; otherwise the callback is
	// already running (or about to) and releases it itself.
	if armed && cancel != nil && cancel() {
		s.inflight.Done()
	}
	s.inflight.Wait()
	s.FlushAll()
}

// takeDue removes and returns the sessions ready to recompute,
// stamping their recompute time. With all set, every dirty session
// is due.
func (s *SignalScheduler) takeDue(all bool) []string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	now := s.Now()
	var due []string
	for id := range s.dirty {
		if all || now.Sub(s.last[id]) >= s.Interval {
			due = append(due, id)
			s.last[id] = now
			delete(s.dirty, id)
		}
	}
	// Drop stale recompute stamps so the map doesn't accumulate an
	// entry for every session ever synced.
	for id, at := range s.last {
		if _, pending := s.dirty[id]; !pending &&
			now.Sub(at) >= 10*s.Interval {
			delete(s.last, id)
		}
	}
	slices.Sort(due)
	return due
}

// armLocked schedules the one-shot flush timer for the earliest
// pending deadline: now for an unreported flush, otherwise the end of
// the soonest dirty session's interval. A pending timer is moved only
// when the new deadline is earlier. Caller must hold s.mu.
func (s *SignalScheduler) armLocked() {
	if s.stopped || (len(s.dirty) == 0 && !s.unreported) {
		return
	}
	now := s.Now()
	at := now
	if !s.unreported {
		first := true
		for id := range s.dirty {
			if due := s.last[id].Add(s.Interval); first || due.Before(at) {
				at, first = due, false
			}
		}
	}
	if s.timerArmed {
		if !at.Before(s.timerAt) {
			return
		}
		// A failed cancel means the callback is already starting; it
		// re-arms for whatever is still pending when it finishes.
		if s.timerCancel == nil || !s.timerCancel() {
			return
		}
		// Add before Done so stop never sees the count touch zero.
		s.inflight.Add(1)
		s.inflight.Done()
	} else {
		s.inflight.Add(1)
	}
	s.timerArmed = true
	s.timerAt = at
	s.timerCancel = s.AfterFunc(max(at.Sub(now), 0), s.onTimer)
}

// onTimer is the flush-timer callback: flush what is due, then
// re-arm while anything remains pending. The deferred Done runs after
// any re-arm's Add, so the inflight count never dips to zero while
// a follow-up timer is pending.
func (s *SignalScheduler) onTimer() {
	defer s.inflight.Done()
	s.Mu.Lock()
	s.timerArmed = false
	s.timerCancel = nil
	s.Mu.Unlock()

	s.tick()

	s.Mu.Lock()
	s.armLocked()
	s.Mu.Unlock()
}

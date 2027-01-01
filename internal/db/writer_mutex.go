package db

import (
	"fmt"
	"log"
	"runtime"
	"strings"
	"sync"
	"time"
)

// writerHoldLogAfter is how long one holder may keep the archive writer before
// the log names it. Every other write waits that long.
var writerHoldLogAfter = 5 * time.Second

// writerMutex tracks the current archive writer, including holders that
// never reach Unlock before the process exits.
type writerMutex struct {
	mu    sync.Mutex
	state sync.Mutex // protects hold and its steps from the timer
	hold  *writerHold
}

type writerHold struct {
	since   time.Time
	callers []uintptr
	timer   *time.Timer
	step    string
	started time.Time
	totals  map[string]time.Duration
}

func (m *writerMutex) Lock() {
	var pcs [8]uintptr
	m.LockFrom(pcs[:runtime.Callers(2, pcs[:])])
}

// TryLock takes the lock only if nothing holds it.
func (m *writerMutex) TryLock() bool {
	if !m.mu.TryLock() {
		return false
	}
	var pcs [8]uintptr
	m.startHold(pcs[:runtime.Callers(2, pcs[:])])
	return true
}

// LockFrom preserves the caller's stack when lockctx queues a helper goroutine.
func (m *writerMutex) LockFrom(callers []uintptr) {
	m.mu.Lock()
	m.startHold(callers)
}

func (m *writerMutex) startHold(callers []uintptr) {
	now := time.Now()
	h := &writerHold{since: now, started: now, callers: callers, totals: make(map[string]time.Duration)}
	m.state.Lock()
	m.hold = h
	h.timer = time.AfterFunc(writerHoldLogAfter, func() {
		m.state.Lock()
		defer m.state.Unlock()
		if m.hold == h {
			h.log("still held after", time.Since(h.since), h.step)
			h.timer.Reset(30 * time.Second)
		}
	})
	m.state.Unlock()
}

// nameHold labels the entire acquisition, including the handoff from lockctx.
// Call it before any work starts. Later setStep calls time individual phases.
func (m *writerMutex) nameHold(name string) {
	m.state.Lock()
	m.hold.step = name
	m.state.Unlock()
}

// setStep names work that shares a call site or a lock acquisition.
func (m *writerMutex) setStep(name string) {
	m.state.Lock()
	defer m.state.Unlock()
	if h := m.hold; h != nil {
		now := time.Now()
		h.finishStep(now)
		h.step, h.started = name, now
	}
}

func (h *writerHold) finishStep(now time.Time) {
	h.totals[h.step] += now.Sub(h.started)
}

func (m *writerMutex) Unlock() {
	m.state.Lock()
	h := m.hold
	h.timer.Stop()
	m.hold = nil
	now := time.Now()
	m.state.Unlock()
	m.mu.Unlock()

	if held := now.Sub(h.since); held >= writerHoldLogAfter {
		h.finishStep(now)
		longest := h.step
		for name, elapsed := range h.totals {
			if elapsed > h.totals[longest] {
				longest = name
			}
		}
		if longest != "" {
			longest += " step_time=" + h.totals[longest].Round(time.Millisecond).String()
		}
		h.log("held for", held, longest)
	}
}

func (h *writerHold) log(message string, held time.Duration, step string) {
	frames := runtime.CallersFrames(h.callers)
	var callers []string
	for {
		frame, more := frames.Next()
		name := frame.Function[strings.LastIndex(frame.Function, "/")+1:]
		callers = append(callers, fmt.Sprintf("%s:%d", name, frame.Line))
		if !more {
			break
		}
	}
	if step != "" {
		step = "step=" + step + " "
	}
	log.Printf("db: archive writer %s %s: %scallers=%s", message, held.Round(time.Millisecond), step, strings.Join(callers, " < "))
}

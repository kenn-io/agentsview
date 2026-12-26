package sshremote

import (
	"fmt"
	"io"
	"sync"
	"time"
)

// remoteIdleTimeout bounds silence from the remote command. ssh's own keepalive
// only notices a dead connection; a remote command that hangs keeps the
// connection alive and would hold the sync lock. The remote is also silent while
// it lists files or copies a database, so the limit leaves room for a large home.
const remoteIdleTimeout = 15 * time.Minute

type idleError struct{ idle time.Duration }

func (e *idleError) Error() string {
	return fmt.Sprintf("the remote command sent no output for %s", e.idle)
}

// FailureSummary is the message the CLI and API show for this failure.
func (e *idleError) FailureSummary() string { return "SSH remote sync failed: " + e.Error() }

// idleWatch calls stop when a wait on the remote command makes no progress for
// idle. Time between waits does not count, so a slow local import is fine.
type idleWatch struct {
	idle time.Duration
	stop func()

	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time // zero while nothing waits
	expired  bool
}

func newIdleWatch(idle time.Duration, stop func()) *idleWatch {
	w := &idleWatch{idle: idle, stop: stop}
	w.timer = time.AfterFunc(idle, w.expire)
	w.timer.Stop()
	return w
}

func (w *idleWatch) begin() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = time.Now().Add(w.idle)
	w.timer.Reset(w.idle)
}

func (w *idleWatch) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = time.Time{}
	w.timer.Stop()
}

// progress restarts a wait that is under way.
func (w *idleWatch) progress() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.deadline.IsZero() {
		w.deadline = time.Now().Add(w.idle)
		w.timer.Reset(w.idle)
	}
}

func (w *idleWatch) expire() {
	w.mu.Lock()
	// A timer that fired just before end or progress must not stop ssh.
	if w.deadline.IsZero() || time.Now().Before(w.deadline) {
		w.mu.Unlock()
		return
	}
	w.expired = true
	w.mu.Unlock()
	w.stop()
}

// err returns the idle error once the watch has stopped the command.
func (w *idleWatch) err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.expired {
		return &idleError{idle: w.idle}
	}
	return nil
}

// progressReader reports each read, so a long upload to a remote that answers
// only at the end is not taken for silence.
type progressReader struct {
	r     io.Reader
	watch *idleWatch
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.watch.progress()
	return n, err
}

package sync

import (
	"context"
	"fmt"
	"log"
	"os"
	gosync "sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

const syncOperationHeartbeatInterval = 30 * time.Second

var syncOperationSequence atomic.Uint64

type syncOperationKind string

type syncOperationScope struct {
	kind       syncOperationKind
	agent      parser.AgentType
	roots      int
	paths      int
	lostEvents bool
	full       bool
}

type syncOperationDiagnostics struct {
	active atomic.Pointer[syncOperation]
	// reportAfter is how long an operation must take before it writes a
	// finished record. Zero means syncOperationHeartbeatInterval, so quick
	// operations such as routine watcher batches stay out of the log. A
	// negative value reports every operation, even one whose elapsed time
	// reads as zero on a coarse clock.
	reportAfter time.Duration
}

type syncOperationCounts struct {
	updated   int
	unchanged int
	errors    int
	deferred  int
}

type syncOperationProgress struct {
	syncOperationCounts
	phase        string
	pass         int
	pages        int
	sourcesDone  int
	sourcesTotal int
	totalKnown   bool
	pageOffset   int
}

type syncOperation struct {
	owner   *syncOperationDiagnostics
	lock    *engineSyncLock
	id      uint64
	scope   syncOperationScope
	started time.Time
	waiting time.Time
	report  time.Duration
	done    chan struct{}
	stopped chan struct{}

	mu         gosync.Mutex
	acquired   time.Time
	waitTotal  time.Duration
	heldTotal  time.Duration
	progress   syncOperationProgress
	beforePass syncOperationCounts
}

// beginSyncOperation starts observing one operation before it waits for
// syncMu. Nothing is logged unless the operation stays active for a heartbeat
// interval: each heartbeat says whether it is waiting or running, and a slow
// operation writes one finished record with its totals.
func (e *Engine) beginSyncOperation(ctx context.Context, scope syncOperationScope) *syncOperation {
	now := time.Now()
	report := e.operationDiagnostics.reportAfter
	if report == 0 {
		report = syncOperationHeartbeatInterval
	}
	op := &syncOperation{
		owner: &e.operationDiagnostics,
		lock:  &e.syncMu,
		id:    syncOperationSequence.Add(1), scope: scope, started: now, waiting: now,
		report: report,
		done:   make(chan struct{}), stopped: make(chan struct{}),
		progress: syncOperationProgress{phase: "waiting"},
	}
	go op.run(ctx)
	return op
}

func (op *syncOperation) run(ctx context.Context) {
	defer close(op.stopped)
	ticker := time.NewTicker(syncOperationHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-op.done:
			return
		case <-ticker.C:
			op.writeLog(ctx, "heartbeat", nil)
		}
	}
}

func (op *syncOperation) acquiredLock() {
	now := time.Now()
	op.mu.Lock()
	op.waitTotal += now.Sub(op.waiting)
	op.acquired = now
	op.progress.phase = "processing"
	op.mu.Unlock()
	op.claimLock(now)
	op.owner.active.Store(op)
}

// claimLock replaces the lock's automatic owner identity with this
// operation's, so waiters report its operation ID and kind. Call it only
// while op holds the lock.
func (op *syncOperation) claimLock(acquired time.Time) {
	if op.lock == nil {
		return
	}
	op.lock.owner.Store(&syncLockOwner{
		operation: op.id, kind: op.scope.kind, acquired: acquired,
	})
}

// beforeYield hands diagnostic ownership over with the lock before it is
// yielded to a waiting sync. It stops the running clock, starts a new wait
// period, and clears the active operation so the sync that takes the lock
// registers itself and waiters see the true holder while this operation
// waits to reacquire. Call afterYield once the lock is held again: without
// it, later progress is reported through the active operation and is lost.
func (op *syncOperation) beforeYield() {
	if op == nil {
		return
	}
	now := time.Now()
	op.mu.Lock()
	if op.acquired.IsZero() {
		op.mu.Unlock()
		return
	}
	op.heldTotal += now.Sub(op.acquired)
	op.acquired = time.Time{}
	op.waiting = now
	op.mu.Unlock()
	op.detach()
}

// detach stops attributing work reported through the active operation to op
// while other work runs under the lock op holds, such as live watcher batches
// a pass drains in place. Call attach when op's own work resumes.
func (op *syncOperation) detach() {
	if op == nil {
		return
	}
	op.owner.active.CompareAndSwap(op, nil)
}

func (op *syncOperation) attach() {
	if op == nil {
		return
	}
	op.owner.active.Store(op)
}

// afterYield restores diagnostic ownership after the lock is reacquired
// following a yield. It resumes the running clock and counts the time spent
// waiting as lock_wait, preserving the cumulative progress, counters and
// durations recorded before the yield.
func (op *syncOperation) afterYield() {
	if op == nil {
		return
	}
	now := time.Now()
	op.mu.Lock()
	if !op.acquired.IsZero() {
		op.mu.Unlock()
		return
	}
	op.waitTotal += now.Sub(op.waiting)
	op.acquired = now
	op.mu.Unlock()
	op.claimLock(now)
	op.attach()
}

func (op *syncOperation) finish(ctx context.Context, err error) {
	// Stop the observer before releasing syncMu so it cannot report a later
	// operation's work or emit a heartbeat after this operation's final record.
	close(op.done)
	<-op.stopped
	op.owner.active.CompareAndSwap(op, nil)
	if time.Since(op.started) >= op.report {
		op.writeLog(ctx, "finished", err)
	}
}

func (op *syncOperation) setPhase(phase string) {
	if op == nil {
		return
	}
	op.mu.Lock()
	op.progress.phase = phase
	op.mu.Unlock()
}

func (op *syncOperation) beginReconciliation() {
	if op == nil {
		return
	}
	op.mu.Lock()
	op.progress.pass++
	op.beforePass = op.progress.syncOperationCounts
	op.progress.totalKnown = false
	op.progress.phase = "discovery"
	op.mu.Unlock()
}

func (op *syncOperation) discovered(total int, known bool) {
	if op == nil {
		return
	}
	op.mu.Lock()
	op.progress.sourcesTotal += total
	op.progress.totalKnown = known
	op.mu.Unlock()
}

func (op *syncOperation) beginPage() {
	if op == nil {
		return
	}
	op.mu.Lock()
	op.progress.pages++
	op.progress.pageOffset = op.progress.sourcesDone
	op.progress.phase = "processing"
	op.mu.Unlock()
}

func (op *syncOperation) pageProgress(p Progress) {
	if op == nil || p.Phase != PhaseSyncing {
		return
	}
	op.mu.Lock()
	op.progress.sourcesDone = max(op.progress.sourcesDone, op.progress.pageOffset+p.SessionsDone)
	op.mu.Unlock()
}

func (op *syncOperation) recordStats(stats SyncStats) {
	if op == nil {
		return
	}
	op.mu.Lock()
	op.progress.updated += stats.Synced
	op.progress.unchanged += stats.Skipped
	op.progress.errors += stats.Failed
	op.progress.deferred += stats.Deferred
	op.mu.Unlock()
}

func (op *syncOperation) reconciled(stats SyncStats) {
	if op == nil {
		return
	}
	op.mu.Lock()
	op.progress.syncOperationCounts = syncOperationCounts{
		updated:   op.beforePass.updated + stats.Synced,
		unchanged: op.beforePass.unchanged + stats.Skipped,
		errors:    op.beforePass.errors + stats.Failed + stats.providerFailures,
		deferred:  op.beforePass.deferred + stats.Deferred,
	}
	op.mu.Unlock()
}

func (op *syncOperation) writeLog(ctx context.Context, state string, err error) {
	op.mu.Lock()
	progress, acquired := op.progress, op.acquired
	waitTotal, heldTotal := op.waitTotal, op.heldTotal
	waiting := op.waiting
	op.mu.Unlock()
	now := time.Now()
	agent := string(op.scope.agent)
	if agent == "" {
		agent = "all"
	}
	message := fmt.Sprintf(
		"sync operation: pid=%d operation=%d kind=%s agent=%s roots=%d paths=%d lost_events=%t full=%t state=%s phase=%s elapsed=%s",
		os.Getpid(), op.id, op.scope.kind, agent, op.scope.roots, op.scope.paths,
		op.scope.lostEvents, op.scope.full, state, progress.phase,
		now.Sub(op.started).Round(time.Millisecond),
	)
	// Lock_wait and running accumulate across yields: time spent waiting to
	// (re)acquire the lock counts as lock_wait, time holding it as running.
	// The open period, if any, is added to the matching total.
	waitingTotal, runningTotal := waitTotal, heldTotal
	if acquired.IsZero() {
		waitingTotal += now.Sub(waiting)
	} else {
		runningTotal += now.Sub(acquired)
	}
	message += fmt.Sprintf(
		" lock_wait=%s running=%s canceled=%t error=%t pass=%d pages=%d sources_done=%d sources_total=%d total_known=%t updated=%d unchanged=%d errors=%d deferred=%d",
		waitingTotal.Round(time.Millisecond), runningTotal.Round(time.Millisecond), ctx.Err() != nil, err != nil,
		progress.pass, progress.pages, progress.sourcesDone, progress.sourcesTotal,
		progress.totalKnown, progress.updated, progress.unchanged, progress.errors, progress.deferred,
	)
	if acquired.IsZero() {
		activeID, activeKind, activeRunning := uint64(0), syncOperationKind("none"), time.Duration(0)
		if op.lock != nil {
			if active := op.lock.owner.Load(); active != nil {
				activeID, activeKind = active.operation, active.kind
				activeRunning = time.Since(active.acquired)
			}
		}
		message += fmt.Sprintf(" active_operation=%d active_kind=%s active_running=%s",
			activeID, activeKind, activeRunning.Round(time.Millisecond))
	}
	log.Print(message)
}

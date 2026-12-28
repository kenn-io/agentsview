package sync

import (
	"context"
	gosync "sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

type handoffPassKey struct{}

type handoffPassState struct {
	yielded atomic.Bool
	// turnMu guards turnEnds, the end of the running time the pass is owed
	// after its last live handoff. Live work arriving before then waits, so a
	// steady stream of live batches cannot keep the pass suspended.
	turnMu   gosync.Mutex
	turnEnds time.Time
}

// startTurn owes the pass d of running time from now before it yields again.
func (s *handoffPassState) startTurn(d time.Duration) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	s.turnEnds = time.Now().Add(d)
}

// turnLeft reports how much of the pass's owed running time remains.
func (s *handoffPassState) turnLeft() time.Duration {
	if s == nil {
		return 0
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turnEnds.IsZero() {
		return 0
	}
	return time.Until(s.turnEnds)
}

func handoffPassFrom(ctx context.Context) *handoffPassState {
	state, _ := ctx.Value(handoffPassKey{}).(*handoffPassState)
	return state
}

// canHandoffLive reports whether the pass may yield to live work now.
func canHandoffLive(ctx context.Context, state *handoffPassState) bool {
	return state != nil && ctx.Value(noHandoffKey{}) == nil && state.turnLeft() <= 0
}

// passTurnAfter returns how long a pass runs after a live handoff that took
// handoff before it hands off again. Matching the handoff gives the pass at
// least half of the lock while live work keeps arriving.
func (e *Engine) passTurnAfter(handoff time.Duration) time.Duration {
	if e.passTurnOverride != nil {
		return e.passTurnOverride(handoff)
	}
	return handoff
}

// suspendedPass holds the state a pass owns while other live work uses the lock.
type suspendedPass struct {
	pass      *sourcefile.SqliteContainerPass
	claims    map[string]string
	anomalies sessionwrite.AnomalySnapshot
}

// suspendPass clears pass-owned state for live work. The caller holds syncMu.
func (e *Engine) suspendPass() suspendedPass {
	e.files.ContainerMu.Lock()
	s := suspendedPass{pass: e.files.ContainerPass}
	if s.pass != nil {
		s.pass.Poisoned = true
	}
	e.files.ContainerPass = nil
	e.files.ContainerMu.Unlock()
	s.claims = e.swapSourceClaims(nil)
	s.anomalies = e.writer.Anomalies.Swap(sessionwrite.AnomalySnapshot{})
	e.clearCurrentProgress()
	return s
}

func (e *Engine) resumePass(s suspendedPass) {
	e.files.ContainerMu.Lock()
	e.files.ContainerPass = s.pass
	e.files.ContainerMu.Unlock()
	e.swapSourceClaims(s.claims)
	e.writer.Anomalies.Swap(s.anomalies)
}

// handoffLive suspends pass-owned state while queued live syncs run, or while
// watched paths the watcher could not start as callbacks run in place. The
// caller has drained its workers and holds syncMu. Nested passes retain their
// own state.
func (e *Engine) handoffLive(ctx context.Context) bool {
	started := time.Now()
	var s suspendedPass
	suspended := false
	// Live work run during the handoff reports to its own operation, or to
	// none when drained in place, never to the suspended pass.
	op := e.operationDiagnostics.active.Load()
	suspend := func() {
		if !suspended {
			s = e.suspendPass()
			suspended = true
			op.detach()
		}
	}
	drained := e.drainLivePaths(ctx, suspend)
	yielded := e.syncMu.yieldLive(func() {
		suspend()
		op.beforeYield()
	})
	if yielded {
		op.afterYield()
	} else if suspended {
		op.attach()
	}
	if !drained && !yielded {
		return false
	}
	claude.ResetClaudeSubagentIndex(ctx)
	parser.ResetReconciliationCache(ctx)
	e.resumePass(s)
	if state := handoffPassFrom(ctx); state != nil {
		state.yielded.Store(true)
		state.startTurn(e.passTurnAfter(time.Since(started)))
	}
	return true
}

func (e *Engine) swapSourceClaims(next map[string]string) map[string]string {
	e.files.SourceClaimsMu.Lock()
	defer e.files.SourceClaimsMu.Unlock()
	prev := e.files.SourceClaims
	e.files.SourceClaims = next
	return prev
}

func withHandoffPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, handoffPassKey{}, &handoffPassState{})
}

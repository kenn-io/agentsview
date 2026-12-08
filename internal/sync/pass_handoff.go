package sync

import (
	"context"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/parser"
)

type handoffPassKey struct{}

type handoffPassState struct{ yielded atomic.Bool }

// suspendedPass holds the state a pass owns while other live work uses the lock.
type suspendedPass struct {
	pass      *sqliteContainerPass
	claims    map[string]string
	anomalies anomalySnapshot
}

// suspendPass clears pass-owned state for live work. The caller holds syncMu.
func (e *Engine) suspendPass() suspendedPass {
	e.containerMu.Lock()
	s := suspendedPass{pass: e.containerPass}
	if s.pass != nil {
		s.pass.poisoned = true
	}
	e.containerPass = nil
	e.containerMu.Unlock()
	s.claims = e.swapSourceClaims(nil)
	s.anomalies = e.anomalies.swap(anomalySnapshot{})
	e.clearCurrentProgress()
	return s
}

func (e *Engine) resumePass(s suspendedPass) {
	e.containerMu.Lock()
	e.containerPass = s.pass
	e.containerMu.Unlock()
	e.swapSourceClaims(s.claims)
	e.anomalies.swap(s.anomalies)
}

// handoffLive suspends pass-owned state while queued live syncs run, or while
// watched paths the watcher could not start as callbacks run in place. The
// caller has drained its workers and holds syncMu. Nested passes retain their
// own state.
func (e *Engine) handoffLive(ctx context.Context) bool {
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
	parser.ResetClaudeSubagentIndex(ctx)
	parser.ResetReconciliationCache(ctx)
	e.resumePass(s)
	if state, _ := ctx.Value(handoffPassKey{}).(*handoffPassState); state != nil {
		state.yielded.Store(true)
	}
	return true
}

func (e *Engine) swapSourceClaims(next map[string]string) map[string]string {
	e.sourceClaimsMu.Lock()
	defer e.sourceClaimsMu.Unlock()
	prev := e.sourceClaims
	e.sourceClaims = next
	return prev
}

func withHandoffPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, handoffPassKey{}, &handoffPassState{})
}

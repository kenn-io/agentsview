package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
)

type handoffPassKey struct{}

type handoffPassState struct{ yielded bool }

// handoffLive suspends pass-owned state while queued live syncs run. The caller
// has drained its workers and holds syncMu. Nested passes retain their own state.
func (e *Engine) handoffLive(ctx context.Context) bool {
	var pass *sqliteContainerPass
	var claims map[string]string
	var anomalies anomalySnapshot
	yielded := e.syncMu.yieldLive(func() {
		e.containerMu.Lock()
		pass = e.containerPass
		if pass != nil {
			pass.poisoned = true
		}
		e.containerPass = nil
		e.containerMu.Unlock()
		claims = e.swapSourceClaims(nil)
		anomalies = e.anomalies.swap(anomalySnapshot{})
		e.clearCurrentProgress()
	})
	if !yielded {
		return false
	}
	parser.ResetClaudeSubagentIndex(ctx)
	e.containerMu.Lock()
	e.containerPass = pass
	e.containerMu.Unlock()
	e.swapSourceClaims(claims)
	e.anomalies.swap(anomalies)
	if state, _ := ctx.Value(handoffPassKey{}).(*handoffPassState); state != nil {
		state.yielded = true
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

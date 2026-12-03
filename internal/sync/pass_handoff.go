package sync

import (
	"context"
	"go.kenn.io/agentsview/internal/parser"
)

type handoffPassKey struct{}
type handoffPassState struct{ yielded bool }

func (e *Engine) noteHandoffSource(agent parser.AgentType, path string) {
	if e.handoffActive && agent != "" && path != "" {
		if e.handoffSources == nil {
			e.handoffSources = make(map[reconciliationSourceScope]struct{})
		}
		e.handoffSources[reconciliationSourceScope{Provider: agent, Path: path}] = struct{}{}
	}
}

// handoffLive suspends pass-owned state while queued live syncs run. The caller
// has drained its workers and holds syncMu; nested handoffs are forbidden.
func (e *Engine) handoffLive(ctx context.Context) bool {
	if e.handoffActive {
		return false
	}
	var pass *sqliteContainerPass
	var claims map[string]string
	yielded := e.syncMu.yieldLive(func() {
		e.handoffActive = true
		retireSourceFreshnessSnapshot(ctx)
		e.containerMu.Lock()
		pass = e.containerPass
		if pass != nil {
			pass.poisoned = true
		}
		e.containerPass = nil
		e.containerMu.Unlock()
		e.sourceClaimsMu.Lock()
		claims = e.sourceClaims
		e.sourceClaims = nil
		e.sourceClaimsMu.Unlock()
		e.clearCurrentProgress()
	})
	if !yielded {
		return false
	}
	e.containerMu.Lock()
	e.containerPass = pass
	e.containerMu.Unlock()
	e.sourceClaimsMu.Lock()
	e.sourceClaims = claims
	e.sourceClaimsMu.Unlock()
	if tracker := reconciliationBaselineTrackerFor(ctx); tracker != nil {
		for source := range e.handoffSources {
			tracker.addNonAuthoritativeScope(source.Provider, source.Path)
		}
	}
	e.handoffSources = nil
	if state, _ := ctx.Value(handoffPassKey{}).(*handoffPassState); state != nil {
		state.yielded = true
	}
	e.handoffActive = false
	return true
}

package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
)

type handoffPassKey struct{}
type discoveryHandoffKey struct{}

func (e *Engine) yieldDuringDiscovery(ctx context.Context) {
	if allowed, _ := ctx.Value(discoveryHandoffKey{}).(bool); allowed && e.syncMu.waiting() > 0 {
		e.handoffLive(ctx)
	}
}

type handoffPassState struct {
	yielded bool
	sources map[reconciliationSourceScope]struct{}
	touched map[reconciliationSourceScope]struct{}
}

func (e *Engine) noteHandoffSource(agent parser.AgentType, path string) {
	if e.handoffActive && agent != "" && path != "" {
		if e.handoffSources == nil {
			e.handoffSources = make(map[reconciliationSourceScope]struct{})
		}
		e.handoffSources[reconciliationSourceScope{Provider: agent, Path: path}] = struct{}{}
	}
}

// handoffLive suspends pass-owned state while queued live syncs run. The caller
// has drained its workers and holds syncMu. Nested passes retain their own state.
func (e *Engine) handoffLive(ctx context.Context) bool {
	previousActive := e.handoffActive
	previousSources := e.handoffSources
	var pass *sqliteContainerPass
	var claims map[string]string
	yielded := e.syncMu.yieldLive(func() {
		e.handoffActive = true
		e.handoffSources = nil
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
	for source := range e.handoffSources {
		invalidateSourceFreshnessSnapshot(ctx, e.effectiveSourcePath(e.handoffPhysicalSource(source.Provider, source.Path)))
	}
	if tracker := reconciliationBaselineTrackerFor(ctx); tracker != nil {
		for source := range e.handoffSources {
			tracker.addNonAuthoritativeScope(source.Provider, source.Path)
		}
	}
	if previousActive {
		if previousSources == nil {
			previousSources = make(map[reconciliationSourceScope]struct{})
		}
		for source := range e.handoffSources {
			previousSources[source] = struct{}{}
		}
	}
	if state, _ := ctx.Value(handoffPassKey{}).(*handoffPassState); state != nil {
		state.yielded = true
		if state.sources == nil {
			state.sources = make(map[reconciliationSourceScope]struct{})
			state.touched = make(map[reconciliationSourceScope]struct{})
		}
		for source := range e.handoffSources {
			source.Path = e.handoffPhysicalSource(source.Provider, source.Path)
			state.sources[source] = struct{}{}
			source.Path = canonicalReconciliationSourceIdentity(source.Path)
			state.touched[source] = struct{}{}
		}
	}
	e.handoffSources = previousSources
	e.handoffActive = previousActive
	return true
}

// handoffPhysicalSource maps a virtual member to its owning container.
func (e *Engine) handoffPhysicalSource(agent parser.AgentType, path string) string {
	if _, _, virtual := parser.ParseVirtualSourcePath(path); !virtual {
		return path
	}
	factory := e.sources().providerFactories[agent]
	if factory == nil {
		return path
	}
	provider := factory.NewProvider(parser.ProviderConfig{Roots: e.sources().agentDirs[agent], Machine: e.machine})
	return reconciliationPhysicalSourcePath(provider, path, nil)
}

// handoffTouchedSource identifies a shared source whose discovery preceded an
// intervening live write. Its stale result cannot prove member absence.
func (e *Engine) handoffTouchedSource(ctx context.Context, agent parser.AgentType, path string) bool {
	state, _ := ctx.Value(handoffPassKey{}).(*handoffPassState)
	if state == nil || len(state.sources) == 0 {
		return false
	}
	_, touched := state.touched[reconciliationSourceScope{Provider: agent, Path: canonicalReconciliationSourceIdentity(e.handoffPhysicalSource(agent, path))}]
	return touched
}

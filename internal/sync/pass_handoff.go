package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
)

type (
	handoffPassKey      struct{}
	discoveryHandoffKey struct{}
)

func (e *Engine) yieldDuringDiscovery(ctx context.Context) {
	if allowed, _ := ctx.Value(discoveryHandoffKey{}).(bool); allowed && e.syncMu.liveWaiting() {
		e.handoffLive(ctx)
	}
}

type handoffPassState struct {
	yielded bool
	sources map[reconciliationSourceScope]struct{}
	shared  map[reconciliationSourceScope]struct{}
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
			state.shared = make(map[reconciliationSourceScope]struct{})
			state.touched = make(map[reconciliationSourceScope]struct{})
		}
		for source := range e.handoffSources {
			shared := e.handoffSharedSource(ctx, source)
			if tracker := reconciliationBaselineTrackerFor(ctx); tracker != nil {
				tracker.addNonAuthoritativeScope(source.Provider, source.Path)
			}
			source.Path = e.handoffPhysicalSource(source.Provider, source.Path)
			state.sources[source] = struct{}{}
			if shared {
				state.shared[source] = struct{}{}
				source.Path = canonicalReconciliationSourceIdentity(source.Path)
				state.touched[source] = struct{}{}
			}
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
	if state == nil || len(state.touched) == 0 {
		return false
	}
	_, touched := state.touched[reconciliationSourceScope{Provider: agent, Path: canonicalReconciliationSourceIdentity(e.handoffPhysicalSource(agent, path))}]
	return touched
}

func withHandoffPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, handoffPassKey{}, &handoffPassState{})
}

func (e *Engine) processHandoffSource(ctx context.Context, file parser.DiscoveredFile) processResult {
	if e.handoffTouchedSource(ctx, file.Agent, file.Path) {
		return processResult{skip: true, needsRetry: true, noCacheSkip: true, deferredCount: 1}
	}
	return e.processFile(ctx, file)
}

func (e *Engine) handoffRetryPath(ctx context.Context, job syncJob) string {
	if e.handoffTouchedSource(ctx, job.agent, job.path) {
		return e.handoffPhysicalSource(job.agent, job.path)
	}
	return job.path
}

// handoffSharedSource limits withheld membership proof to a shared source.
func (e *Engine) handoffSharedSource(ctx context.Context, source reconciliationSourceScope) bool {
	physical := e.handoffPhysicalSource(source.Provider, source.Path)
	if !sameReconciliationSourcePath(physical, source.Path) {
		return true
	}
	factory := e.sources().providerFactories[source.Provider]
	if factory == nil {
		return false
	}
	provider := factory.NewProvider(parser.ProviderConfig{Roots: e.sources().agentDirs[source.Provider], Machine: e.machine})
	if _, ok := provider.(parser.ReconciliationAggregateMemberResolver); ok {
		return true
	}
	if resolver, ok := provider.(parser.StoredSourceHintScopeProvider); ok && reconciliationProofCoversContainerMembership(resolver.StoredSourceHintScopes(parser.ChangedPathRequest{Path: physical}), physical) {
		return true
	}
	if provider.Capabilities().Source.MultiSessionSource != parser.CapabilitySupported {
		return false
	}
	count := 0
	for _, agent := range parser.ProviderStoredAgents(source.Provider) {
		ids, err := e.db.ListSessionIDsByFilePath(ctx, e.effectiveSourcePath(physical), string(agent))
		if err != nil {
			return true
		}
		count += len(ids)
		if count > 1 {
			return true
		}
	}
	return false
}

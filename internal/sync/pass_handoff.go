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
	parser.ResetClaudeSubagentIndex(ctx)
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

func withHandoffPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, handoffPassKey{}, &handoffPassState{})
}

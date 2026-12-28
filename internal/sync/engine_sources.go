package sync

import "go.kenn.io/agentsview/internal/sync/sessionwrite"

// ReconfigureSources replaces the engine's provider set and session roots.
// It waits for any in-flight sync operation so a pass never switches
// providers midway, and it does not sync the new roots; the caller decides
// what to reconcile. Sessions from providers that become disabled stay in
// the archive, exactly as when the engine starts with them disabled.
func (e *Engine) ReconfigureSources(cfg sessionwrite.SourceConfig) {
	if e.files.SourceSyncErr != nil {
		return
	}
	next := sessionwrite.NewSourceSet(e.baseProviderFactories, cfg)
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	e.writer.SourceSet.Store(next)
	e.providerWatchRootsMu.Lock()
	clear(e.providerWatchRoots)
	e.providerWatchRootsMu.Unlock()
	e.writer.UnresolvedCodexForks.Clear()
}

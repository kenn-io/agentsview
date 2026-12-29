package sync

import (
	"context"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func reconciledCodexRoots(plans []providerReconciliationPlan) []string {
	var roots []string
	for _, p := range plans {
		if !sessionwrite.IsCodexFormatAgent(p.agent) {
			continue
		}
		for _, scope := range p.plan.Scopes {
			for _, r := range scope.TraversalRoots {
				if r != "" {
					roots = append(roots, filepath.Clean(r))
				}
			}
		}
		for _, r := range p.requestRoots {
			if r != "" {
				roots = append(roots, filepath.Clean(r))
			}
		}
	}
	return roots
}

// collectCrossRootWaitingCodexForks records any waiting unresolved Codex fork
// located outside reconciledRoots whose missing parent rollout was discovered
// in files during a scoped reconciliation pass.
func (e *Engine) collectCrossRootWaitingCodexForks(
	ctx context.Context,
	files []parser.DiscoveredFile,
	reconciledRoots []string,
	seen map[string]struct{},
	wakePaths *[]string,
) {
	if e.writer.PathRewriter != nil {
		return
	}
	for _, f := range files {
		if !sessionwrite.IsCodexFormatAgent(f.Agent) {
			continue
		}
		key := parser.CodexSessionUUIDFromFilename(filepath.Base(f.Path))
		if key == "" || key != parser.CodexThreadIDFromSessionKey(key) {
			continue
		}
		waiters := e.writer.UnresolvedCodexForks.WaitersForParent(ctx, e.writer.DB, key)
		if len(waiters) == 0 {
			continue
		}
		for _, waiter := range waiters {
			if changedPathWithinAnyRoot(waiter.Path, reconciledRoots) {
				continue
			}
			e.writer.UnresolvedCodexForks.Invalidate(waiter)
			if _, dup := seen[waiter.Path]; dup {
				continue
			}
			if _, err := os.Stat(waiter.Path); err != nil {
				continue
			}
			seen[waiter.Path] = struct{}{}
			*wakePaths = append(*wakePaths, waiter.Path)
		}
	}
}

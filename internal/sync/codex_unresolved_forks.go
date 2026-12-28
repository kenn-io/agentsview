package sync

import (
	"context"
	"os"
	"path/filepath"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// settleUnresolvedCodexForksContextKey marks background watcher and
// reconciliation passes where an unchanged Codex fork whose replay parent is
// still absent settles instead of keeping the retry loop alive forever.
// Explicit SyncAll passes still report those sessions in stats.Deferred while
// skipping redundant decompression and database rewrites.
type settleUnresolvedCodexForksContextKey struct{}

func withSettleUnresolvedCodexForks(ctx context.Context) context.Context {
	return context.WithValue(ctx, settleUnresolvedCodexForksContextKey{}, true)
}

func shouldSettleUnresolvedCodexForks(ctx context.Context) bool {
	settle, _ := ctx.Value(settleUnresolvedCodexForksContextKey{}).(bool)
	return settle
}

// unresolvedCodexForkSkip short-circuits an unchanged Codex-format fork whose
// replay parent is still absent on disk. Background watcher and reconciliation
// passes settle it without returning a deferred retry error; explicit SyncAll
// passes keep reporting it in stats.Deferred without re-reading or rewriting
// the rollout.
func (e *Engine) unresolvedCodexForkSkip(
	ctx context.Context,
	provider parser.Provider,
	file parser.DiscoveredFile,
	capture sessionwrite.VerifiedSourceCapture,
	wantMtime int64,
) (processResult, bool) {
	if e.writer.ArchiveStore != nil {
		return processResult{}, false
	}
	entry, ok := e.writer.UnresolvedCodexForks.Lookup(capture.Key, capture.Signature)
	if !ok {
		return processResult{}, false
	}
	project, dataVersion, storedSize, storedMtime, found := e.writer.DB.GetSourceRepairStateByAgentPath(
		ctx, capture.Key.Path, string(file.Agent),
	)
	staleVersion := max(db.CurrentDataVersion()-1, 0)
	if !found || parser.NeedsProjectReparse(project) ||
		storedSize != capture.Signature.Size ||
		storedMtime != wantMtime ||
		dataVersion != staleVersion {
		e.writer.UnresolvedCodexForks.Invalidate(capture.Key)
		return processResult{}, false
	}
	checker, ok := provider.(codex.CodexParentRolloutChecker)
	if !ok {
		return processResult{}, false
	}
	hasParent, err := checker.HasCodexParentRollout(ctx, capture.Key.Path, entry.ParentID)
	if err != nil || hasParent {
		e.writer.UnresolvedCodexForks.Invalidate(capture.Key)
		return processResult{}, false
	}
	if shouldSettleUnresolvedCodexForks(ctx) {
		return processResult{
			skip:        true,
			mtime:       wantMtime,
			noCacheSkip: true,
		}, true
	}
	return processResult{
		skip:          true,
		mtime:         wantMtime,
		noCacheSkip:   true,
		deferredCount: 1,
		retryCauses: []retryCause{{
			sessionID: entry.SessionID,
			path:      file.Path,
			reason:    "could not read the Codex session it was forked from (" + entry.ParentID + ")",
		}},
	}, true
}

// appendWaitingCodexForkPaths expands a changed-path batch with any unresolved
// Codex fork whose missing replay parent just arrived on disk.
func (e *Engine) appendWaitingCodexForkPaths(ctx context.Context, paths []string) []string {
	if e.writer.PathRewriter != nil || len(paths) == 0 {
		return paths
	}
	var extra []string
	seenParent := make(map[string]struct{})
	for _, p := range paths {
		key := parser.CodexSessionUUIDFromFilename(filepath.Base(p))
		if key == "" || key != parser.CodexThreadIDFromSessionKey(key) {
			continue
		}
		if _, dup := seenParent[key]; dup {
			continue
		}
		waiters := e.writer.UnresolvedCodexForks.WaitersForParent(ctx, e.writer.DB, key)
		if len(waiters) == 0 {
			seenParent[key] = struct{}{}
			continue
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		seenParent[key] = struct{}{}
		for _, waiter := range waiters {
			e.writer.UnresolvedCodexForks.Invalidate(waiter)
			childPath := waiter.Path
			if slices.Contains(paths, childPath) || slices.Contains(extra, childPath) {
				continue
			}
			if _, statErr := os.Stat(childPath); statErr == nil {
				extra = append(extra, childPath)
			}
		}
	}
	if len(extra) == 0 {
		return paths
	}
	combined := make([]string, 0, len(paths)+len(extra))
	combined = append(combined, paths...)
	combined = append(combined, extra...)
	return combined
}

// isSettledUnresolvedCodexForkOnlyError reports whether every error branch in
// err is a non-overflow defer-only retry whose paths are all tracked as
// unresolved Codex forks with verified missing parents. Only those errors are
// safe to keep poll metadata snapshots across, because parent arrival wakes the
// waiting forks; parent-inventory changes and non-Codex deferred retries must
// still be retried by polling.
func (e *Engine) isSettledUnresolvedCodexForkOnlyError(err error) bool {
	if err == nil {
		return false
	}
	pending := []error{err}
	matched := false
	for len(pending) > 0 {
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if next == nil {
			continue
		}
		if _, isApply := next.(interface{ WatchRetryBatch() filewatch.WatchBatch }); isApply {
			deferOnly, ok := next.(interface{ ReconciliationRetryDeferOnly() bool })
			if !ok || !deferOnly.ReconciliationRetryDeferOnly() {
				return false
			}
			wrapped, ok := next.(interface{ Unwrap() error })
			if !ok {
				return false
			}
			cause := wrapped.Unwrap()
			if cause == nil {
				return false
			}
			pending = append(pending, cause)
			continue
		}
		if joined, ok := next.(interface{ Unwrap() []error }); ok {
			children := joined.Unwrap()
			if len(children) == 0 {
				return false
			}
			pending = append(pending, children...)
			continue
		}
		if retryPaths, hasPaths := next.(interface{ ReconciliationRetryPaths() []string }); hasPaths {
			deferOnly, ok := next.(interface{ ReconciliationRetryDeferOnly() bool })
			if !ok || !deferOnly.ReconciliationRetryDeferOnly() {
				return false
			}
			if overflow, ok := next.(interface{ ReconciliationRetryOverflow() bool }); ok && overflow.ReconciliationRetryOverflow() {
				return false
			}
			paths := retryPaths.ReconciliationRetryPaths()
			if len(paths) == 0 {
				return false
			}
			for _, p := range paths {
				if !e.writer.UnresolvedCodexForks.HasSettledPath(p) {
					return false
				}
			}
			matched = true
			continue
		}
		if wrapped, ok := next.(interface{ Unwrap() error }); ok {
			cause := wrapped.Unwrap()
			if cause == nil {
				return false
			}
			pending = append(pending, cause)
			continue
		}
		return false
	}
	return matched
}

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

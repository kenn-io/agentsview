package sourcefile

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

func WithSettleUnresolvedCodexForks(ctx context.Context) context.Context {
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
func (fp *Processor) unresolvedCodexForkSkip(
	ctx context.Context,
	provider parser.Provider,
	file parser.DiscoveredFile,
	capture sessionwrite.VerifiedSourceCapture,
	wantMtime int64,
) (Result, bool) {
	if fp.Writer.ArchiveStore != nil {
		return Result{}, false
	}
	entry, ok := fp.Writer.UnresolvedCodexForks.Lookup(capture.Key, capture.Signature)
	if !ok {
		return Result{}, false
	}
	project, dataVersion, storedSize, storedMtime, found := fp.Writer.DB.GetSourceRepairStateByAgentPath(
		ctx, capture.Key.Path, string(file.Agent),
	)
	staleVersion := max(db.CurrentDataVersion()-1, 0)
	if !found || parser.NeedsProjectReparse(project) ||
		storedSize != capture.Signature.Size ||
		storedMtime != wantMtime ||
		dataVersion != staleVersion {
		fp.Writer.UnresolvedCodexForks.Invalidate(capture.Key)
		return Result{}, false
	}
	checker, ok := provider.(codex.CodexParentRolloutChecker)
	if !ok {
		return Result{}, false
	}
	hasParent, err := checker.HasCodexParentRollout(ctx, capture.Key.Path, entry.ParentID)
	if err != nil || hasParent {
		fp.Writer.UnresolvedCodexForks.Invalidate(capture.Key)
		return Result{}, false
	}
	if shouldSettleUnresolvedCodexForks(ctx) {
		return Result{
			Skip:        true,
			Mtime:       wantMtime,
			NoCacheSkip: true,
		}, true
	}
	return Result{
		Skip:          true,
		Mtime:         wantMtime,
		NoCacheSkip:   true,
		DeferredCount: 1,
		RetryCauses: []RetryCause{{
			SessionID: entry.SessionID,
			Path:      file.Path,
			Reason:    "could not read the Codex session it was forked from (" + entry.ParentID + ")",
		}},
	}, true
}

// AppendWaitingCodexForkPaths expands a changed-path batch with any unresolved
// Codex fork whose missing replay parent just arrived on disk.
func (fp *Processor) AppendWaitingCodexForkPaths(ctx context.Context, paths []string) []string {
	if fp.Writer.PathRewriter != nil || len(paths) == 0 {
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
		waiters := fp.Writer.UnresolvedCodexForks.WaitersForParent(ctx, fp.Writer.DB, key)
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
			fp.Writer.UnresolvedCodexForks.Invalidate(waiter)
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

// IsSettledUnresolvedCodexForkOnlyError reports whether every error branch in
// err is a non-overflow defer-only retry whose paths are all tracked as
// unresolved Codex forks with verified missing parents. Only those errors are
// safe to keep poll metadata snapshots across, because parent arrival wakes the
// waiting forks; parent-inventory changes and non-Codex deferred retries must
// still be retried by polling.
func (fp *Processor) IsSettledUnresolvedCodexForkOnlyError(err error) bool {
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
				if !fp.Writer.UnresolvedCodexForks.HasSettledPath(p) {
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

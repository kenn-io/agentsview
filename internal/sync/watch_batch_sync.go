package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
)

// WatchBatchSyncer is the engine surface needed to classify and apply one
// public watcher batch. Engine implements it; narrow recorders can exercise
// planning without opening an archive.
type WatchBatchSyncer interface {
	SyncPathsContext(context.Context, []string) error
	HasActiveSessionSourceBelow(ctx context.Context, agent, path string) (bool, error)
	ReconciliationRootsForAgent(agent string) []string
	ReconcileWatchRoots(context.Context, []string, bool) error
	ReconcileWatchRootsAfterLostEvents(context.Context, []string, bool) error
}

type ownedWatchBatchSyncer interface {
	SyncWatchBatchThenRun(
		context.Context, filewatch.WatchBatch, *WatchRecoveryScope, func() error,
	) (SyncStats, error)
}

// ValidateWatchBatch rejects malformed or ambiguous public watcher scope
// before any archive work begins.
func ValidateWatchBatch(batch filewatch.WatchBatch, recovery *WatchRecoveryScope) error {
	if len(batch.Paths) == 0 && len(batch.Renames) == 0 &&
		len(batch.ReconcileRoots) == 0 && !batch.FullSync {
		return errors.New("watch batch contains no work")
	}
	for _, path := range batch.Paths {
		if strings.TrimSpace(path) == "" {
			return errors.New("watch batch contains a blank path")
		}
	}
	for _, root := range batch.ReconcileRoots {
		if strings.TrimSpace(root) == "" {
			return errors.New("watch batch contains a blank reconciliation root")
		}
	}
	for _, rename := range batch.Renames {
		if strings.TrimSpace(rename.Path) == "" {
			return errors.New("watch batch contains a rename with a blank path")
		}
		if rename.ItemType > filewatch.ItemIsDir {
			return fmt.Errorf("watch batch contains invalid rename item type %d", rename.ItemType)
		}
	}
	if batch.FullSync && (len(batch.Paths) > 0 || len(batch.Renames) > 0 ||
		len(batch.ReconcileRoots) > 0) {
		return errors.New("full watch batch cannot retain fine-grained work")
	}
	if (batch.FullSync || len(batch.Renames) > 0) && recovery == nil {
		return errors.New("authoritative watch batch requires recovery scope")
	}
	if recovery == nil {
		return nil
	}
	for _, root := range append(
		append([]string(nil), recovery.AvailableRoots...),
		recovery.DeferredRoots...,
	) {
		if strings.TrimSpace(root) == "" {
			return errors.New("watch recovery contains a blank root")
		}
	}
	for _, available := range recovery.AvailableRoots {
		for _, deferred := range recovery.DeferredRoots {
			if samePathOrDescendant(available, deferred) ||
				samePathOrDescendant(deferred, available) {
				return fmt.Errorf(
					"watch recovery available and deferred roots overlap: %q and %q",
					available, deferred,
				)
			}
		}
	}
	return nil
}

type watchBatchPlan struct {
	paths          []string
	reconcileRoots []string
	full           bool
	lostEvents     bool
	reasons        filewatch.WatchSyncReasons
}

// missingSourceCheckError reports that a batch saved every file it could read
// but could not decide whether its missing files were deleted or moved.
type missingSourceCheckError struct {
	cause error
	paths []string
}

func (e *missingSourceCheckError) Error() string {
	return "watcher source reconciliation: " + e.cause.Error()
}

func (e *missingSourceCheckError) Unwrap() error { return e.cause }

// failedBatchRetryPaths returns the paths a failed batch still has to sync.
// After a missingSourceCheckError only the missing files are left. Retrying the
// saved ones would parse and rewrite them again for as long as the check fails.
func failedBatchRetryPaths(err error, paths []string) []string {
	if check, ok := errors.AsType[*missingSourceCheckError](err); ok {
		paths = check.paths
	}
	return append([]string(nil), paths...)
}

func watchBatchReconciliationError(
	cause error, paths, roots []string, full, lostEvents bool, reasons filewatch.WatchSyncReasons,
) error {
	deferOnly := filewatch.IsDeferOnly(cause)
	// When discovery and reconciliation finished cleanly and only deferred
	// individual sources remain, the lost-events recovery pass is complete.
	// Keeping LostEvents=true on a defer-only retry would re-enter forced
	// overflow recovery and clear the caches that let deferred forks settle.
	retryLostEvents := lostEvents && !deferOnly
	scopedPaths, hasScopedPaths := errors.AsType[interface {
		error
		interface{ ReconciliationRetryPaths() []string }
	}](cause)
	var retryPaths []string
	if hasScopedPaths {
		retryPaths = watchDeduplicateStrings(scopedPaths.ReconciliationRetryPaths())
		hasScopedPaths = len(retryPaths) > 0
	}
	if !hasScopedPaths {
		retryPaths = watchDeduplicateStrings(paths)
	}
	scoped, hasScoped := errors.AsType[interface {
		error
		interface{ ReconciliationRetryRoots() []string }
	}](cause)
	var retryRoots []string
	hasScopedRoots := hasScoped
	if hasScopedRoots {
		retryRoots = watchDeduplicateStrings(scoped.ReconciliationRetryRoots())
	}
	if !hasScopedRoots {
		retryRoots = watchDeduplicateStrings(roots)
	}
	overflow, hasOverflow := errors.AsType[interface {
		error
		interface{ ReconciliationRetryOverflow() bool }
	}](cause)
	overflowed := hasOverflow && overflow.ReconciliationRetryOverflow()
	if overflowed && len(retryPaths) == 0 && len(retryRoots) == 0 {
		return &filewatch.BatchError{Cause: cause, Retry: filewatch.WatchBatch{
			FullSync: true, LostEvents: retryLostEvents, Reasons: reasons,
		}, DeferOnly: deferOnly}
	}
	if len(retryPaths) > 0 || len(retryRoots) > 0 {
		return &filewatch.BatchError{Cause: cause, Retry: filewatch.WatchBatch{
			Paths: retryPaths, ReconcileRoots: retryRoots, LostEvents: retryLostEvents, Reasons: reasons,
		}, DeferOnly: deferOnly}
	}
	if full {
		return &filewatch.BatchError{Cause: cause, Retry: filewatch.WatchBatch{
			FullSync: true, LostEvents: retryLostEvents, Reasons: reasons,
		}, DeferOnly: deferOnly}
	}
	retry := filewatch.WatchBatch{FullSync: full, LostEvents: retryLostEvents, Reasons: reasons}
	if !full && !hasScopedRoots {
		retry.ReconcileRoots = append([]string(nil), roots...)
	}
	return &filewatch.BatchError{Cause: cause, Retry: retry, DeferOnly: deferOnly}
}

func composeWatchBatchErrors(phases ...error) error {
	var present []error
	for _, phase := range phases {
		if phase != nil {
			present = append(present, phase)
		}
	}
	if len(present) == 0 {
		return nil
	}
	if len(present) == 1 {
		return present[0]
	}
	combined := filewatch.WatchBatch{}
	var preparationSet bool
	allDeferOnly := true
	causes := make([]error, 0, len(present))
	for _, phase := range present {
		causes = append(causes, phase)
		if !filewatch.IsDeferOnly(phase) {
			allDeferOnly = false
		}
		retry, hasRetry := errors.AsType[interface {
			error
			interface{ WatchRetryBatch() filewatch.WatchBatch }
		}](phase)
		if !hasRetry {
			continue
		}
		batch := retry.WatchRetryBatch()
		if !preparationSet {
			combined.PreparedBy = batch.PreparedBy
			preparationSet = true
		} else if combined.PreparedBy != batch.PreparedBy {
			combined.PreparedBy = nil
		}
		combined.Paths = append(combined.Paths, batch.Paths...)
		combined.ReconcileRoots = append(combined.ReconcileRoots, batch.ReconcileRoots...)
		combined.FullSync = combined.FullSync || batch.FullSync
		combined.LostEvents = combined.LostEvents || batch.LostEvents
		combined.StartupCatchup = combined.StartupCatchup || batch.StartupCatchup
		combined.Reasons |= batch.Reasons
	}
	if combined.FullSync {
		combined.PreparedBy = nil
		combined.Paths = nil
		combined.ReconcileRoots = nil
	} else {
		combined.Paths = watchDeduplicateStrings(combined.Paths)
		combined.ReconcileRoots = watchDeduplicateStrings(combined.ReconcileRoots)
	}
	return &filewatch.BatchError{
		Cause:     errors.Join(causes...),
		Retry:     combined,
		DeferOnly: allDeferOnly,
	}
}

func planWatchBatch(ctx context.Context,
	engine WatchBatchSyncer,
	batch filewatch.WatchBatch,
	recovery *WatchRecoveryScope,
	statPath func(string) (os.FileInfo, error),
) (watchBatchPlan, error) {
	plan := watchBatchPlan{
		paths:          append([]string(nil), batch.Paths...),
		full:           batch.FullSync,
		reconcileRoots: append([]string(nil), batch.ReconcileRoots...),
		lostEvents:     batch.LostEvents,
		// Retry batches carry only causes the batch actually recorded.
		// The caller_request label is a display fallback for the watcher
		// log line, not a cause to persist into retries.
		reasons: batch.Reasons,
	}
	type renameOwner struct {
		path  string
		agent string
	}
	authoritativePaths := make(map[string]struct{})
	authoritativeRenames := make(map[renameOwner]struct{})
	promoteDirectoryRename := func(rename filewatch.WatchRename) {
		roots := engine.ReconciliationRootsForAgent(rename.Agent)
		if rename.Agent == "" || len(roots) == 0 {
			plan.full = true
			return
		}
		for _, root := range roots {
			if watchRecoveryCoversProviderRoot(recovery, root) {
				plan.reconcileRoots = append(plan.reconcileRoots, root)
			}
		}
	}
	for _, rename := range batch.Renames {
		owner := renameOwner{path: rename.Path, agent: rename.Agent}
		if _, authoritative := authoritativeRenames[owner]; authoritative {
			continue
		}
		switch rename.ItemType {
		case filewatch.ItemIsFile:
			plan.paths = watchAppendUniqueString(plan.paths, rename.Path)
		case filewatch.ItemIsDir:
			promoteDirectoryRename(rename)
			authoritativePaths[rename.Path] = struct{}{}
			authoritativeRenames[owner] = struct{}{}
			plan.paths = watchRemoveString(plan.paths, rename.Path)
		case filewatch.ItemIsUnknown:
			info, err := statPath(rename.Path)
			if err == nil {
				if info.IsDir() {
					promoteDirectoryRename(rename)
					authoritativePaths[rename.Path] = struct{}{}
					authoritativeRenames[owner] = struct{}{}
					plan.paths = watchRemoveString(plan.paths, rename.Path)
				} else {
					plan.paths = watchAppendUniqueString(plan.paths, rename.Path)
				}
				continue
			}
			if !errors.Is(err, os.ErrNotExist) {
				return watchBatchPlan{}, fmt.Errorf(
					"classifying watcher rename %q: %w", rename.Path, err,
				)
			}
			hasDescendant, err := engine.HasActiveSessionSourceBelow(ctx,
				rename.Agent, rename.Path,
			)
			if err != nil {
				return watchBatchPlan{}, err
			}
			if hasDescendant {
				promoteDirectoryRename(rename)
				authoritativePaths[rename.Path] = struct{}{}
				authoritativeRenames[owner] = struct{}{}
				plan.paths = watchRemoveString(plan.paths, rename.Path)
			} else if _, authoritative := authoritativePaths[rename.Path]; !authoritative {
				plan.paths = watchAppendUniqueString(plan.paths, rename.Path)
			}
		}
	}
	plan.reconcileRoots = watchDeduplicateStrings(plan.reconcileRoots)
	return plan, nil
}

// ApplyWatchBatch classifies and applies one validated watcher batch.
func ApplyWatchBatch(
	ctx context.Context,
	engine WatchBatchSyncer,
	batch filewatch.WatchBatch,
	recovery *WatchRecoveryScope,
) (err error) {
	defer func() { err = filewatch.ErrorWithReasons(err, batch.Reasons) }()
	if err := ValidateWatchBatch(batch, recovery); err != nil {
		return err
	}
	if owned, ok := engine.(ownedWatchBatchSyncer); ok {
		_, err := owned.SyncWatchBatchThenRun(ctx, batch, recovery, nil)
		return err
	}
	plan, err := planWatchBatch(ctx, engine, batch, recovery, os.Stat)
	if err != nil {
		return err
	}
	if len(plan.paths) > 0 {
		if err := engine.SyncPathsContext(ctx, plan.paths); err != nil {
			if !filewatch.IsDeferOnly(err) {
				retry := filewatch.WatchBatch{FullSync: plan.full, LostEvents: plan.lostEvents, Reasons: plan.reasons}
				if !plan.full {
					retry.Paths = failedBatchRetryPaths(err, plan.paths)
					retry.ReconcileRoots = append(
						[]string(nil), plan.reconcileRoots...,
					)
				}
				return &filewatch.BatchError{Cause: err, Retry: retry}
			}
			pathErr := watchBatchReconciliationError(
				err, plan.paths, nil, plan.full, plan.lostEvents, plan.reasons,
			)
			if plan.full {
				plan.reconcileRoots = watchRecoveryAvailableRoots(recovery)
			}
			var rootErr error
			if len(plan.reconcileRoots) > 0 {
				if plan.lostEvents {
					rootErr = engine.ReconcileWatchRootsAfterLostEvents(ctx, plan.reconcileRoots, false)
				} else {
					rootErr = engine.ReconcileWatchRoots(ctx, plan.reconcileRoots, false)
				}
				if rootErr != nil {
					rootErr = watchBatchReconciliationError(rootErr, nil, plan.reconcileRoots, false, plan.lostEvents, plan.reasons)
				}
			}
			return composeWatchBatchErrors(pathErr, rootErr)
		}
	}
	if plan.full {
		reconcileRoots := watchRecoveryAvailableRoots(recovery)
		if len(reconcileRoots) == 0 {
			return nil
		}
		if plan.lostEvents {
			err = engine.ReconcileWatchRootsAfterLostEvents(
				ctx, reconcileRoots, false,
			)
		} else {
			err = engine.ReconcileWatchRoots(ctx, reconcileRoots, false)
		}
		if err != nil {
			return watchBatchReconciliationError(err, nil, nil, true, plan.lostEvents, plan.reasons)
		}
		return nil
	}
	if len(plan.reconcileRoots) == 0 {
		return nil
	}
	if plan.lostEvents {
		err = engine.ReconcileWatchRootsAfterLostEvents(
			ctx, plan.reconcileRoots, false,
		)
	} else {
		err = engine.ReconcileWatchRoots(ctx, plan.reconcileRoots, false)
	}
	if err != nil {
		return watchBatchReconciliationError(
			err, nil, plan.reconcileRoots, false, plan.lostEvents, plan.reasons,
		)
	}
	return nil
}

// SyncWatchBatchThenRun applies one bounded watcher batch and invokes work
// while holding the same engine lock. A push therefore observes the applied
// archive state without allowing another sync to enter between those steps.
func (e *Engine) SyncWatchBatchThenRun(
	ctx context.Context,
	batch filewatch.WatchBatch,
	recovery *WatchRecoveryScope,
	work func() error,
) (stats SyncStats, err error) {
	if e.refuseWriteInForceParse("SyncWatchBatchThenRun") {
		return SyncStats{}, nil
	}
	if err := ValidateWatchBatch(batch, recovery); err != nil {
		return SyncStats{}, err
	}
	ctx, drain := e.bindLiveDrain(ctx)
	op := e.beginSyncOperation(ctx, syncOperationScope{
		kind: "watcher", roots: len(batch.ReconcileRoots), paths: len(batch.Paths),
		lostEvents: batch.LostEvents, full: batch.FullSync,
	})
	if filewatch.AllowsLiveHandoff(batch) && work == nil {
		e.syncMu.LockLive()
	} else {
		e.syncMu.Lock()
	}
	op.acquiredLock()
	changed := false
	defer func() {
		op.finish(ctx, err)
		e.syncMu.Unlock()
		if changed {
			e.emit("sessions")
		}
	}()
	stats, changed, err = e.applyWatchBatchLocked(ctx, batch, recovery, work)
	if drain != nil {
		err = composeWatchBatchErrors(err, drain.err)
	}
	return stats, err
}

// applyWatchBatchLocked applies one validated batch while the caller holds the
// engine lock. It reports whether sessions changed so the caller can announce
// them after releasing the lock.
func (e *Engine) applyWatchBatchLocked(
	ctx context.Context,
	batch filewatch.WatchBatch,
	recovery *WatchRecoveryScope,
	work func() error,
) (stats SyncStats, changed bool, err error) {
	preparation := &recoveryCachePreparation{prepared: batch.PreparedBy == e && !batch.FullSync && len(batch.Renames) == 0}
	ctx = context.WithValue(ctx, recoveryCachePreparationKey{}, preparation)
	var titleRetry filewatch.WatchBatch
	ctx = context.WithValue(ctx, nativeTitleRetryContextKey{}, &titleRetry)
	// Nil when a pass drains this batch in place during a live handoff, so the
	// batch never reports into the suspended pass's diagnostics.
	op := e.operationDiagnostics.active.Load()
	defer func() {
		if len(titleRetry.Paths) > 0 {
			err = composeWatchBatchErrors(err, &filewatch.BatchError{Cause: errors.New("native title reconciliation failed"), Retry: titleRetry})
		}
		err = filewatch.ErrorWithReasons(err, batch.Reasons)
		e.clearCurrentProgress()
	}()
	op.setPhase("planning")
	e.reportProgress(nil, Progress{
		Phase:  PhaseDiscovering,
		Detail: "Planning watcher batch",
	})
	statPath := e.writer.Stat
	if statPath == nil {
		statPath = os.Stat
	}
	plan, err := planWatchBatch(ctx, e, batch, recovery, statPath)
	if err != nil {
		return SyncStats{}, changed, err
	}
	var pathPhaseErr error

	if len(plan.paths) > 0 {
		op.setPhase("changed_paths")
		pathStats, tombstoned, pathErr := e.syncChangedPathsLocked(ctx, plan.paths)
		op.recordStats(pathStats)
		mergeSyncStats(&stats, pathStats)
		changed = changed || pathStats.hasSessionChanges() || tombstoned > 0
		if pathErr != nil {
			if !filewatch.IsDeferOnly(pathErr) {
				retry := filewatch.WatchBatch{FullSync: plan.full, LostEvents: plan.lostEvents, Reasons: plan.reasons}
				if !plan.full {
					retry.Paths = failedBatchRetryPaths(pathErr, plan.paths)
					retry.ReconcileRoots = append(
						[]string(nil), plan.reconcileRoots...,
					)
				}
				return stats, changed, &filewatch.BatchError{Cause: pathErr, Retry: retry}
			}
			pathPhaseErr = watchBatchReconciliationError(
				pathErr, plan.paths, nil, plan.full, plan.lostEvents, plan.reasons,
			)
		}
	}

	reconcileRoots := plan.reconcileRoots
	if plan.full {
		reconcileRoots = watchRecoveryAvailableRoots(recovery)
	}
	var reconcilePhaseErr error
	if len(reconcileRoots) > 0 {
		reconcileStats, tombstoned, _, reconcileErr := e.reconcileScopedWatchRootsLocked(
			ctx, "", reconcileRoots, false, plan.lostEvents, nil,
		)
		mergeSyncStats(&stats, reconcileStats)
		changed = changed || reconcileStats.hasSessionChanges() || tombstoned > 0
		if reconcileErr != nil {
			reconcilePhaseErr = watchBatchReconciliationError(
				reconcileErr, nil, reconcileRoots, plan.full, plan.lostEvents, plan.reasons,
			)
			_, localised := parser.IncompleteDiscoveryScopes(reconcileErr)
			if preparation.prepared && localised && reconcileStats.Failed == 0 &&
				reconcileStats.Deferred == 0 && !reconcileStats.Aborted {
				if retry, ok := errors.AsType[*filewatch.BatchError](reconcilePhaseErr); ok && !retry.Retry.FullSync {
					retry.Retry.PreparedBy = e
				}
			}
		}
	}
	if err := composeWatchBatchErrors(pathPhaseErr, reconcilePhaseErr); err != nil {
		return stats, changed, err
	}
	if err := ctx.Err(); err != nil {
		return stats, changed, err
	}
	if stats.Deferred > 0 {
		return stats, changed, nil
	}
	e.clearCurrentProgress()
	if work != nil {
		op.setPhase("signal_flush")
		// work typically reads or pushes SQLite rows, so settle deferred
		// signal recomputes first. Without work, a flush would only undo
		// the debounce: a live watcher batch arrives every few seconds.
		e.writer.SignalSched.FlushAllInline(ctx)
		op.setPhase("post_sync")
		if err := work(); err != nil {
			return stats, changed, err
		}
	}
	return stats, changed, nil
}

// watchRecoveryAvailableRoots keeps the recovery dereference local to the
// nil check. ValidateWatchBatch already requires a recovery scope whenever a
// plan can become full, but callers and static analyzers need not reproduce
// that cross-function implication.
func watchRecoveryAvailableRoots(recovery *WatchRecoveryScope) []string {
	if recovery == nil {
		return nil
	}
	return recovery.AvailableRoots
}

func watchRecoveryCoversProviderRoot(
	recovery *WatchRecoveryScope, root string,
) bool {
	if recovery == nil {
		return false
	}
	for _, deferred := range recovery.DeferredRoots {
		if samePathOrDescendant(root, deferred) ||
			samePathOrDescendant(deferred, root) {
			return false
		}
	}
	for _, available := range recovery.AvailableRoots {
		if samePathOrDescendant(available, root) {
			return true
		}
	}
	return false
}

func watchRemoveString(values []string, remove string) []string {
	return slices.DeleteFunc(values, func(value string) bool { return value == remove })
}

func watchDeduplicateStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func watchAppendUniqueString(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

// WatchRecoveryScope is the transport-safe availability snapshot used when a
// full or rename batch needs authoritative reconciliation.
type WatchRecoveryScope struct {
	AvailableRoots []string `json:"available_roots,omitempty"`
	DeferredRoots  []string `json:"deferred_roots,omitempty"`
}

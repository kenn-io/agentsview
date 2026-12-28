package main

import (
	"context"
	"errors"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/filewatch"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func syncLifecycleOutcome(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	if err != nil {
		return "failed"
	}
	return "completed"
}

type startupReconciler interface {
	ReconcileStartupWatchRoots(context.Context, []string, bool) error
}

// completeWorkerStartupReconciliation closes the worker-to-watcher event gap
// and acknowledges the worker result. The callbacks keep this orchestration
// testable while preserving the engine's existing lock and dispatch behavior.
func completeWorkerStartupReconciliation(
	ctx context.Context,
	roots []string,
	workerStats syncpkg.SyncStats,
	retainLinks func(bool),
	reconciler startupReconciler,
	queueRetry func(filewatch.WatchBatch) bool,
	record func(syncpkg.SyncStats, error),
) {
	started := time.Now()
	log.Printf("startup gap reconciliation started: roots=%d", len(roots))

	// Transfer unfinished links before the gap pass decides whether to link.
	// Consume the carried flag so acknowledgment cannot rearm a completed repair.
	retainLinks(workerStats.LinksPending)
	workerStats.LinksPending = false
	var gapErr error
	if len(roots) > 0 {
		gapErr = reconciler.ReconcileStartupWatchRoots(ctx, roots, false)
	}
	if gapErr != nil && ctx.Err() == nil {
		// Hand the failed gap reconciliation to the watcher's retry queue before
		// dispatch opens, as the original inline startup path did.
		retained := queueRetry(gapReconciliationRetryBatch(gapErr))
		if deferred, ok := gapErr.(interface{ ReconciliationRetryDeferOnly() bool }); ok && retained && deferred.ReconciliationRetryDeferOnly() {
			gapErr = nil
		} else if files, ok := gapErr.(interface{ ReconciliationRetryFileOnly() bool }); ok && retained && files.ReconciliationRetryFileOnly() {
			gapErr = nil
		} else if yielded, ok := gapErr.(interface{ ReconciliationRetryYieldOnly() bool }); ok && retained && yielded.ReconciliationRetryYieldOnly() {
			gapErr = nil
		}
	}
	record(workerStats, gapErr)

	outcome := syncLifecycleOutcome(ctx, gapErr)
	if gapErr != nil {
		log.Printf(
			"startup gap reconciliation finished: roots=%d duration=%s outcome=%s error_type=%T",
			len(roots), time.Since(started).Round(time.Millisecond), outcome, gapErr,
		)
		return
	}
	log.Printf(
		"startup gap reconciliation finished: roots=%d duration=%s outcome=%s",
		len(roots), time.Since(started).Round(time.Millisecond), outcome,
	)
}

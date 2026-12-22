package main

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sync"
)

// Local workers return write ownership before attached history is read, so the
// daemon's watcher can publish fresh local work between archived sources.
func withAttachedSources(manager *archivesource.Manager, local server.LocalSyncRunner) server.LocalSyncRunner {
	if manager == nil {
		return local
	}
	return func(ctx context.Context, progress func(sync.Progress)) (sync.SyncStats, error) {
		stats, err := local(ctx, progress)
		if !canDrainAttachedSources(stats, err) {
			return stats, err
		}
		return drainAttachedSources(ctx, manager, progress, stats, err)
	}
}

// Worker stats mark incomplete discovery as aborted for reconciliation.
// Only a terminal report from the worker itself rules out a handoff error.
func canDrainAttachedSources(stats sync.SyncStats, err error) bool {
	if err == nil {
		return !stats.Aborted
	}
	report, ok := err.(*workerReportedError) //nolint:errorlint // A joined recovery error must block imports.
	return ok && report.completedPass
}

func drainAttachedSources(ctx context.Context, manager *archivesource.Manager, progress sync.ProgressFunc, stats sync.SyncStats, localErr error) (sync.SyncStats, error) {
	archiveStats, err := manager.Drain(ctx, progress)
	stats.Merge(archiveStats)
	if localErr == nil {
		return stats, err
	}
	if err != nil {
		// %v: a wrapped DrainError would make the CLI exit 0.
		return stats, fmt.Errorf("%w; %v", localErr, err) //nolint:errorlint
	}
	return stats, localErr
}

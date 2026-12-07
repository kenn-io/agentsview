package main

import (
	"context"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
)

type remoteImportScopeKey struct{}

// reportRemoteImportScope is the RemoteSync.ImportScope hook for the attempt
// running under ctx, or nil outside a bounded attempt.
func reportRemoteImportScope(ctx context.Context) func(bool) {
	report, _ := ctx.Value(remoteImportScopeKey{}).(func(bool))
	return report
}

// startRemoteAttempt bounds one host attempt from its admission to the HTTP
// cleanup registry; waiting for that admission is never charged. Preparation reports whether
// the import is full, which only it can tell: a retained or overflowed full
// journal looks incremental from the archive. Until that report, during target
// resolution and the manifest comparison, the attempt is held to the larger of
// sync_timeout and full_sync_timeout. The report then applies its own budget,
// still counted from admission, and expires at once if that has elapsed. An
// expiry cancels the returned context with context.DeadlineExceeded as cause.
func startRemoteAttempt(
	parent context.Context, host config.RemoteHost,
) (context.Context, func()) {
	incremental, full := host.SyncTimeout, host.FullSyncTimeout
	if incremental == 0 {
		incremental = 10 * time.Minute
	}
	if full == 0 {
		full = time.Hour
	}
	started := time.Now()
	capped, stopCap := context.WithTimeout(parent, max(incremental, full))
	ctx, cancel := context.WithCancelCause(capped)
	var once sync.Once
	var timer *time.Timer
	report := func(isFull bool) {
		once.Do(func() {
			budget := incremental
			if isFull {
				budget = full
			}
			remaining := budget - time.Since(started)
			if remaining <= 0 {
				cancel(context.DeadlineExceeded)
				return
			}
			timer = time.AfterFunc(remaining, func() {
				cancel(context.DeadlineExceeded)
			})
		})
	}
	release := func() {
		once.Do(func() {})
		if timer != nil {
			timer.Stop()
		}
		cancel(nil)
		stopCap()
	}
	return context.WithValue(ctx, remoteImportScopeKey{}, report), release
}

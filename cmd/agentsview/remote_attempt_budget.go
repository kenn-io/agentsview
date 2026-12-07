package main

import (
	"context"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/remotesync"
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
// expiry cancels the returned context with a remotesync.AttemptDeadlineError
// cause wrapping context.DeadlineExceeded, so the pull records a timeout
// rather than a cancellation.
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
	expired := &remotesync.AttemptDeadlineError{Err: context.DeadlineExceeded}
	capped, stopCap := context.WithTimeoutCause(parent, max(incremental, full), expired)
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
				cancel(expired)
				return
			}
			timer = time.AfterFunc(remaining, func() {
				cancel(expired)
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

// remoteFullPulls owns which push-watcher hosts still need a full pull.
// Startup requests one for every host before a --full or pending archive
// rebuild can be installed; only a successful full pull of that host clears
// it. No other code decides whether a host still owes a full pull. Startup
// and the scheduled workers share one set, so a request that startup could
// not finish, through deferred local processing, a host failure, or retained
// cleanup, is carried by the next startup retry or scheduled pull.
type remoteFullPulls struct {
	mu      sync.Mutex
	pending map[string]bool
}

func (p *remoteFullPulls) request(hosts []config.RemoteHost) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		p.pending = make(map[string]bool, len(hosts))
	}
	for _, host := range hosts {
		p.pending[host.Host] = true
	}
}

// run pulls host in full while it has a request and clears the request once
// that full pull succeeds.
func (p *remoteFullPulls) run(run remoteSyncRunner) remoteSyncRunner {
	return func(ctx context.Context, cfg config.Config, database *db.DB, host config.RemoteHost, full bool) (remotesync.SyncStats, error) {
		p.mu.Lock()
		full = full || p.pending[host.Host]
		p.mu.Unlock()
		stats, err := run(ctx, cfg, database, host, full)
		if err == nil && full {
			p.mu.Lock()
			delete(p.pending, host.Host)
			p.mu.Unlock()
		}
		return stats, err
	}
}

package main

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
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

// remoteAttemptStartsFull reports whether the archive state alone already
// requires a full import: a requested full sync, an unreadable or outdated
// import version, or no mirror to compare with.
func remoteAttemptStartsFull(
	ctx context.Context, cfg config.Config, database *db.DB,
	host config.RemoteHost, full bool,
) bool {
	imported, err := database.RemoteImportDataVersion(ctx, host.Host)
	entries, readErr := os.ReadDir(remotesync.MirrorDir(cfg.DataDir, host.Host))
	return full || err != nil || imported != db.CurrentDataVersion() ||
		readErr != nil || len(entries) == 0
}

// remoteAttemptBudget bounds one host attempt from its admission to the
// shared locks; waiting for those locks is never charged. A full import
// receives full_sync_timeout and an incremental one sync_timeout. The archive
// state cannot always tell a retained or overflowed full journal from an
// incremental one, so until the import reports its real scope the attempt is
// held to the larger of the two budgets. That scope-unknown phase covers
// target resolution and the manifest comparison. The reported scope then
// selects its own budget, still counted from admission: a smaller budget
// expires at its own deadline, and a scope whose budget has already elapsed
// expires at once. The state heuristic stays as a floor because it also
// covers a scoped data rebuild, which the import does not call full.
type remoteAttemptBudget struct {
	ctx         context.Context
	release     func()
	started     time.Time
	incremental time.Duration
	full        time.Duration
	limit       time.Duration
	cancel      context.CancelCauseFunc
	expired     atomic.Bool
	mu          sync.Mutex
	scoped      bool
	timer       *time.Timer
}

func startRemoteAttempt(
	parent context.Context, host config.RemoteHost, startsFull bool,
) *remoteAttemptBudget {
	incremental, full := host.SyncTimeout, host.FullSyncTimeout
	if incremental == 0 {
		incremental = 10 * time.Minute
	}
	if full == 0 {
		full = time.Hour
	}
	limit := incremental
	if startsFull || full > incremental {
		limit = full
	}
	capped, stopCap := context.WithTimeout(parent, limit)
	ctx, cancel := context.WithCancelCause(capped)
	b := &remoteAttemptBudget{
		started: time.Now(), incremental: incremental, full: full, limit: limit,
		cancel: cancel, scoped: startsFull,
	}
	b.ctx = context.WithValue(ctx, remoteImportScopeKey{}, b.importScope)
	b.release = func() {
		b.mu.Lock()
		if b.timer != nil {
			b.timer.Stop()
		}
		b.mu.Unlock()
		cancel(nil)
		stopCap()
	}
	return b
}

// importScope records the import's real scope once and applies its budget
// when that is shorter than the provisional bound.
func (b *remoteAttemptBudget) importScope(full bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.scoped {
		return
	}
	b.scoped = true
	budget := b.incremental
	if full {
		budget = b.full
	}
	if budget >= b.limit {
		return
	}
	remaining := budget - time.Since(b.started)
	if remaining <= 0 {
		b.expire()
		return
	}
	b.timer = time.AfterFunc(remaining, b.expire)
}

func (b *remoteAttemptBudget) expire() {
	b.expired.Store(true)
	b.cancel(context.DeadlineExceeded)
}

// deadlineExceeded reports a budget expiry, not cancellation by the caller.
func (b *remoteAttemptBudget) deadlineExceeded(caller context.Context) bool {
	return caller.Err() == nil &&
		(b.expired.Load() || b.ctx.Err() == context.DeadlineExceeded)
}

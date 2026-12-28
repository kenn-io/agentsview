package db

import (
	"context"
	"sync"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/kept"
)

// usageState holds the usage cache, the results kept in memory, and the
// background pass that fills the cache.
type usageState struct {
	UsageCache           *UsageCacheManager
	usageKept            kept.Memo[DailyUsageResult]
	usageFlights         kept.Flights[DailyUsageResult]
	usageBackfillMu      sync.Mutex
	usageBackfillCancel  context.CancelFunc
	usageBackfillDone    chan struct{}
	usageBackfillErr     error
	usageBackfillStarted func()
	usageBackfillRerun   bool // queues one more pass after the active one
	// usageBackfillEnabled records that this process explicitly started
	// background backfill (the daemon lifecycle). Reopen restarts a pass
	// only then, so CLI resyncs never trigger an unrequested archive scan.
	usageBackfillEnabled  bool
	usageNotifyWork       func() (func(), bool)
	usagePricing          atomic.Pointer[usagePricingEntry]
	usageSource           UsageCacheSource
	usageSourceIdentityMu sync.Mutex
	// usageSourceDatabaseID holds the external source identity from the latest capture.
	usageSourceDatabaseID atomic.Pointer[string]
}

// followArchive ties the usage cache to the archive it was built from.
func (db *DB) followArchive() {
	db.UsageCache = newUsageCacheManager(db.UsageCachePath())
	db.UsageCache.attachArchive(db)
	db.usageKept = newDailyUsageMemo()
	dropKept := func() { db.usageKept.DeleteSlots(func(string) bool { return true }) }
	db.Follow(Follower{
		SwapReader: func(swap func()) {
			dropKept()
			swap()
		},
		PricingChanged:  dropKept,
		SessionsChanged: func(ids []string) { db.UsageCache.NotifySessions(ids) },
		Pause:           db.StopUsageCacheBackfill,
		Retire:          func(databaseID string) error { return db.UsageCache.RetireExcept(databaseID) },
		Resume:          db.RestartUsageCacheBackfillIfEnabled,
		Stop:            db.usageFlights.Stop,
		Close:           func() error { return db.UsageCache.Close() },
	})
}

// sourceDatabaseID identifies the database behind an external usage source.
func (db *DB) sourceDatabaseID(ctx context.Context) (string, error) {
	// Every capture refreshes this identity and every prepared window
	// compares it with its capture, so a changed source is retried.
	if id := db.usageSourceDatabaseID.Load(); id != nil {
		return *id, nil
	}
	probe, err := db.usageSource.CaptureUsage(ctx, UsageSourceRequest{IDs: &[]string{}})
	if err == nil && probe.DatabaseID != "" {
		if !db.usageSourceDatabaseID.CompareAndSwap(nil, &probe.DatabaseID) {
			return *db.usageSourceDatabaseID.Load(), nil
		}
	}
	return probe.DatabaseID, err
}

// UseTemporaryUsageCache directs derived usage caches into a temporary file
// instead of creating cache databases or leases beside the archive. Call it
// before the first usage query; generations already opened keep their storage.
func (db *DB) UseTemporaryUsageCache() {
	db.UsageCache.mu.Lock()
	defer db.UsageCache.mu.Unlock()
	db.UsageCache.temporaryOnly = true
}

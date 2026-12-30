package usagedb

import (
	"context"
	"sync"
	"sync/atomic"

	"go.kenn.io/agentsview/internal/db"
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
func (store *Usage) followArchive() {
	store.UsageCache = newUsageCacheManager(store.UsageCachePath())
	store.UsageCache.attachArchive(store)
	store.usageKept = newDailyUsageMemo()
	dropKept := func() { store.usageKept.DeleteSlots(func(string) bool { return true }) }
	store.Follow(db.Follower{
		SwapReader: func(swap func()) {
			dropKept()
			swap()
		},
		PricingChanged:  dropKept,
		SessionsChanged: func(ids []string) { store.UsageCache.NotifySessions(ids) },
		Pause:           store.StopUsageCacheBackfill,
		Retire:          func(databaseID string) error { return store.UsageCache.RetireExcept(databaseID) },
		Resume:          store.RestartUsageCacheBackfillIfEnabled,
		Stop:            store.usageFlights.Stop,
		Close:           func() error { return store.UsageCache.Close() },
	})
}

// sourceDatabaseID identifies the database behind an external usage source.
func (store *Usage) sourceDatabaseID(ctx context.Context) (string, error) {
	// Every capture refreshes this identity and every prepared window
	// compares it with its capture, so a changed source is retried.
	if id := store.usageSourceDatabaseID.Load(); id != nil {
		return *id, nil
	}
	probe, err := store.usageSource.CaptureUsage(ctx, UsageSourceRequest{IDs: &[]string{}})
	if err == nil && probe.DatabaseID != "" {
		if !store.usageSourceDatabaseID.CompareAndSwap(nil, &probe.DatabaseID) {
			return *store.usageSourceDatabaseID.Load(), nil
		}
	}
	return probe.DatabaseID, err
}

// UseTemporaryUsageCache directs derived usage caches into a temporary file
// instead of creating cache databases or leases beside the archive. Call it
// before the first usage query; generations already opened keep their storage.
func (store *Usage) UseTemporaryUsageCache() {
	store.UsageCache.mu.Lock()
	defer store.UsageCache.mu.Unlock()
	store.UsageCache.temporaryOnly = true
}

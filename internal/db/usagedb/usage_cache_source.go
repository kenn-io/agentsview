package usagedb

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// UsageSourceVersion identifies the committed facts of a session.
type UsageSourceVersion = usageSourceVersion

// UsageSourceSession is the metadata that determines attribution and filters.
type UsageSourceSession = UsageQuerySession

// UsageSourceSnapshot contains values copied from one source transaction.
type UsageSourceSnapshot = usageQuerySnapshot

// ErrUsageSourceUnavailable means the source cannot currently support caching.
var ErrUsageSourceUnavailable = errors.New("usage cache source unavailable")

var errUsageCacheRevisionRewound = errors.New("usage cache source revision rewound")

// UsageSourceRequest selects a window, explicit sessions, or journal changes.
// A non-nil IDs selects exactly those sessions, including an empty set.
type UsageSourceRequest struct {
	Filter        UsageFilter
	IDs           *[]string
	AfterRevision *int64
}

// UsageSourceAccount is one imported account billing record.
type UsageSourceAccount struct {
	ID                                                                                int64
	Agent, Timestamp, Model, DedupKey                                                 string
	InputTokens, OutputTokens, CacheWriteTokens, CacheReadTokens, ChargedMicrodollars int64
	Headless                                                                          bool
}

// UsageCacheSource supplies source snapshots while the shared cache owns facts,
// pricing, deduplication, publication, and generation lifetimes.
type UsageCacheSource interface {
	CaptureUsage(context.Context, UsageSourceRequest) (UsageSourceSnapshot, error)
	StreamUsage(context.Context, []string, func(string, usagefacts.Fact) error) (UsageSourceSnapshot, error)
	StreamUsageAccounts(context.Context, func(UsageSourceAccount) error) (string, int64, error)
	BuildProjectIdentityMap(context.Context, []string) (map[string]export.ProjectMapEntry, error)
	UsageSessionNames(context.Context, []string) (map[string][2]string, error)
}

// UsageCacheReader exposes aggregate reads backed by the shared cache engine.
// A read that would first have to fill or rebuild much of the cache returns
// an error instead, so the caller serves its direct read, and one background
// worker brings the cache up to date for later reads.
type UsageCacheReader struct {
	engine *Usage
	// deferWork makes reads hand large preparation to the warm worker.
	deferWork bool

	warmMu         sync.Mutex
	warmPending    map[string]bool // timezone names waiting for a warm pass
	warmRequested  map[string]time.Time
	warmDiscover   bool          // retry launch discovery after a transient failure
	warmRunning    string        // timezone of the running warm pass
	warmBusy       bool          // a warm pass is running
	warmIdle       chan struct{} // closed while no warm pass runs
	warmFailed     chan struct{} // closed after the first failed pass
	warmCtx        context.Context
	warmCancel     context.CancelFunc
	warmRetryDelay time.Duration
	readyID        string
	readyZones     map[string]bool
	// directReads counts callers serving a direct read after a deferred
	// read; lastDeferred is when a read last deferred. A warm pass waits
	// for both to settle, so it does not compete with those direct reads.
	directReads  int
	lastDeferred time.Time
	// warmRetryAt is when an unavailable source may be probed again. Until
	// then unready reads stay on the direct path without queueing a pass.
	warmRetryAt time.Time
	// logger receives the reader's warm-pass and fallback messages; nil
	// means the standard logger.
	logger atomic.Pointer[log.Logger]
}

// UsageChangeSummary describes journal changes after a claimed revision.
type UsageChangeSummary struct {
	Sessions int // sessions with changed usage or metadata
}

// UsageChangeSummarizer lets a deferring read bound work first by journal
// size and then, for larger refreshes, by the rows it would need to read.
type UsageChangeSummarizer interface {
	SummarizeUsageChanges(ctx context.Context, afterRevision int64) (UsageChangeSummary, error)
	UsageRefreshFits(ctx context.Context, ids []string, maxRows int) (bool, error)
}

const (
	// usageWarmDirectReadWait bounds how long a warm pass yields to direct
	// reads, so steady traffic cannot postpone it indefinitely.
	usageWarmDirectReadWait = 30 * time.Second
	// Give the page time to consume a direct response before warming resumes.
	usageWarmDeferGrace       = time.Second
	usageWarmPollInterval     = 10 * time.Millisecond
	usageWarmRetryDelay       = 5 * time.Second
	usageWarmWriteTimeout     = 5 * time.Second
	usageWarmDiscoveryTimeout = 30 * time.Second
)

type usageWarmCheckpointKey struct{}

// NewUsageCacheReader keeps each remote target in its own retirement directory.
// The source identity further separates incarnations inside that directory.
func NewUsageCacheReader(directory string, source UsageCacheSource) (*UsageCacheReader, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		log.Printf("creating persistent usage cache directory: %v; using temporary storage", err)
	}
	engine := &Usage{}
	engine.DB = db.NewExternal(engine.sourceDatabaseID)
	engine.usageSource = source
	engine.UsageCache = newUsageCacheManager(filepath.Join(directory, "source"))
	engine.UsageCache.attachArchive(engine)
	// Warm passes belong to the reader, not to the request that queued them,
	// so they start from Background and end when Close cancels them.
	warmCtx, warmCancel := context.WithCancel(context.Background())
	idle := make(chan struct{})
	close(idle)
	return &UsageCacheReader{
		engine: engine, warmPending: make(map[string]bool), warmRequested: make(map[string]time.Time), warmIdle: idle,
		warmCtx: warmCtx, warmCancel: warmCancel, warmRetryDelay: usageWarmRetryDelay,
	}, nil
}

// SetLogger sends the reader's warm-pass and fallback messages to logger.
func (reader *UsageCacheReader) SetLogger(logger *log.Logger) {
	reader.logger.Store(logger)
}

// Logger returns the logger set by SetLogger, or the standard logger.
func (reader *UsageCacheReader) Logger() *log.Logger {
	if logger := reader.logger.Load(); logger != nil {
		return logger
	}
	return log.Default()
}

func (reader *UsageCacheReader) Close() error {
	reader.warmCancel()
	reader.warmMu.Lock()
	idle := reader.warmIdle
	reader.warmMu.Unlock()
	<-idle
	reader.flushWarmRequests(context.Background())
	return reader.engine.UsageCache.Close()
}

// DeferWork makes reads that would fill or rebuild much of the cache return
// an error and queue a background warm pass instead. Call it before reads.
func (reader *UsageCacheReader) DeferWork() { reader.deferWork = true }

// WarmUnready queues launch-time fills for unready local and recent zones.
func (reader *UsageCacheReader) WarmUnready(ctx context.Context) error {
	if !reader.deferWork {
		return nil
	}
	err := reader.warmUnready(ctx)
	if err != nil && ctx.Err() == nil {
		reader.warmMu.Lock()
		if reader.warmCtx.Err() == nil {
			reader.warmDiscover = true
			reader.startWarmLocked()
		}
		reader.warmMu.Unlock()
	}
	return err
}

func (reader *UsageCacheReader) warmUnready(ctx context.Context) error {
	id, err := reader.engine.GetDatabaseID(ctx)
	if err != nil {
		return err
	}
	cache, release, err := reader.engine.UsageCache.AcquireGeneration(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	locations, err := usageBackfillLocations(ctx, cache, (UsageFilter{}).Location())
	if err != nil {
		return err
	}
	for i, location := range locations {
		filter := UsageFilter{}
		if i > 0 {
			filter.Timezone = location.String()
		}
		reader.deferRead(filter, false)
	}
	return nil
}

// LoadReadiness opens the persisted generation and loads its completed zones
// before the reader starts serving requests. A failed probe leaves every zone
// unready; the background worker will retry it.
func (reader *UsageCacheReader) LoadReadiness(ctx context.Context) error {
	id, err := reader.engine.GetDatabaseID(ctx)
	if err != nil {
		return err
	}
	cache, release, err := reader.engine.UsageCache.AcquireGeneration(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	rows, err := cache.DB.QueryContext(ctx, `SELECT timezone_key FROM usage_rollup_timezones WHERE change_revision IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	zones := make(map[string]bool)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		zones[key] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	reader.warmMu.Lock()
	reader.readyID, reader.readyZones = id, zones
	reader.warmMu.Unlock()
	return nil
}

// ResetEpoch changes when a reader rejects a rewound source history.
func (reader *UsageCacheReader) ResetEpoch(ctx context.Context) (int64, error) {
	databaseID := reader.engine.usageSourceDatabaseID.Load()
	if databaseID == nil {
		return 0, ErrUsageCacheWarming
	}
	manager := reader.engine.UsageCache
	manager.mu.Lock()
	cache := manager.Generations[*databaseID]
	if cache == nil {
		manager.mu.Unlock()
		return 0, ErrUsageCacheWarming
	}
	release, ok := cache.acquire()
	manager.mu.Unlock()
	if !ok {
		return 0, ErrUsageCacheWarming
	}
	defer release()
	return readUsageResetEpoch(ctx, cache.DB)
}

func (reader *UsageCacheReader) readContext(ctx context.Context) context.Context {
	if !reader.deferWork {
		return ctx
	}
	return withUsageWorkDeferred(ctx)
}

// WaitWarm waits until no background warm pass is running or queued.
func (reader *UsageCacheReader) WaitWarm(ctx context.Context) error {
	reader.warmMu.Lock()
	idle := reader.warmIdle
	reader.warmMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-idle:
		return nil
	}
}

// WaitWarmAttempt waits for the warm queue to drain or a pass to fail.
// Failed work remains queued for the warm worker to retry.
func (reader *UsageCacheReader) WaitWarmAttempt(ctx context.Context) error {
	reader.warmMu.Lock()
	idle, failed := reader.warmIdle, reader.warmFailed
	reader.warmMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-idle:
		return nil
	case <-failed:
		return nil
	}
}

func (reader *UsageCacheReader) GetDailyUsage(ctx context.Context, filter UsageFilter) (DailyUsageResult, error) {
	if reader.DeferRead(filter) {
		return DailyUsageResult{}, ErrUsageCacheWarming
	}
	result, err := reader.engine.GetDailyUsageUncached(reader.readContext(ctx), filter)
	return result, reader.deferred(filter, err)
}

func (reader *UsageCacheReader) GetHourlyUsage(ctx context.Context, filter UsageFilter) (HourlyUsageResult, error) {
	if reader.DeferRead(filter) {
		return HourlyUsageResult{}, ErrUsageCacheWarming
	}
	result, err := reader.engine.GetHourlyUsageUncached(reader.readContext(ctx), filter)
	return result, reader.deferred(filter, err)
}

func (reader *UsageCacheReader) GetTopSessionsByCost(ctx context.Context, filter UsageFilter, limit int) ([]TopSessionEntry, error) {
	if reader.DeferRead(filter) {
		return nil, ErrUsageCacheWarming
	}
	result, err := reader.engine.GetTopSessionsByCost(reader.readContext(ctx), filter, limit)
	return result, reader.deferred(filter, err)
}

func (reader *UsageCacheReader) GetUsageSessionCounts(ctx context.Context, filter UsageFilter) (UsageSessionCounts, error) {
	if reader.DeferRead(filter) {
		return UsageSessionCounts{}, ErrUsageCacheWarming
	}
	result, err := reader.engine.GetUsageSessionCounts(reader.readContext(ctx), filter)
	return result, reader.deferred(filter, err)
}

func (reader *UsageCacheReader) GetUsageMatchingSessionCount(ctx context.Context, filter UsageFilter) (int, error) {
	if reader.DeferRead(filter) {
		return 0, ErrUsageCacheWarming
	}
	result, err := reader.engine.GetUsageMatchingSessionCount(reader.readContext(ctx), filter)
	return result, reader.deferred(filter, err)
}

// DeferRead reports whether a read should skip the cache because a
// warm pass for its timezone is queued or running. The pass will replace
// what the read would have checked.
func (reader *UsageCacheReader) DeferRead(filter UsageFilter) bool {
	return reader.deferRead(filter, true)
}

func (reader *UsageCacheReader) deferRead(filter UsageFilter, requested bool) bool {
	if !reader.deferWork {
		return false
	}
	key := UsageTimezoneIdentityFor(filter.Location(), nil).Key
	id := reader.engine.usageSourceDatabaseID.Load()
	reader.warmMu.Lock()
	defer reader.warmMu.Unlock()
	queued := time.Now().Before(reader.warmRetryAt) || reader.warmPending[filter.Timezone] ||
		(reader.warmBusy && reader.warmRunning == filter.Timezone)
	unready := id == nil || *id != reader.readyID || !reader.readyZones[key]
	if queued || unready {
		reader.lastDeferred = time.Now()
		if requested {
			reader.warmRequested[filter.Timezone] = reader.lastDeferred
		}
	}
	if unready && !queued {
		reader.queueWarmLocked(filter.Timezone)
	}
	return queued || unready
}

// markUnavailable reports whether err says the source cannot support caching.
// It holds off probes for usageWarmRetryDelay and drops readiness, so every
// zone, including one that was ready, reads directly until the delay ends and
// the next request then queues a probe that restores readiness.
func (reader *UsageCacheReader) markUnavailable(err error) bool {
	if !errors.Is(err, ErrUsageSourceUnavailable) {
		return false
	}
	reader.warmMu.Lock()
	reader.warmRetryAt = time.Now().Add(reader.warmRetryDelay)
	reader.readyZones = nil
	reader.warmMu.Unlock()
	return true
}

// deferred queues a warm pass for a read that declined to build the cache.
func (reader *UsageCacheReader) deferred(filter UsageFilter, err error) error {
	if !reader.markUnavailable(err) && errors.Is(err, ErrUsageCacheWarming) {
		reader.warmMu.Lock()
		reader.warmRequested[filter.Timezone] = time.Now()
		reader.warmMu.Unlock()
		reader.queueWarm(filter.Timezone)
	}
	return err
}

// HoldWarm marks a direct read served after a deferred cache read. Warm
// passes wait until every hold is released, within a bounded time. Call the
// returned function when the direct read finishes.
func (reader *UsageCacheReader) HoldWarm() func() {
	reader.warmMu.Lock()
	reader.directReads++
	reader.warmMu.Unlock()
	return sync.OnceFunc(func() {
		reader.warmMu.Lock()
		reader.directReads--
		reader.lastDeferred = time.Now()
		reader.warmMu.Unlock()
	})
}

// waitForDirectReads lets the direct reads that deferred to this pass
// finish first. It polls because a deferred read takes its hold just after
// it returns; the grace period covers that gap.
func (reader *UsageCacheReader) waitForDirectReads() {
	deadline := time.Now().Add(usageWarmDirectReadWait)
	for time.Now().Before(deadline) {
		reader.warmMu.Lock()
		quiet := reader.directReads == 0 &&
			time.Since(reader.lastDeferred) >= usageWarmDeferGrace
		reader.warmMu.Unlock()
		if quiet {
			return
		}
		select {
		case <-reader.warmCtx.Done():
			return
		case <-time.After(usageWarmPollInterval):
		}
	}
}

func (reader *UsageCacheReader) queueWarm(timezone string) {
	reader.warmMu.Lock()
	defer reader.warmMu.Unlock()
	reader.queueWarmLocked(timezone)
}

// queueWarmLocked queues a pass for timezone. The caller holds warmMu.
func (reader *UsageCacheReader) queueWarmLocked(timezone string) {
	if reader.warmCtx.Err() != nil {
		return
	}
	reader.warmPending[timezone] = true
	reader.lastDeferred = time.Now()
	reader.startWarmLocked()
}

func (reader *UsageCacheReader) startWarmLocked() {
	select {
	case <-reader.warmIdle:
	default:
		return // The running worker drains the queue before it stops.
	}
	idle := make(chan struct{})
	reader.warmIdle = idle
	reader.warmFailed = make(chan struct{})
	go reader.runWarm(idle)
}

func (reader *UsageCacheReader) flushWarmRequests(parent context.Context) {
	reader.warmMu.Lock()
	requests := reader.warmRequested
	reader.warmRequested = make(map[string]time.Time)
	reader.warmMu.Unlock()
	if len(requests) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(parent, usageWarmWriteTimeout)
	defer cancel()
	id := reader.engine.usageSourceDatabaseID.Load()
	var cache *UsageCache
	var release func()
	var err error
	if id != nil {
		cache, release, err = reader.engine.UsageCache.AcquireGeneration(ctx, *id)
	} else {
		err = ErrUsageSourceUnavailable
	}
	if err == nil {
		defer release()
	}
	for timezone, stamp := range requests {
		writeErr := err
		if writeErr == nil && cache != nil {
			identity := UsageTimezoneIdentityFor((UsageFilter{Timezone: timezone}).Location(), nil)
			writeErr = insertUsageTimezone(ctx, cache.writeDB(), identity, stamp)
			if writeErr == nil {
				writeErr = cache.recordUsageTimezoneRequestAt(ctx, identity, stamp)
			}
		}
		if writeErr != nil {
			reader.warmMu.Lock()
			if reader.warmRequested[timezone].Before(stamp) {
				reader.warmRequested[timezone] = stamp
			}
			reader.warmMu.Unlock()
			if !errors.Is(writeErr, ErrUsageSourceUnavailable) {
				reader.Logger().Printf("recording usage timezone %q: %v", timezone, writeErr)
			}
		}
	}
}

func (reader *UsageCacheReader) markWarmFailure(err error) {
	if err == nil || reader.warmCtx.Err() != nil {
		return
	}
	reader.warmMu.Lock()
	defer reader.warmMu.Unlock()
	select {
	case <-reader.warmFailed:
	default:
		close(reader.warmFailed)
	}
}

// runWarm reads the whole history of each queued timezone. That read fills
// every changed session, rebuilds stale rollups, and records journal
// coverage for the zone, so later reads of any window refresh only the
// sessions changed since. One worker keeps the warm's memory to one pass.
func (reader *UsageCacheReader) runWarm(idle chan struct{}) {
	for {
		reader.warmMu.Lock()
		if reader.warmDiscover && reader.warmCtx.Err() == nil {
			reader.warmDiscover = false
			reader.warmMu.Unlock()
			if !reader.waitWarmRetry() {
				continue
			}
			ctx, cancel := context.WithTimeout(reader.warmCtx, usageWarmDiscoveryTimeout)
			err := reader.LoadReadiness(ctx)
			if err == nil {
				err = reader.warmUnready(ctx)
			}
			cancel()
			reader.markWarmFailure(err)
			if err != nil && !errors.Is(err, ErrUsageSourceUnavailable) && reader.warmCtx.Err() == nil {
				reader.Logger().Printf("discovering usage cache timezones: %v", err)
				reader.warmMu.Lock()
				reader.warmDiscover = true
				reader.warmMu.Unlock()
			}
			continue
		}
		var timezone string
		found := false
		for name := range reader.warmPending {
			timezone, found = name, true
			delete(reader.warmPending, name)
			break
		}
		if !found || reader.warmCtx.Err() != nil {
			reader.warmBusy = false
			close(idle)
			reader.warmMu.Unlock()
			return
		}
		reader.warmBusy, reader.warmRunning = true, timezone
		reader.warmMu.Unlock()
		reader.flushWarmRequests(reader.warmCtx)
		reader.waitForDirectReads()
		if reader.warmCtx.Err() != nil {
			continue
		}
		ctx := context.WithValue(reader.warmCtx, usageWarmCheckpointKey{}, reader.waitForDirectReads)
		_, err := reader.engine.GetDailyUsageUncached(ctx, UsageFilter{Timezone: timezone})
		if err == nil {
			err = reader.LoadReadiness(ctx)
		}
		reader.markWarmFailure(err)
		reader.flushWarmRequests(reader.warmCtx)
		if reader.markUnavailable(err) {
			continue
		}
		if err != nil && reader.warmCtx.Err() == nil {
			reader.Logger().Printf("warming usage cache for timezone %q: %v", timezone, err)
			// Keep failed work alive even when later requests hit a memoized
			// direct result and do not queue another warm pass.
			if reader.waitWarmRetry() {
				reader.warmMu.Lock()
				reader.warmPending[timezone] = true
				reader.warmMu.Unlock()
			}
		}
	}
}

func (reader *UsageCacheReader) waitWarmRetry() bool {
	timer := time.NewTimer(reader.warmRetryDelay)
	defer timer.Stop()
	select {
	case <-reader.warmCtx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (store *Usage) captureExternalUsage(ctx context.Context, filter UsageFilter, ids *[]string, after *int64) (usageQuerySnapshot, error) {
	databaseID, err := store.GetDatabaseID(ctx)
	if err != nil {
		return usageQuerySnapshot{}, err
	}
	cache, release, err := store.UsageCache.AcquireGeneration(ctx, databaseID)
	if err != nil {
		return usageQuerySnapshot{}, err
	}
	defer release()
	epoch, err := readUsageResetEpoch(ctx, cache.DB)
	if err != nil {
		return usageQuerySnapshot{}, err
	}
	snapshot, err := store.usageSource.CaptureUsage(ctx, UsageSourceRequest{Filter: filter, IDs: ids, AfterRevision: after})
	if err != nil {
		return snapshot, err
	}
	if snapshot.DatabaseID != databaseID {
		// Retirement waits for users of the old generation, including this one.
		release()
		store.usageSourceIdentityMu.Lock()
		defer store.usageSourceIdentityMu.Unlock()
		current := store.usageSourceDatabaseID.Load()
		if snapshot.DatabaseID != "" && current != nil && *current == databaseID {
			store.usageSourceDatabaseID.Store(&snapshot.DatabaseID)
			store.UsageCache.retireExceptAsync(snapshot.DatabaseID)
		}
		return snapshot, errUsageCacheSourceChanged
	}
	snapshot.resetEpoch = epoch
	snapshot.exactAccountRevision = true
	snapshot.location = filter.Location()
	snapshot.Intervals = usageQueryIntervals(filter)
	snapshot.PricingDigest, err = export.EffectivePricingDigest(snapshot.PricingRows)
	snapshot.PricingIdentity = UsagePricingIdentityWithDigest(snapshot.PricingDigest)
	for i := range snapshot.Versions {
		snapshot.Versions[i].CapturePricingDigest = snapshot.PricingDigest
	}
	return snapshot, err
}

func (store *Usage) usageProjectIdentityMap(ctx context.Context, labels []string) (map[string]export.ProjectMapEntry, error) {
	if store.usageSource != nil {
		return store.usageSource.BuildProjectIdentityMap(ctx, labels)
	}
	return store.BuildProjectIdentityMap(ctx, labels)
}

func (store *Usage) usageTopSessionMetadata(ctx context.Context, ids []string) (map[string]topSessionMetadata, error) {
	if store.usageSource == nil {
		return store.loadTopSessionMetadata(ctx, ids)
	}
	names, err := store.usageSource.UsageSessionNames(ctx, ids)
	result := make(map[string]topSessionMetadata, len(names))
	for id, name := range names {
		result[id] = topSessionMetadata{displayName: name[0], sessionName: name[1]}
	}
	return result, err
}

// A nil ranking value uses billed output; PostgreSQL can supply its SQL value.
func usageSnapshotRankingOutput(fact usagefacts.Fact) int64 {
	if fact.RankingOutputTokens != nil {
		return *fact.RankingOutputTokens
	}
	return fact.OutputTokens
}

func (c *UsageFillCoordinator) extractExternalSessions(ctx context.Context, versions []usageSourceVersion, expected map[string]usageFillInstallExpectation) (_ *usageFactSpool, _ map[string]usageSourceVersion, err error) {
	spool, err := newUsageFactSpool(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, spool.Close())
		}
	}()
	tx, err := spool.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	writer := usageFactSpoolWriter{ctx: ctx, tx: tx}
	counts := make(map[string][3]int, len(versions))
	snapshot, err := c.Archive.usageSource.StreamUsage(ctx, usageSourceVersionIDs(versions), func(id string, fact usagefacts.Fact) error {
		count := counts[id]
		kind, base := 0, 0
		if fact.Source != "message" {
			kind, base = 2, usageEventFactBase
		} else if !fact.TokenEligible {
			kind, base = 1, usageActivityFactBase
		}
		if err := writer.Add(id, base+count[kind], fact); err != nil {
			return err
		}
		count[kind]++
		counts[id] = count
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	capturedPricing, err := export.EffectivePricingDigest(snapshot.PricingRows)
	if err != nil {
		return nil, nil, err
	}
	capturedVersions := make(map[string]usageSourceVersion, len(snapshot.Versions))
	for _, version := range snapshot.Versions {
		capturedVersions[version.SessionID] = version
	}
	for _, version := range versions {
		if version.CapturePricingDigest != "" && version.CapturePricingDigest != capturedPricing {
			return nil, nil, errUsageCacheSourceChanged
		}
		captured := capturedVersions[version.SessionID]
		captured.SessionID = version.SessionID
		if !version.Equal(captured) {
			return nil, nil, errUsageCacheSourceChanged
		}
	}
	if snapshot.DatabaseID != c.cache.databaseID {
		return nil, nil, errUsageCacheSourceChanged
	}
	extracted := make(map[string]usageSourceVersion, len(snapshot.Versions))
	for _, version := range snapshot.Versions {
		extracted[version.SessionID] = version
		count := counts[version.SessionID]
		var revision any
		if expectation := expected[version.SessionID]; expectation.Exists {
			revision = expectation.InstallRevision
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(session_id, install_revision, message_count, activity_count, event_count) VALUES (?, ?, ?, ?, ?)`, version.SessionID, revision, count[0], count[1], count[2]); err != nil {
			return nil, nil, err
		}
	}
	if err := writer.Flush(); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	spool.changeRevision = snapshot.ChangeRevision
	return spool, extracted, nil
}

// Account sources can update or delete existing IDs. Replace their facts and
// invalidate both removed and arriving identities in the same transaction.
func (c *UsageFillCoordinator) replaceExternalAccounts(ctx context.Context, target int64) error {
	epoch, err := readUsageResetEpoch(ctx, c.cache.DB)
	if err != nil {
		return err
	}
	spool, err := newUsageFactSpool(ctx)
	if err != nil {
		return err
	}
	defer spool.Close()
	if _, err := spool.db.ExecContext(ctx, `CREATE TABLE accounts(source_id INTEGER PRIMARY KEY, agent TEXT, timestamp_ms INTEGER, raw_timestamp TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_creation_tokens INTEGER, cache_read_tokens INTEGER, charged_microdollars INTEGER, is_headless INTEGER, dedup_key TEXT)`); err != nil {
		return err
	}
	spoolTx, err := spool.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = spoolTx.Rollback() }()
	insert, err := spoolTx.PrepareContext(ctx, `INSERT INTO accounts VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`) //nolint:kennlint // sqlclosecheck: the stream callback borrows this statement; it is closed below.
	if err != nil {
		return err
	}
	defer insert.Close()
	databaseID, revision, err := c.Archive.usageSource.StreamUsageAccounts(ctx, func(account UsageSourceAccount) error {
		millis, _, _ := usagefacts.ParseTimestamp(account.Timestamp)
		_, err := insert.ExecContext(ctx, account.ID, account.Agent, millis, account.Timestamp, account.Model, max(account.InputTokens, 0), max(account.OutputTokens, 0), max(account.CacheWriteTokens, 0), max(account.CacheReadTokens, 0), account.ChargedMicrodollars, BoolInt(account.Headless), account.DedupKey)
		return err
	})
	err = errors.Join(err, insert.Close())
	if err != nil {
		return err
	}
	if databaseID != c.cache.databaseID || revision != target {
		return errUsageCacheSourceChanged
	}
	if err := spoolTx.Commit(); err != nil {
		return err
	}
	tx, err := c.cache.writeDB().Conn(ctx)
	if err != nil {
		return err
	}
	defer tx.Close()
	if _, err := tx.ExecContext(ctx, `ATTACH DATABASE ? AS usage_account_spool`, spool.path); err != nil {
		return err
	}
	defer func() { _, _ = tx.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE usage_account_spool`) }()
	if _, err := tx.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer func() { _, _ = tx.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`) }()
	if err := verifyUsageResetEpoch(ctx, tx, epoch); err != nil {
		return err
	}
	var current string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM usage_cache_metadata WHERE key=?`, usageCacheMetadataCursorHighWaterMark).Scan(&current); err != nil {
		return err
	}
	currentRevision, err := strconv.ParseInt(current, 10, 64)
	if err != nil {
		return err
	}
	if currentRevision >= target {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS usage_changed_identities(kind INTEGER NOT NULL, first TEXT NOT NULL, second TEXT NOT NULL, PRIMARY KEY(kind, first, second)) WITHOUT ROWID;
DELETE FROM usage_changed_identities;
INSERT OR IGNORE INTO usage_changed_identities SELECT 2, dedup_key, '' FROM cursor_usage_facts WHERE dedup_key <> '';
INSERT OR IGNORE INTO usage_changed_identities SELECT 2, dedup_key, '' FROM usage_account_spool.accounts WHERE dedup_key <> ''`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM usage_rollup_installs WHERE session_id=?`, usageRollupCursorSessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cursor_usage_facts`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO cursor_usage_facts SELECT * FROM usage_account_spool.accounts`); err != nil {
		return err
	}
	if _, err := invalidatePreparedUsageDedupSharers(ctx, tx, nil); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE usage_cache_metadata SET value=? WHERE key=?`, strconv.FormatInt(target, 10), usageCacheMetadataCursorHighWaterMark); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `COMMIT`)
	return err
}

func (store *Usage) captureExternalJournaledUsageWindow(ctx context.Context, filter UsageFilter, cursor bool, databaseID string, zone usageZoneCoverage, lost, window []string) (usageQuerySnapshot, usageQuerySnapshot, []string, bool, error) {
	requested := slices.Concat(window, lost)
	snapshot, err := store.captureExternalUsage(ctx, filter, &requested, &zone.revision.Int64)
	if err != nil {
		return snapshot, usageQuerySnapshot{}, nil, false, err
	}
	if snapshot.DatabaseID != databaseID {
		return snapshot, usageQuerySnapshot{}, nil, false, errUsageCacheSourceChanged
	}
	if snapshot.resetEpoch != zone.resetEpoch {
		return snapshot, usageQuerySnapshot{}, nil, false, errUsageCacheSourceChanged
	}
	if zone.revision.Int64 > snapshot.ChangeRevision || zone.mutationRevision > snapshot.ChangeRevision {
		return usageQuerySnapshot{}, usageQuerySnapshot{}, nil, false, errUsageCacheRevisionRewound
	}
	if snapshot.PricingIdentity != zone.pricing {
		return usageQuerySnapshot{}, usageQuerySnapshot{}, nil, false, nil
	}
	if !cursor {
		snapshot.CursorHighWater = 0
	}
	refreshIDs := slices.Concat(snapshot.ChangeIDs, lost)
	slices.Sort(refreshIDs)
	refreshIDs = slices.Compact(refreshIDs)
	refresh := snapshot
	refresh.Sessions, refresh.Versions = nil, nil
	for i, session := range snapshot.Sessions {
		if _, ok := slices.BinarySearch(refreshIDs, session.ID); ok {
			refresh.Sessions = append(refresh.Sessions, session)
			refresh.Versions = append(refresh.Versions, snapshot.Versions[i])
		}
	}
	return snapshot, refresh, refreshIDs, true, nil
}

// A complete source capture permits removal of stale deleted owners before
// its first global coverage claim. Bounded windows retain their own proof.
func (cache *UsageCache) sweepAbsentUsageOwners(ctx context.Context, snapshot usageQuerySnapshot) error {
	rows, err := cache.DB.QueryContext(ctx, `SELECT session_id FROM usage_cached_sessions`)
	if err != nil {
		return err
	}
	active := make(map[string]bool, len(snapshot.Sessions))
	for _, session := range snapshot.Sessions {
		active[session.ID] = true
	}
	var deleted []string
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		if !active[id] {
			deleted = append(deleted, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return cache.Fill.deleteNotificationSessions(deleted, snapshot.ChangeRevision, snapshot.resetEpoch)
}

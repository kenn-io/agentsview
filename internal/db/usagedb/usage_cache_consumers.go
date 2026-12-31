package usagedb

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

// usageRollupSlowRequestThreshold gates the privacy-safe phase-timing log so
// warm reads stay silent and slow requests explain where the time went.
const usageRollupSlowRequestThreshold = 2 * time.Second

type usageRollupRequestTimings struct {
	capture, sweep, fill, read time.Duration
	rollup                     usageRollupMetrics
	candidates                 int
}

func (timings usageRollupRequestTimings) logIfSlow(started time.Time) {
	total := time.Since(started)
	if total < usageRollupSlowRequestThreshold {
		return
	}
	round := func(value time.Duration) time.Duration {
		return value.Round(time.Millisecond)
	}
	log.Printf("usage rollup read took %s: capture %s, deletion sweep %s, "+
		"fact fill %s, rollup build %s, rollup install %s, cache read %s "+
		"(%d candidate sessions; built %d daily rows, %d exception rows in %d groups)",
		round(total), round(timings.capture), round(timings.sweep),
		round(timings.fill), round(timings.rollup.BuildDuration),
		round(timings.rollup.InstallDuration), round(timings.read),
		timings.candidates, timings.rollup.DailyRows,
		timings.rollup.ExceptionRows, timings.rollup.ExceptionGroups)
}

// ErrUsageCacheWarming reports that a read declined to fill or rebuild much
// of the cache. Its caller serves a direct read while a background pass
// prepares the cache.
var ErrUsageCacheWarming = errors.New("usage cache is not ready for this report")

// usageDeferredRefreshLimit bounds the changed sessions a deferring read
// refreshes itself for activity and short usage windows.
const usageDeferredRefreshLimit = 64

const usageLongRefreshLimit = 2 * UsageFillShardMinSessions

// Long reports can spend more time scanning history than refreshing a
// small fraction of it. Check the volume of these sessions before filling.
func usageJournalRefreshLimit(filter UsageFilter) int {
	if filter.From == "" {
		return usageLongRefreshLimit
	}
	from, err := time.Parse(time.DateOnly, filter.From)
	if err != nil {
		return usageDeferredRefreshLimit
	}
	to, err := time.Parse(time.DateOnly, filter.To)
	if err != nil || to.AddDate(0, 0, 1).Before(from.AddDate(1, 0, 0)) {
		return usageDeferredRefreshLimit
	}
	return usageLongRefreshLimit
}

type usageWorkDeferredKey struct{}

// withUsageWorkDeferred marks a read that must not fill or rebuild much of
// the cache. Such a read returns ErrUsageCacheWarming instead.
func withUsageWorkDeferred(ctx context.Context) context.Context {
	return context.WithValue(ctx, usageWorkDeferredKey{}, true)
}

func usageWorkDeferred(ctx context.Context) bool {
	deferred, _ := ctx.Value(usageWorkDeferredKey{}).(bool)
	return deferred
}

type UsagePreparedWindow struct {
	claimDatabaseID      string
	claimZone            *usageZoneCoverage
	Snapshot             usageQuerySnapshot
	Installs             map[string]usageRollupInstall
	journaled            bool
	allowForwardInstalls bool
	kind                 usageQueryKind
	installSeq           int64
	timings              usageRollupRequestTimings
}

// usageWindowObserver provides deterministic synchronization for tests.
type usageWindowObserver struct {
	beforePrepare func(context.Context)
	afterRead     func(journaled bool)
}

// SetUsageWindowPrepareForTest observes preparations. Call before starting reads.
func (store *Usage) SetUsageWindowPrepareForTest(beforePrepare func(context.Context)) {
	store.UsageCache.usageWindowObserver.beforePrepare = beforePrepare
}

type (
	usageWindowMemoKey    struct{}
	usageWindowVersionKey struct{}
)

type usageWindowMemo struct {
	mu      sync.Mutex
	windows map[string]func() (UsagePreparedWindow, error)
}

// WithUsageWindowMemo reuses prepared windows across reads in one request.
func WithUsageWindowMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, usageWindowMemoKey{}, &usageWindowMemo{
		windows: make(map[string]func() (UsagePreparedWindow, error)),
	})
}

func (memo *usageWindowMemo) drop(key string) {
	if memo == nil {
		return
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	delete(memo.windows, key)
}

func usageWindowKey(filter UsageFilter, kind usageQueryKind, cursor bool) string {
	where, args := filter.appendUsageSessionFilterClauses("1=1", nil)
	return fmt.Sprintf("%d|%q|%q|%q|%t|%t|%q|%#v", kind, filter.From, filter.To, filter.Timezone, cursor, filter.Partial, where, args)
}

func (store *Usage) sharedUsageWindow(ctx context.Context, key string, filter UsageFilter, kind usageQueryKind, cursor bool) (UsagePreparedWindow, error) {
	memo, _ := ctx.Value(usageWindowMemoKey{}).(*usageWindowMemo)
	if memo == nil {
		return store.prepareUsageWindow(ctx, filter, kind, cursor, true, filter.Progress)
	}
	memo.mu.Lock()
	prepare, ok := memo.windows[key]
	if !ok {
		prepare = sync.OnceValues(func() (UsagePreparedWindow, error) {
			prepared, err := store.prepareUsageWindow(ctx, filter, kind, cursor, true, filter.Progress)
			if err != nil {
				memo.drop(key)
			}
			return prepared, err
		})
		memo.windows[key] = prepare
	}
	memo.mu.Unlock()
	prepared, err := prepare()
	if ok {
		// Only the call that owns preparation reports its phase timings.
		prepared.timings = usageRollupRequestTimings{candidates: prepared.timings.candidates}
	}
	return prepared, err
}

func (store *Usage) prepareUsageWindow(ctx context.Context, filter UsageFilter, kind usageQueryKind, cursor, journal bool, report func(string)) (UsagePreparedWindow, error) {
	if store.UsageCache.usageWindowObserver.beforePrepare != nil {
		store.UsageCache.usageWindowObserver.beforePrepare(ctx)
	}
	if report == nil {
		report = func(string) {}
	}
	started := time.Now()
	report("Reading archived sessions for this report")
	filter.Progress = nil
	var prepared UsagePreparedWindow
	var err error
	if journal && kind != usageQueryKindActivity {
		var ok bool
		prepared, ok, err = store.prepareJournaledUsageWindow(ctx, filter, kind, cursor, report)
		if ok || err != nil {
			return prepared, err
		}
	}
	if usageWorkDeferred(ctx) && kind != usageQueryKindActivity {
		// Without current journal coverage, this read would check, fill,
		// and build every session in its window.
		return UsagePreparedWindow{}, ErrUsageCacheWarming
	}
	full := store.usageSource != nil && filter.From == "" && filter.To == ""
	var observedID string
	var latestClaim, accounts, observedEpoch int64
	if full {
		observedID, err = store.GetDatabaseID(ctx)
		if err != nil {
			return UsagePreparedWindow{}, err
		}
		cache, release, err := store.UsageCache.AcquireGeneration(ctx, observedID)
		if err != nil {
			return UsagePreparedWindow{}, err
		}
		err = cache.DB.QueryRowContext(ctx, `SELECT MAX(COALESCE((SELECT MAX(change_revision) FROM usage_rollup_timezones), 0), CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER)), CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER), CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER)`, UsageCacheMetadataSourceMutation, usageCacheMetadataCursorHighWaterMark, usageCacheMetadataResetEpoch).Scan(&latestClaim, &accounts, &observedEpoch)
		release()
		if err != nil {
			return UsagePreparedWindow{}, err
		}
	}
	snapshot := prepared.Snapshot
	if snapshot.DatabaseID == "" || full {
		snapshot, err = store.CaptureUsageQuery(ctx, filter, kind)
		if err != nil {
			return UsagePreparedWindow{}, err
		}
	}
	timings := usageRollupRequestTimings{capture: time.Since(started), candidates: len(snapshot.Versions)}
	report("Checking the usage cache for this report")
	cache, release, err := store.UsageCache.AcquireGeneration(ctx, snapshot.DatabaseID)
	if err != nil {
		return UsagePreparedWindow{}, err
	}
	defer release()
	if full && snapshot.exactAccountRevision {
		if snapshot.DatabaseID != observedID || snapshot.resetEpoch != observedEpoch {
			return UsagePreparedWindow{}, errUsageCacheSourceChanged
		}
		if latestClaim > snapshot.ChangeRevision || accounts > snapshot.CursorHighWater {
			if err := cache.resetRewoundUsage(ctx, snapshot.resetEpoch); err != nil {
				return UsagePreparedWindow{}, err
			}
			return UsagePreparedWindow{}, errUsageCacheSourceChanged
		}
	}
	if !cursor {
		snapshot.CursorHighWater = 0
	}
	sweepStarted := time.Now()
	if err := cache.sweepDeletionJournal(ctx, store); err != nil {
		return UsagePreparedWindow{}, err
	}
	if usageWorkDeferred(ctx) {
		ready, err := cache.usageActivityWindowReady(ctx, filter, snapshot)
		if err != nil {
			return UsagePreparedWindow{}, err
		}
		if !ready {
			return UsagePreparedWindow{}, ErrUsageCacheWarming
		}
	}
	if full {
		if err := cache.sweepAbsentUsageOwners(ctx, snapshot); err != nil {
			return UsagePreparedWindow{}, err
		}
	}
	timings.sweep = time.Since(sweepStarted)
	installs, measured, err := cache.fillAndRollupUsageWindow(ctx, &snapshot, &snapshot, UsageFillShardMinSessions, report)
	if err != nil {
		return UsagePreparedWindow{}, err
	}
	timings.fill, timings.rollup = measured.fill, measured.rollup
	result := UsagePreparedWindow{Snapshot: snapshot, Installs: installs, timings: timings}
	if full && snapshot.DatabaseID == prepared.claimDatabaseID {
		result.claimZone = prepared.claimZone
	}
	return result, nil
}

// usageActivityWindowReady reports whether an activity read can bring its
// window up to date with a small fill. The zone must hold journal coverage
// at the snapshot's pricing, and few sessions may need new facts or rollups.
func (cache *UsageCache) usageActivityWindowReady(
	ctx context.Context, filter UsageFilter, snapshot usageQuerySnapshot,
) (bool, error) {
	zone, err := readUsageZoneCoverage(ctx, cache.DB,
		UsageTimezoneIdentityFor(filter.Location(), nil).Key)
	if err != nil {
		return false, err
	}
	if !zone.revision.Valid || zone.foreignPricing || zone.pricing != snapshot.PricingIdentity {
		return false, nil
	}
	lost, err := usageSessionsWithoutRollup(ctx, cache.DB, zone.id, usageDeferredRefreshLimit+1)
	if err != nil {
		return false, err
	}
	ids := usageSourceVersionIDs(snapshot.Versions)
	cached, err := readUsageCachedSessions(ctx, cache.DB, ids)
	if err != nil {
		return false, err
	}
	pending := len(lost)
	for _, version := range snapshot.Versions {
		if current, ok := cached[version.SessionID]; !ok || !current.source.Equal(version) {
			pending++
		}
	}
	return pending <= usageDeferredRefreshLimit, nil
}

// A changed account generation rebuilds every account row, so a
// deferring read leaves it to the warm pass.
func (cache *UsageCache) usageAccountRefreshReady(ctx context.Context, zoneID, cursorHighWater int64) (bool, error) {
	if cursorHighWater == 0 {
		return true, nil
	}
	var stored int64
	if err := cache.DB.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER)
		FROM usage_cache_metadata WHERE key = ?`,
		usageCacheMetadataCursorHighWaterMark).Scan(&stored); err != nil {
		return false, err
	}
	if stored != cursorHighWater {
		return false, nil
	}
	installed, found, err := readInstalledUsageCursor(ctx, cache.DB, zoneID)
	return found && installed >= cursorHighWater, err
}

func (cache *UsageCache) fillAndRollupUsageWindow(ctx context.Context, snapshot, window *usageQuerySnapshot, batchSize int, report func(string)) (map[string]usageRollupInstall, usageRollupRequestTimings, error) {
	timings := usageRollupRequestTimings{candidates: len(snapshot.Versions)}
	fillStarted := time.Now()
	report(fmt.Sprintf("Preparing usage data for %d sessions in this report", timings.candidates))
	var fills map[string]usageFillResult
	var err error
	checkpoint, warming := ctx.Value(usageWarmCheckpointKey{}).(func())
	if cache.Fill.Archive.usageSource != nil && len(snapshot.Versions) > batchSize {
		// Install each batch before extracting the next so an interrupted warm
		// pass can reuse both its facts and daily totals.
		fills = make(map[string]usageFillResult, len(snapshot.Versions))
		sessions := make(map[string]UsageQuerySession, len(snapshot.Sessions))
		for _, session := range snapshot.Sessions {
			sessions[session.ID] = session
		}
		resolver := export.NewPricingResolverWithDigest(snapshot.PricingRows, snapshot.PricingDigest)
		for start := 0; start < len(snapshot.Versions); start += batchSize {
			if warming && start > 0 {
				checkpoint()
				if err := ctx.Err(); err != nil {
					return nil, timings, err
				}
			}
			end := min(start+batchSize, len(snapshot.Versions))
			batch := *snapshot
			batch.Versions = slices.Clone(snapshot.Versions[start:end])
			batch.Sessions = make([]UsageQuerySession, 0, len(batch.Versions))
			for _, version := range batch.Versions {
				if session, ok := sessions[version.SessionID]; ok {
					batch.Sessions = append(batch.Sessions, session)
				}
			}
			if start > 0 || warming {
				batch.CursorHighWater = 0
			}
			batchFills, fillErr := cache.Fill.Ensure(ctx, batch.Versions, batch.CursorHighWater)
			if fillErr != nil {
				return nil, timings, fillErr
			}
			maps.Copy(fills, batchFills)
			batch.DropDeleted(batchFills)
			_, metrics, rollupErr := cache.Rollup.Ensure(ctx, batch, batchFills, resolver)
			timings.rollup = timings.rollup.plus(metrics)
			if rollupErr != nil {
				return nil, timings, rollupErr
			}
			if warming && start == 0 {
				// Account imports can be large; wait for direct readers before
				// loading them or continuing with the rest of the history.
				checkpoint()
				if err := ctx.Err(); err != nil {
					return nil, timings, err
				}
				if snapshot.CursorHighWater > 0 {
					if err := cache.Fill.ensureCursor(ctx, snapshot.CursorHighWater); err != nil {
						return nil, timings, err
					}
				}
			}
		}
	} else {
		if warming {
			checkpoint()
		}
		fills, err = cache.FillUsageWindow(ctx, snapshot, batchSize)
	}
	if err != nil {
		return nil, timings, err
	}
	timings.fill = time.Since(fillStarted)
	// A journal refresh builds only changed sessions, but deletions also
	// remove those sessions from the report's complete window.
	if window != snapshot {
		window.DropDeleted(maps.Clone(fills))
	}
	snapshot.DropDeleted(fills)
	if warming {
		checkpoint()
		if err := ctx.Err(); err != nil {
			return nil, timings, err
		}
	}
	resolver := export.NewPricingResolverWithDigest(snapshot.PricingRows, snapshot.PricingDigest)
	report(fmt.Sprintf("Calculating daily totals for %d sessions in this report", timings.candidates))
	// Later batches can invalidate earlier totals through shared dedup keys.
	installs, metrics, err := cache.Rollup.Ensure(ctx, *snapshot, fills, resolver)
	if err != nil {
		return nil, timings, err
	}
	timings.rollup = timings.rollup.plus(metrics)
	return installs, timings, nil
}

// FillUsageWindow brings the facts of every snapshot session up to date,
// splitting large windows across the bulk-read slots.
func (cache *UsageCache) FillUsageWindow(ctx context.Context, snapshot *usageQuerySnapshot, batchSize int) (map[string]usageFillResult, error) {
	shards := max(1, min(db.BulkReadSlots, len(snapshot.Versions)/batchSize))
	remote := cache.Fill.Archive.usageSource != nil
	if remote {
		shards = 1
	}
	var fills map[string]usageFillResult
	var err error
	if shards == 1 && (!remote || len(snapshot.Versions) <= batchSize) {
		fills, err = cache.Fill.Ensure(ctx, snapshot.Versions, snapshot.CursorHighWater)
	} else {
		fills = make(map[string]usageFillResult, len(snapshot.Versions))
		var wait sync.WaitGroup
		var mu sync.Mutex
		// Units smaller than a shard let one worker install its facts while
		// the others extract theirs.
		units := slices.Collect(slices.Chunk(snapshot.Versions, batchSize))
		var next atomic.Int64
		for range shards {
			wait.Go(func() {
				for unit := next.Add(1) - 1; unit < int64(len(units)); unit = next.Add(1) - 1 {
					results, fillErr := cache.Fill.Ensure(ctx, units[unit], 0)
					mu.Lock()
					maps.Copy(fills, results)
					err = errors.Join(err, fillErr)
					mu.Unlock()
					if fillErr != nil {
						return
					}
				}
			})
		}
		wait.Wait()
		if err == nil && snapshot.CursorHighWater > 0 {
			err = cache.Fill.ensureCursor(ctx, snapshot.CursorHighWater)
		}
	}
	return fills, err
}

func (store *Usage) runUsageCacheWindow(
	ctx context.Context, filter UsageFilter, kind usageQueryKind,
	includeCursor bool, progressLabel string,
	read func(cache *UsageCache, prepared UsagePreparedWindow, resolver *export.PricingResolver) (usageQuerySnapshot, bool, error),
) (usageQuerySnapshot, *export.PricingResolver, error) {
	defer store.HoldUsageRollup()()
	// Retirement and cache-side install invalidation require a fresh capture.
	var lastErr error
	memo, _ := ctx.Value(usageWindowMemoKey{}).(*usageWindowMemo)
	cursor := includeCursor && usageCursorIncluded(filter)
	var key string
	if memo != nil {
		key = usageWindowKey(filter, kind, cursor)
		// A retained result must use a window prepared for its own version.
		if version, ok := ctx.Value(usageWindowVersionKey{}).(string); ok {
			key += "|" + version
		}
	}
	// Totals readers retry on the fast journaled path before falling back to
	// full-window preparation. Attempts 1-2 enforce strict install equality;
	// later retries accept strictly forward same-pricing installs inside the
	// read's pinned SQLite snapshot so continuous live sync cannot livelock
	// a report into an internal error.
	for attempt := 1; attempt <= usageFillMaxAttempts+1; attempt++ {
		if attempt > 1 {
			memo.drop(key)
		}
		started := time.Now()
		var prepared UsagePreparedWindow
		var err error
		if attempt == 1 {
			prepared, err = store.sharedUsageWindow(ctx, key, filter, kind, cursor)
		} else {
			useJournal := attempt <= 3 && kind.readsJournaledTotals()
			prepared, err = store.prepareUsageWindow(ctx, filter, kind, cursor, useJournal, filter.Progress)
		}
		if err != nil {
			if errors.Is(err, errUsageCacheSourceChanged) {
				lastErr = err
				continue
			}
			return usageQuerySnapshot{}, nil, err
		}
		if attempt >= 3 {
			prepared.allowForwardInstalls = true
		}
		snapshot := prepared.Snapshot
		resolver := export.NewPricingResolverWithDigest(snapshot.PricingRows, snapshot.PricingDigest)
		cache, release, err := store.UsageCache.AcquireGeneration(ctx, snapshot.DatabaseID)
		if err != nil {
			if errors.Is(err, errUsageCacheSourceChanged) {
				lastErr = err
				continue
			}
			return usageQuerySnapshot{}, nil, err
		}
		readStarted := time.Now()
		if progressLabel != "" && filter.Progress != nil {
			filter.Progress(progressLabel)
		}
		updated, usedForward, queryErr := read(cache, prepared, resolver)
		timings := prepared.timings
		timings.read = time.Since(readStarted)
		if queryErr == nil {
			if prepared.claimZone != nil && !usedForward {
				queryErr = cache.claimUsageZone(ctx, UsageTimezoneIdentityFor(filter.Location(), nil), *prepared.claimZone, updated.ChangeRevision, updated.PricingIdentity, prepared.Installs)
				if queryErr != nil {
					release()
					return usageQuerySnapshot{}, nil, queryErr
				}
			}
			if ctx.Value(usageWarmCheckpointKey{}) == nil {
				cache.recordUsageTimezoneRequest(ctx, UsageTimezoneIdentityFor(updated.location, updated.Intervals))
			}
			release()
			timings.logIfSlow(started)
			if observe := store.UsageCache.usageWindowObserver.afterRead; observe != nil {
				observe(prepared.journaled)
			}
			return updated, resolver, nil
		}
		release()
		if !usageCacheReadShouldRecapture(queryErr) {
			return usageQuerySnapshot{}, nil, queryErr
		}
		lastErr = queryErr
	}
	return usageQuerySnapshot{}, nil, lastErr
}

func (store *Usage) queryUsageRollups(
	ctx context.Context, filter UsageFilter, kind usageQueryKind,
	includeCursor bool, topSessionsLimit int,
) (usageQuerySnapshot, usageFactsResult, *export.PricingResolver, error) {
	var facts usageFactsResult
	snapshot, resolver, err := store.runUsageCacheWindow(
		ctx, filter, kind, includeCursor, "Reading cached daily totals",
		func(cache *UsageCache, prepared UsagePreparedWindow, resolver *export.PricingResolver) (usageQuerySnapshot, bool, error) {
			if kind == usageQueryKindActivity {
				matching, usedForward, err := cache.usageRollupActivityQuery(ctx, prepared, filter, resolver)
				facts = usageFactsResult{MatchingSessions: matching}
				return prepared.Snapshot, usedForward, err
			}
			var usedForward bool
			var err error
			var updated usageQuerySnapshot
			updated, facts, usedForward, err = cache.usageRollupQueryWithSnapshot(ctx, prepared, filter, resolver, topSessionsLimit)
			return updated, usedForward, err
		},
	)
	if err != nil {
		return usageQuerySnapshot{}, usageFactsResult{}, nil, err
	}
	return snapshot, facts, resolver, nil
}

// GetTopSessionsByCost returns filtered sessions ranked by cost or tokens.
func (store *Usage) GetTopSessionsByCost(
	ctx context.Context, filter UsageFilter, limit int,
) ([]TopSessionEntry, error) {
	kind := UsageQueryKindToken
	if filter.ActiveSince == "" && filter.Termination == "" {
		kind = usageQueryKindTopSessions
	}
	snapshot, facts, _, err := store.queryUsageRollups(
		ctx, filter, kind, false, limit)
	if err != nil {
		return nil, err
	}
	if facts.TopSessions != nil {
		return store.finishUsageTopSessions(ctx, facts)
	}
	result, err := foldUsageTopSessions(snapshot.Sessions, facts.Groups, filter)
	if err != nil {
		return nil, err
	}
	if filter.TopSessionsByGroup {
		// A group takes the agent of its first entry. The fold returns map order,
		// so rank members here to match the agent that SQL ranking picks.
		sortTopSessions(result, filter.TopSessionsSort, filter.TopSessionsTokenTypes)
		return GroupTopSessions(result, limit, filter.TopSessionsSort, filter.TopSessionsTokenTypes)
	}
	return SortAndLimitTopSessions(result, limit, filter.TopSessionsSort, filter.TopSessionsTokenTypes), nil
}

func foldUsageTopSessions(sessions []UsageQuerySession, groups []usageFactsGroup, filter UsageFilter) ([]TopSessionEntry, error) {
	var err error
	type totals struct {
		unpriced                             bool
		input, output, cacheWrite, cacheRead int
		cost                                 money.Money
		authoritative                        *money.Money
	}
	bySession := make(map[string]*totals)
	for _, group := range groups {
		if group.SessionID == "" {
			continue
		}
		current := bySession[group.SessionID]
		if current == nil {
			current = &totals{}
			bySession[group.SessionID] = current
		}
		current.unpriced = current.unpriced || (!group.RateOK && (group.ComputedRequestCount > 0 || group.ComputedAggregateCount > 0) && group.hasTokens())
		current.input += int(group.InputTokens)
		current.output += int(group.OutputTokens)
		current.cacheWrite += int(group.CacheCreationTokens)
		current.cacheRead += int(group.CacheReadTokens)
		current.cost, err = money.Add(current.cost,
			money.Money{Microdollars: group.CostMicrodollars})
		if err != nil {
			return nil, fmt.Errorf("summing top-session cost: %w", err)
		}
		if !filter.HasModelFilter() &&
			group.AuthoritativeCostMicrodollars != nil {
			value := money.Money{Microdollars: *group.AuthoritativeCostMicrodollars}
			current.authoritative = &value
		}
	}
	metadata := make(map[string]UsageQuerySession, len(sessions))
	for _, session := range sessions {
		metadata[session.ID] = session
	}
	result := make([]TopSessionEntry, 0, len(bySession))
	for sessionID, value := range bySession {
		cost := value.cost
		if value.authoritative != nil {
			cost = *value.authoritative
		}
		entry := TopSessionEntry{
			Unpriced:  value.unpriced && value.authoritative == nil,
			SessionID: sessionID, DisplayName: sessionID,
			InputTokens: value.input, OutputTokens: value.output,
			CacheCreationTokens: value.cacheWrite,
			CacheReadTokens:     value.cacheRead,
			TotalTokens:         value.input + value.output + value.cacheWrite + value.cacheRead,
			Cost:                cost,
		}
		if session, ok := metadata[sessionID]; ok {
			entry.DisplayName = session.DisplayName
			entry.Agent = session.Agent
			entry.Project = session.Project
			entry.StartedAt = session.StartedAt
			entry.Machine = session.Machine
			entry.GroupKey = session.GroupKey
			entry.SessionName = session.SessionName
		}
		result = append(result, entry)
	}
	return result, nil
}

// GetUsageSessionCounts returns distinct billed survivor owners by metadata.
func (store *Usage) GetUsageSessionCounts(
	ctx context.Context, filter UsageFilter,
) (UsageSessionCounts, error) {
	_, facts, _, err := store.queryUsageRollups(
		ctx, filter, UsageQueryKindToken, false, 0)
	if err != nil {
		return UsageSessionCounts{}, err
	}
	return NewUsageSessionCounts(facts.MatchingSessions), nil
}

func usageSessionCounts(facts usageFactsResult) UsageSessionCounts {
	counts := NewUsageSessionCounts(facts.MatchingSessions)
	counts.Total += facts.SessionCounts.Total
	for key, count := range facts.SessionCounts.ByProject {
		counts.ByProject[key] += count
	}
	for key, count := range facts.SessionCounts.ByAgent {
		counts.ByAgent[key] += count
	}
	return counts
}

// GetUsageMatchingSessionCount counts sessions with eligible usage activity.
func (store *Usage) GetUsageMatchingSessionCount(
	ctx context.Context, filter UsageFilter,
) (int, error) {
	_, facts, _, err := store.queryUsageRollups(
		ctx, filter, usageQueryKindActivity, false, 0)
	if err != nil {
		return 0, err
	}
	return len(facts.MatchingSessions), nil
}

// GetSessionUsage returns one session's exact, intra-session usage summary.
func (store *Usage) GetSessionUsage(
	ctx context.Context, sessionID string, includeBreakdown bool,
) (*SessionUsage, error) {
	return store.getSessionUsageLegacy(ctx, sessionID, includeBreakdown)
}

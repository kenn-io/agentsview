package usagedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// Match the install transaction bound so foreground waiters are released as
// soon as each committed batch is available.
var usageCacheBackfillBatchSize = usageFillInstallBatchSize

const (
	usageCacheVacuumFreelistThreshold = 4096
	usageCacheVacuumPages             = 256
	// Recency only ranks retained zones, so a served request rewrites its
	// stamp at most this often instead of taking the cache write lock per read.
	usageTimezoneRequestResolution = time.Minute
)

// StartUsageCacheBackfill starts one newest-first cache population pass.
// Installed session versions remain the source of truth, so restarting a pass
// naturally skips completed work.
func (store *Usage) StartUsageCacheBackfill(ctx context.Context) error {
	return store.startUsageCacheBackfill(ctx, false)
}

func (store *Usage) startUsageCacheBackfill(ctx context.Context, rerunIfActive bool) error {
	if store.ReadOnly() {
		return errors.New("usage cache background backfill requires a writable archive")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	store.usageBackfillMu.Lock()
	store.usageBackfillEnabled = true
	if store.usageBackfillDone != nil {
		select {
		case <-store.usageBackfillDone:
			store.usageBackfillDone = nil
		default:
			if rerunIfActive {
				store.usageBackfillRerun = true
			}
			store.usageBackfillMu.Unlock()
			return nil
		}
	}
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	store.usageBackfillCancel = cancel
	store.usageBackfillDone = done
	store.usageBackfillErr = nil
	started := store.usageBackfillStarted
	store.usageBackfillMu.Unlock()

	go func() {
		defer cancel()
		for {
			err := store.runUsageCacheBackfill(workerCtx)
			store.usageBackfillMu.Lock()
			rerun := store.usageBackfillRerun && err == nil
			store.usageBackfillRerun = false
			if !rerun {
				store.usageBackfillErr = err
				close(done)
				store.usageBackfillMu.Unlock()
				return
			}
			store.usageBackfillMu.Unlock()
		}
	}()
	if started != nil {
		started()
	}
	return nil
}

// SetUsageCacheBackfillStarted records a callback for daemon lifecycle
// integration. The callback must return promptly; it runs after each new pass
// starts, including passes restarted after an archive reopen.
func (store *Usage) SetUsageCacheBackfillStarted(started func()) {
	store.usageBackfillMu.Lock()
	store.usageBackfillStarted = started
	active := false
	if store.usageBackfillDone != nil {
		select {
		case <-store.usageBackfillDone:
		default:
			active = true
		}
	}
	store.usageBackfillMu.Unlock()
	if active && started != nil {
		started()
	}
}

// SetUsageCacheNotificationWork connects queued rebuilds to daemon idle tracking.
func (store *Usage) SetUsageCacheNotificationWork(begin func() (func(), bool)) {
	store.usageBackfillMu.Lock()
	store.usageNotifyWork = begin
	store.usageBackfillMu.Unlock()
}

// WaitUsageCacheBackfill waits for the current pass, if any.
func (store *Usage) WaitUsageCacheBackfill(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	store.usageBackfillMu.Lock()
	done := store.usageBackfillDone
	store.usageBackfillMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
	}
	store.usageBackfillMu.Lock()
	err := store.usageBackfillErr
	store.usageBackfillMu.Unlock()
	return err
}

// RestartUsageCacheBackfillIfEnabled resumes the background coverage pass
// after maintenance stopped it, but only when this process explicitly enabled
// it (daemon lifecycle). A CLI resync or compaction reopening the archive
// must not kick off a full background scan on its own.
func (store *Usage) RestartUsageCacheBackfillIfEnabled() error {
	if !store.isUsageBackfillEnabled() {
		return nil
	}
	// The pass belongs to the archive, not to the reopen; StopUsageCacheBackfill
	// cancels and joins it.
	return store.StartUsageCacheBackfill(context.Background())
}

// UsagePricingDigest identifies the stored pricing catalog, so callers can tell whether a refresh committed any write.
func (store *Usage) UsagePricingDigest(ctx context.Context) (string, error) {
	rows, err := store.LoadPricingMapFrom(ctx, store.Reader())
	if err != nil {
		return "", err
	}
	return usagePricingIdentity(rows)
}

// RewarmUsageCache starts or queues a pass to rebuild price-stale rollups.
// Active passes detect committed pricing changes between batches and restart with the current catalog.
func (store *Usage) RewarmUsageCache() error {
	if !store.isUsageBackfillEnabled() {
		return nil
	}
	// The pass outlives the refresh that requested it; StopUsageCacheBackfill
	// cancels and joins it.
	return store.startUsageCacheBackfill(context.Background(), true)
}

func (store *Usage) isUsageBackfillEnabled() bool {
	store.usageBackfillMu.Lock()
	defer store.usageBackfillMu.Unlock()
	return store.usageBackfillEnabled
}

func (store *Usage) usageBackfillPricingChanged(ctx context.Context, revision int64) (bool, error) {
	_, current, err := store.DatabaseIDAndUsagePricingRevision(ctx)
	// Pricing triggers copy the incremented global revision, so only a
	// pricing revision above the snapshot's change revision needs a rerun.
	if err != nil || current <= revision {
		return false, err
	}
	store.usageBackfillMu.Lock()
	defer store.usageBackfillMu.Unlock()
	store.usageBackfillRerun = true
	return true, nil
}

// StopUsageCacheBackfill cancels and joins the active pass before cache handles
// are closed.
func (store *Usage) StopUsageCacheBackfill() {
	store.usageBackfillMu.Lock()
	cancel := store.usageBackfillCancel
	done := store.usageBackfillDone
	store.usageBackfillMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// runUsageCacheBackfill runs one coverage pass. Facts are filled per session
// from their own archive read snapshot and rollups aggregate only committed
// facts, so a pass no longer has to be restarted because the archive was
// written while it ran. Sessions written during the pass are picked up by
// their own mutation notification.
func (store *Usage) runUsageCacheBackfill(ctx context.Context) error {
	databaseID, err := store.GetDatabaseID(ctx)
	if err != nil {
		return err
	}
	cache, release, err := store.UsageCache.AcquireGeneration(ctx, databaseID)
	if err != nil {
		return err
	}
	defer release()
	var installSeq int64
	err = cache.DB.QueryRowContext(ctx, `
		SELECT CAST(value AS INTEGER) FROM usage_cache_metadata WHERE key = ?`,
		usageCacheMetadataNextRollupRevision).Scan(&installSeq)
	if err != nil {
		return err
	}
	snapshot, locations, zones, delta, err := store.captureUsageBackfill(ctx, cache, databaseID, installSeq)
	if err != nil {
		return err
	}
	return store.runUsageCacheBackfillWithCoverage(ctx, time.Now(), snapshot, installSeq, locations, zones, delta)
}

// captureUsageBackfill reads cache claims before taking the archive snapshot.
func (store *Usage) captureUsageBackfill(ctx context.Context, cache *UsageCache, databaseID string, installSeq int64) (usageQuerySnapshot, []*time.Location, []usageZoneCoverage, bool, error) {
	filter := UsageFilter{}
	locations, err := usageBackfillLocations(ctx, cache, filter.Location())
	if err != nil {
		return usageQuerySnapshot{}, nil, nil, false, err
	}
	tx, err := cache.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return usageQuerySnapshot{}, nil, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	zones := make([]usageZoneCoverage, len(locations))
	var lost bool
	trusted := store.usageSource == nil
	for i, location := range locations {
		zones[i], err = readUsageZoneCoverage(ctx, tx, UsageTimezoneIdentityFor(location, nil).Key)
		if err != nil {
			return usageQuerySnapshot{}, nil, nil, false, err
		}
		zone := zones[i]
		if lost || !zone.revision.Valid || zone.foreignPricing {
			continue
		}
		ids, err := usageSessionsWithoutRollup(ctx, tx, zone.id, 1)
		if err != nil {
			return usageQuerySnapshot{}, nil, nil, false, err
		}
		lost = len(ids) > 0
	}
	if err := tx.Commit(); err != nil {
		return usageQuerySnapshot{}, nil, nil, false, err
	}
	var snapshot usageQuerySnapshot
	if store.usageSource != nil {
		snapshot, err = store.CaptureUsageQuery(ctx, filter, usageQueryKindActivity)
	} else {
		snapshot, err = store.captureUsageSnapshot(ctx, filter, func(ctx context.Context, tx *sql.Tx, snapshot *usageQuerySnapshot) error {
			if snapshot.DatabaseID != databaseID {
				return errUsageCacheSourceChanged
			}
			lowest := snapshot.ChangeRevision
			for _, zone := range zones {
				if !usageZoneTrusted(zone, snapshot) {
					trusted = false
				} else {
					lowest = min(lowest, zone.revision.Int64)
				}
			}
			if !trusted {
				return captureUsageQueryFrom(ctx, tx, filter, usageQueryKindActivity, snapshot)
			}
			var changed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_session_changes WHERE revision > ? AND revision <= ?)`, lowest, snapshot.ChangeRevision).Scan(&changed); err != nil {
				return err
			}
			// Filling a changed session can invalidate an unchanged dedup peer.
			// A full capture lets the pass rebuild both before claiming coverage.
			if changed || lost {
				trusted = false
				return captureUsageQueryFrom(ctx, tx, filter, usageQueryKindActivity, snapshot)
			}
			return loadUsageCursorHighWater(ctx, tx, snapshot)
		})
	}
	if err != nil {
		return snapshot, nil, nil, false, err
	}
	for i := range zones {
		zones[i].installSeq = installSeq
		zones[i].resetEpoch = snapshot.resetEpoch
	}
	return snapshot, locations, zones, trusted, nil
}

func (store *Usage) runUsageCacheBackfillWithCoverage(
	ctx context.Context, started time.Time, snapshot usageQuerySnapshot, installSeq int64,
	locations []*time.Location, zones []usageZoneCoverage, delta bool,
) error {
	cache, release, err := store.UsageCache.AcquireGeneration(ctx, snapshot.DatabaseID)
	if err != nil {
		return err
	}
	defer release()
	if cache == nil || cache.Fill == nil || cache.Rollup == nil {
		return errors.New("usage cache generation is not attached to the archive")
	}
	localIdentity := UsageTimezoneIdentityFor(snapshot.location, nil)
	// Unnamed sets left behind by an earlier local zone resolution are never
	// read again; the foreign keys cascade to their days and installs.
	if _, err := cache.writeDB().ExecContext(ctx, `DELETE FROM usage_rollup_timezones
		WHERE timezone_name IN ('', 'Local') AND timezone_key != ?`,
		localIdentity.Key); err != nil {
		return fmt.Errorf("pruning stale local usage timezones: %w", err)
	}
	if err := cache.sweepDeletionJournal(ctx, store); err != nil {
		return err
	}
	if !delta {
		// Trash leaves no permanent deletion tombstone. Reconcile the full
		// snapshot before claiming its revision or we'll skip those changes.
		if err := cache.sweepAbsentUsageOwners(ctx, snapshot); err != nil {
			return err
		}
		activity, err := store.UsageBackfillActivity(ctx)
		if err != nil {
			return err
		}
		orderUsageBackfillSnapshot(&snapshot, activity)
	}
	resolver := export.NewPricingResolver(snapshot.PricingRows)
	covered, deleted := 0, 0
	var dailyRows, exceptionGroups, exceptionRows int64
	allResults := make(map[string]usageFillResult, len(snapshot.Versions))
	var installs []map[string]usageRollupInstall
	for start := 0; start < len(snapshot.Versions); start += usageCacheBackfillBatchSize {
		if start > 0 {
			if changed, err := store.usageBackfillPricingChanged(ctx, snapshot.ChangeRevision); err != nil || changed {
				return err
			}
		}
		end := min(start+usageCacheBackfillBatchSize, len(snapshot.Versions))
		cursorTarget := int64(0)
		if start == 0 {
			cursorTarget = snapshot.CursorHighWater
		}
		results, fillErr := cache.Fill.FillBackground(
			ctx, snapshot.Versions[start:end], cursorTarget)
		if fillErr != nil {
			return fillErr
		}
		batch := snapshot
		batch.Sessions = snapshot.Sessions[start:end]
		batch.Versions = snapshot.Versions[start:end]
		batch.CursorHighWater = cursorTarget
		built, metrics, err := ensureUsageRollupsAcross(ctx, cache, batch, results, resolver, locations)
		if err != nil {
			return fmt.Errorf("building usage rollups during backfill: %w", err)
		}
		installs = built
		dailyRows += metrics.DailyRows
		exceptionGroups += metrics.ExceptionGroups
		exceptionRows += metrics.ExceptionRows
		if _, err := cache.writeDB().ExecContext(ctx, `PRAGMA optimize`); err != nil {
			return fmt.Errorf("optimizing usage cache during backfill: %w", err)
		}
		if end < len(snapshot.Versions) {
			cache.Fill.maintainBetweenInstallBatches(ctx)
		}
		for id, result := range results {
			allResults[id] = result
			if result.Deleted {
				deleted++
			} else {
				covered++
			}
		}
	}
	if changed, err := store.usageBackfillPricingChanged(ctx, snapshot.ChangeRevision); err != nil || changed {
		return err
	}
	// Filling a later batch can invalidate a rollup install from an
	// earlier batch when the filled session adds a sibling for an
	// identity the earlier batch had finalized. Re-verify the whole
	// snapshot once after every fact is filled, so the pass never
	// completes with rollups it deleted itself.
	if len(snapshot.Versions) > usageCacheBackfillBatchSize {
		built, metrics, err := ensureUsageRollupsAcross(ctx, cache, snapshot, allResults, resolver, locations)
		if err != nil {
			return fmt.Errorf("rebuilding invalidated usage rollups during backfill: %w", err)
		}
		installs = built
		dailyRows += metrics.DailyRows
		exceptionGroups += metrics.ExceptionGroups
		exceptionRows += metrics.ExceptionRows
	}
	if len(snapshot.Versions) == 0 {
		results, err := cache.Fill.FillBackground(ctx, nil, snapshot.CursorHighWater)
		if err != nil {
			return err
		}
		built, metrics, err := ensureUsageRollupsAcross(ctx, cache, snapshot, results, resolver, locations)
		if err != nil {
			return fmt.Errorf("building Cursor usage rollups during backfill: %w", err)
		}
		installs = built
		dailyRows += metrics.DailyRows
		exceptionGroups += metrics.ExceptionGroups
		exceptionRows += metrics.ExceptionRows
	}
	if changed, err := store.usageBackfillPricingChanged(ctx, snapshot.ChangeRevision); err != nil || changed {
		return err
	}
	if err := cache.sweepDeletionJournal(ctx, store); err != nil {
		return err
	}
	if !delta {
		if _, err := cache.incrementalVacuum(
			ctx, usageCacheVacuumFreelistThreshold, usageCacheVacuumPages,
		); err != nil {
			return err
		}
		if _, err := cache.writeDB().ExecContext(ctx, `ANALYZE`); err != nil {
			return fmt.Errorf("analyzing completed usage cache: %w", err)
		}
	}
	if _, err := cache.writeDB().ExecContext(ctx, `
		UPDATE usage_cache_metadata SET value = ? WHERE key = ?`,
		time.Now().UTC().Format(time.RFC3339Nano),
		usageCacheMetadataBackfillCompletedAt,
	); err != nil {
		return fmt.Errorf("recording usage cache completion time: %w", err)
	}
	for i, expected := range installs {
		if err := cache.claimUsageZone(ctx, UsageTimezoneIdentityFor(locations[i], nil), zones[i], snapshot.ChangeRevision, snapshot.PricingIdentity, expected); err != nil {
			return err
		}
	}
	log.Printf("usage cache backfill: covered %d sessions (%d deleted), built %d daily rows and %d exception rows in %d groups in %s",
		covered, deleted, dailyRows, exceptionRows, exceptionGroups,
		time.Since(started).Round(time.Millisecond))
	return nil
}

// recordUsageTimezoneRequest stamps a served zone so background rebuilds keep
// covering the zones requests actually read. A failure only affects which zones
// stay warm, so it is logged rather than failing the served request.
func (cache *UsageCache) recordUsageTimezoneRequest(
	ctx context.Context, identity usageTimezoneIdentity,
) {
	err := cache.recordUsageTimezoneRequestAt(ctx, identity, time.Now())
	if err != nil && ctx.Err() == nil {
		log.Printf("recording usage timezone request %s: %v", identity.Name, err)
	}
}

func (cache *UsageCache) recordUsageTimezoneRequestAt(
	ctx context.Context, identity usageTimezoneIdentity, requestedAt time.Time,
) error {
	var stamp string
	err := cache.DB.QueryRowContext(ctx, `SELECT last_requested_at
		FROM usage_rollup_timezones WHERE timezone_key = ?`, identity.Key).Scan(&stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		requested, parseErr := time.Parse(time.RFC3339Nano, stamp)
		if parseErr == nil && requestedAt.Sub(requested) < usageTimezoneRequestResolution {
			return nil
		}
		_, err = cache.writeDB().ExecContext(ctx, `UPDATE usage_rollup_timezones
			SET last_requested_at = ? WHERE timezone_key = ?`,
			requestedAt.UTC().Format(time.RFC3339Nano), identity.Key)
	}
	return err
}

func insertUsageTimezone(ctx context.Context, conn db.SQLContextExecer, identity usageTimezoneIdentity, stamp time.Time) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO usage_rollup_timezones(
		timezone_key, timezone_name, interval_fingerprint, last_requested_at
	) VALUES (?, ?, ?, ?) ON CONFLICT(timezone_key) DO UPDATE SET
		timezone_name=excluded.timezone_name,
		interval_fingerprint=excluded.interval_fingerprint`,
		identity.Key, identity.Name, identity.IntervalFingerprint, stamp.UTC().Format(time.RFC3339Nano))
	return err
}

func usageBackfillLocations(
	ctx context.Context, cache *UsageCache, local *time.Location,
) ([]*time.Location, error) {
	localIdentity := UsageTimezoneIdentityFor(local, nil)
	// A coarse wall clock, as on Windows, gives zones requested moments apart
	// the same stamp. Ids grow as zones are first requested, so a tie goes to
	// the zone added last instead of to whatever order SQLite returns.
	// Timestamps omit trailing zeroes, so .1Z sorts after .11Z as text.
	// Remove the UTC suffix to put the earlier fraction first.
	rows, err := cache.DB.QueryContext(ctx, `SELECT timezone_name
		FROM usage_rollup_timezones
		WHERE timezone_key != ? AND timezone_name NOT IN ('', 'Local')
		ORDER BY rtrim(last_requested_at, 'Z') DESC, id DESC LIMIT 8`, localIdentity.Key)
	if err != nil {
		return nil, fmt.Errorf("reading recent usage timezones: %w", err)
	}
	defer rows.Close()
	locations := []*time.Location{local}
	seen := map[string]bool{localIdentity.Key: true}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		location, err := time.LoadLocation(name)
		if err != nil {
			continue
		}
		key := UsageTimezoneIdentityFor(location, nil).Key
		if !seen[key] {
			seen[key] = true
			locations = append(locations, location)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return locations, nil
}

func (store *Usage) UsageBackfillActivity(ctx context.Context) (map[string]string, error) {
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT session_id, MAX(activity_at) FROM (
			SELECT m.session_id, m.timestamp AS activity_at
			FROM messages m INDEXED BY idx_messages_usage_timestamp
			WHERE `+usageMessageSourceEligibility+`
			UNION ALL
			SELECT m.session_id, m.timestamp AS activity_at
			FROM messages m INDEXED BY idx_messages_activity_timestamp
			WHERE m.role = 'assistant' AND m.model != '<synthetic>'
			UNION ALL
			SELECT ue.session_id, ue.occurred_at AS activity_at
			FROM usage_events ue INDEXED BY idx_usage_events_session
			WHERE ue.model != ''
		) WHERE activity_at IS NOT NULL AND activity_at != ''
		GROUP BY session_id`)
	if err != nil {
		return nil, fmt.Errorf("ordering usage cache backfill: %w", err)
	}
	defer rows.Close()
	activity := make(map[string]string)
	for rows.Next() {
		var sessionID, timestamp string
		if err := rows.Scan(&sessionID, &timestamp); err != nil {
			return nil, err
		}
		activity[sessionID] = timestamp
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return activity, nil
}

func orderUsageBackfillSnapshot(
	snapshot *usageQuerySnapshot, activity map[string]string,
) {
	type record struct {
		session UsageQuerySession
		version usageSourceVersion
		latest  string
	}
	records := make([]record, len(snapshot.Sessions))
	for index, session := range snapshot.Sessions {
		latest := maxTimestampText(
			activity[session.ID], session.EndedAt, session.StartedAt)
		if latest == "" {
			latest = session.CreatedAt
		}
		records[index] = record{
			session: session, version: snapshot.Versions[index], latest: latest,
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].latest != records[j].latest {
			return records[i].latest > records[j].latest
		}
		return records[i].session.ID < records[j].session.ID
	})
	for index, record := range records {
		snapshot.Sessions[index] = record.session
		snapshot.Versions[index] = record.version
	}
}

func maxTimestampText(values ...string) string {
	var result string
	for _, value := range values {
		if value > result {
			result = value
		}
	}
	return result
}

func (cache *UsageCache) sweepDeletionJournal(ctx context.Context, archive *Usage) error {
	if archive.usageSource != nil {
		return nil
	}
	var raw string
	if err := cache.DB.QueryRowContext(ctx, `
		SELECT value FROM usage_cache_metadata WHERE key = ?`,
		UsageCacheMetadataDeletionRevision,
	).Scan(&raw); err != nil {
		return err
	}
	after, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || after < 0 {
		return fmt.Errorf("invalid usage cache deletion revision %q", raw)
	}
	through, err := archive.SessionDeletionPublicationRevision(ctx)
	if err != nil || through == after {
		return err
	}
	revision, err := archive.UsageChangeRevision(ctx)
	if err != nil {
		return err
	}
	tombstones, err := archive.LoadSessionDeletionDelta(
		ctx, after, through, nil, nil)
	if err != nil {
		return err
	}
	if cache.Fill.observer.beforeDeletionSweep != nil {
		cache.Fill.observer.beforeDeletionSweep()
	}
	conn, err := cache.writeDB().Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// BEGIN IMMEDIATE: this transaction reads identities before its first
	// delete, so a deferred begin could fail with SQLITE_BUSY_SNAPSHOT
	// under a concurrent fill or install commit.
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("locking usage cache for deletion sweep: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// Roll back even after cancellation so the pooled connection is clean.
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	tombstoneIDs := make([]string, 0, len(tombstones))
	for _, tombstone := range tombstones {
		tombstoneIDs = append(tombstoneIDs, tombstone.SessionID)
	}
	removed, err := usageFactIdentitiesForSessions(ctx, conn, tombstoneIDs)
	if err != nil {
		return err
	}
	excluded := make(map[string]bool, len(tombstoneIDs))
	for _, sessionID := range tombstoneIDs {
		excluded[sessionID] = true
	}
	if err := deleteUsageCachedSessions(ctx, conn, tombstoneIDs, revision); err != nil {
		return err
	}
	// Rebuild the survivors' rollups so groups the deleted sessions kept
	// irreducible can finalize again.
	sharers, err := invalidateUsageDedupSharers(ctx, conn, removed, excluded)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
		UPDATE usage_cache_metadata
		SET value = MAX(CAST(value AS INTEGER), ?)
		WHERE key = ?`, through, UsageCacheMetadataDeletionRevision,
	); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("committing usage cache deletion sweep: %w", err)
	}
	committed = true
	cache.Fill.requeueSessions(sharers)
	return nil
}

func (cache *UsageCache) incrementalVacuum(
	ctx context.Context, threshold, pages int,
) (bool, error) {
	if threshold < 0 || pages <= 0 {
		return false, errors.New("invalid usage cache vacuum bounds")
	}
	var freelist int
	if err := cache.DB.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freelist); err != nil {
		return false, err
	}
	if freelist <= threshold {
		return false, nil
	}
	if _, err := cache.writeDB().ExecContext(ctx,
		fmt.Sprintf("PRAGMA incremental_vacuum(%d)", pages)); err != nil {
		return false, err
	}
	return true, nil
}

func (c *UsageFillCoordinator) maintainBetweenInstallBatches(ctx context.Context) {
	if err := c.cache.sweepDeletionJournal(ctx, c.Archive); err != nil &&
		!errors.Is(err, context.Canceled) {
		log.Printf("usage cache deletion sweep: %v", err)
	}
	if _, err := c.cache.incrementalVacuum(
		ctx, usageCacheVacuumFreelistThreshold, usageCacheVacuumPages,
	); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("usage cache incremental vacuum: %v", err)
	}
	if c.observer.afterMaintenance != nil {
		c.observer.afterMaintenance()
	}
	runtime.Gosched()
}

func ensureUsageRollupsAcross(ctx context.Context, cache *UsageCache, snapshot usageQuerySnapshot, fills map[string]usageFillResult, resolver *export.PricingResolver, locations []*time.Location) ([]map[string]usageRollupInstall, usageRollupMetrics, error) {
	var total usageRollupMetrics
	installs := make([]map[string]usageRollupInstall, 0, len(locations))
	for _, location := range locations {
		snapshot.location = location
		built, metrics, err := cache.Rollup.Ensure(ctx, snapshot, fills, resolver)
		if err != nil {
			return nil, total, err
		}
		installs = append(installs, built)
		total.DailyRows += metrics.DailyRows
		total.ExceptionGroups += metrics.ExceptionGroups
		total.ExceptionRows += metrics.ExceptionRows
	}
	return installs, total, nil
}

func (store *Usage) advanceUsageCoverage(ctx context.Context, cache *UsageCache) {
	locations, err := usageBackfillLocations(ctx, cache, (UsageFilter{}).Location())
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, errUsageCacheSourceChanged) {
			log.Printf("usage cache notification coverage: %v", err)
		}
		return
	}
	var pricing string
	if store.usageSource == nil {
		snapshot, captureErr := store.captureUsageSnapshot(ctx, UsageFilter{}, func(context.Context, *sql.Tx, *usageQuerySnapshot) error { return nil })
		if captureErr != nil {
			if ctx.Err() == nil && !errors.Is(captureErr, errUsageCacheSourceChanged) {
				log.Printf("usage cache notification coverage pricing: %v", captureErr)
			}
			return
		}
		pricing = snapshot.PricingIdentity
	}
	for i, location := range locations {
		filter := UsageFilter{}
		if i > 0 {
			filter.Timezone = location.String()
		}
		_, _, err = store.prepareJournaledUsageWindowWithPricing(ctx, filter, usageQueryKindDayTotals, false, func(string) {}, pricing)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, errUsageCacheSourceChanged) {
			log.Printf("usage cache notification coverage %s: %v", location, err)
		}
	}
}

func (store *Usage) refreshUsageRollups(ctx context.Context, cache *UsageCache, fills map[string]usageFillResult) {
	if !store.isUsageBackfillEnabled() {
		return
	}
	ids := make([]string, 0, len(fills))
	for id, fill := range fills {
		if !fill.Deleted {
			ids = append(ids, id)
		}
	}
	for chunk := range slices.Chunk(ids, usageCacheBackfillBatchSize) {
		if ctx.Err() != nil {
			return
		}
		err := func() error {
			snapshot, err := store.captureUsageSessions(ctx, chunk)
			if err != nil {
				return err
			}
			locations, err := usageBackfillLocations(ctx, cache, snapshot.location)
			if err != nil {
				return err
			}
			chunkFills := make(map[string]usageFillResult, len(chunk))
			for _, id := range chunk {
				chunkFills[id] = fills[id]
			}
			_, _, err = ensureUsageRollupsAcross(ctx, cache, snapshot, chunkFills, export.NewPricingResolver(snapshot.PricingRows), locations)
			return err
		}()
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("usage cache notification rollups: %v", err)
		}
	}
}

package usagedb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

type usageZoneCoverage struct {
	resetEpoch                  int64
	mutationRevision            int64
	id                          int64
	revision                    sql.NullInt64
	installRevision, installSeq int64
	pricing                     string
	foreignPricing              bool
}

func usageZoneTrusted(zone usageZoneCoverage, snapshot *usageQuerySnapshot) bool {
	return zone.revision.Valid && !zone.foreignPricing &&
		zone.revision.Int64 <= snapshot.ChangeRevision && zone.pricing == snapshot.PricingIdentity
}

func readUsageZoneClaim(ctx context.Context, q db.SessionExportQuerier, key string) (usageZoneCoverage, error) {
	var zone usageZoneCoverage
	err := q.QueryRowContext(ctx, `
		SELECT id, change_revision, change_install_revision, change_pricing
		FROM usage_rollup_timezones WHERE timezone_key = ?`, key,
	).Scan(&zone.id, &zone.revision, &zone.installRevision, &zone.pricing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return zone, err
	}
	err = q.QueryRowContext(ctx, `
		SELECT CAST(value AS INTEGER) FROM usage_cache_metadata WHERE key = ?`,
		usageCacheMetadataNextRollupRevision).Scan(&zone.installSeq)
	if err == nil {
		err = q.QueryRowContext(ctx, `SELECT CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER), CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER)`, usageCacheMetadataResetEpoch, UsageCacheMetadataSourceMutation).Scan(&zone.resetEpoch, &zone.mutationRevision)
	}
	return zone, err
}

func usageZoneForeignPricing(ctx context.Context, q db.SessionExportQuerier, zone usageZoneCoverage) (bool, error) {
	var foreign bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_rollup_installs
		WHERE timezone_id = ? AND install_revision >= ? AND source_pricing <> ?)`,
		zone.id, zone.installRevision, zone.pricing).Scan(&foreign)
	return foreign, err
}

func readUsageZoneCoverage(ctx context.Context, q db.SessionExportQuerier, key string) (usageZoneCoverage, error) {
	zone, err := readUsageZoneClaim(ctx, q, key)
	if err == nil && zone.revision.Valid {
		zone.foreignPricing, err = usageZoneForeignPricing(ctx, q, zone)
	}
	return zone, err
}

func readUsageResetEpoch(ctx context.Context, q db.SessionExportQuerier) (int64, error) {
	var epoch int64
	err := q.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM usage_cache_metadata WHERE key = ?`, usageCacheMetadataResetEpoch).Scan(&epoch)
	return epoch, err
}

func verifyUsageResetEpoch(ctx context.Context, q db.SessionExportQuerier, expected int64) error {
	epoch, err := readUsageResetEpoch(ctx, q)
	if err != nil {
		return err
	}
	if epoch != expected {
		return errUsageCacheSourceChanged
	}
	return nil
}

func (cache *UsageCache) resetRewoundUsage(ctx context.Context, expected int64) error {
	tx, err := cache.writeDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE usage_cache_metadata SET value = CAST(value AS INTEGER) + 1 WHERE key = ? AND CAST(value AS INTEGER) = ?`, usageCacheMetadataResetEpoch, expected)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return nil
	}
	for _, query := range []string{
		`UPDATE usage_rollup_timezones SET change_revision = NULL, change_install_revision = 0, change_pricing = ''`,
		`DELETE FROM usage_rollup_installs`,
		`DELETE FROM usage_cached_sessions`,
		`DELETE FROM cursor_usage_facts`,
		`UPDATE usage_cache_metadata SET value = '0' WHERE key = 'cursor_high_water_mark'`,
		`UPDATE usage_cache_metadata SET value = '0' WHERE key = 'source_mutation_revision'`,
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// A request only advances an existing claim. A completed archive pass can
// establish one. The compare-and-set makes concurrent claim losers harmless.
func (cache *UsageCache) claimUsageZone(ctx context.Context, identity usageTimezoneIdentity, zone usageZoneCoverage, revision int64, catalog string, installs map[string]usageRollupInstall) error {
	if zone.revision.Valid && zone.revision.Int64 == revision &&
		zone.installRevision == zone.installSeq && zone.pricing == catalog {
		return verifyUsageResetEpoch(ctx, cache.DB, zone.resetEpoch)
	}
	stamps := make([][2]any, 0, len(installs))
	for sessionID, install := range installs {
		stamps = append(stamps, [2]any{sessionID, install.InstallRevision})
	}
	encoded, err := json.Marshal(stamps)
	if err != nil {
		return err
	}
	_, err = cache.writeDB().ExecContext(ctx, `
		-- A completed pass can establish this timezone's first claim.
		INSERT INTO usage_rollup_timezones (
			timezone_key, timezone_name, interval_fingerprint, last_requested_at,
			change_revision, change_install_revision, change_pricing)
		-- Cap coverage at the oldest source revision installed since capture.
		SELECT ?, ?, ?, '', MIN(?, COALESCE((
			SELECT MIN(source_change_revision) FROM usage_rollup_installs
			WHERE timezone_id = (
				SELECT id FROM usage_rollup_timezones WHERE timezone_key = ?)
			AND install_revision >= ?), ?)), ?, ?
		-- Refuse a claim when any install since capture used another catalog.
		WHERE (SELECT CAST(value AS INTEGER) FROM usage_cache_metadata WHERE key = 'reset_epoch') = ?
		AND NOT EXISTS (
			SELECT 1 FROM usage_rollup_installs WHERE timezone_id = (
				SELECT id FROM usage_rollup_timezones WHERE timezone_key = ?)
			AND install_revision >= ? AND source_pricing <> ?)
		-- A newer install for the same session also counts. Exclude the revision
		-- from index selection so each lookup seeks by timezone and session.
		AND (SELECT COUNT(*) FROM json_each(?) expected WHERE EXISTS (
			SELECT 1 FROM usage_rollup_installs i
			WHERE i.timezone_id = (SELECT id FROM usage_rollup_timezones WHERE timezone_key = ?)
			AND i.session_id = json_extract(expected.value, '$[0]')
			AND +i.install_revision >= json_extract(expected.value, '$[1]'))) = ?
		-- Advance an existing claim with the captured revision, sequence, and catalog.
		ON CONFLICT(timezone_key) DO UPDATE SET
			change_revision = excluded.change_revision,
			change_install_revision = excluded.change_install_revision,
			change_pricing = excluded.change_pricing
		-- Update only the claim observed before preparation; concurrent winners keep theirs.
		WHERE usage_rollup_timezones.change_revision IS ?
			AND usage_rollup_timezones.change_install_revision = ?`,
		identity.Key, identity.Name, identity.IntervalFingerprint, revision, identity.Key, zone.installSeq, revision, zone.installSeq, catalog,
		zone.resetEpoch, identity.Key, zone.installSeq, catalog, string(encoded), identity.Key, len(stamps), zone.revision, zone.installRevision)
	return err
}

func (store *Usage) prepareJournaledUsageWindow(ctx context.Context, filter UsageFilter, kind usageQueryKind, cursor bool, report func(string)) (UsagePreparedWindow, bool, error) {
	return store.prepareJournaledUsageWindowWithPricing(ctx, filter, kind, cursor, report, "")
}

func (store *Usage) prepareJournaledUsageWindowWithPricing(ctx context.Context, filter UsageFilter, kind usageQueryKind, cursor bool, report func(string), pricing string) (UsagePreparedWindow, bool, error) {
	started := time.Now()
	databaseID, err := store.GetDatabaseID(ctx)
	if err != nil {
		return UsagePreparedWindow{}, false, err
	}
	cache, release, err := store.UsageCache.AcquireGeneration(ctx, databaseID)
	if err != nil {
		return UsagePreparedWindow{}, false, err
	}
	defer release()
	identity := UsageTimezoneIdentityFor(filter.Location(), nil)
	partial := filter.Partial && (kind == usageQueryKindDayTotals || kind == UsageQueryKindToken) && store.usageSource == nil
	zone, lost, window, err := cache.captureUsageZoneWindow(ctx, identity, filter, kind, partial)
	if err != nil {
		return UsagePreparedWindow{}, false, err
	}
	fallback := func() error {
		if !store.isUsageBackfillEnabled() {
			return nil
		}
		locations, err := usageBackfillLocations(ctx, cache, (UsageFilter{}).Location())
		if err != nil {
			return err
		}
		// An unretained zone cannot gain coverage from this pass. Serving its
		// fallback updates recency, making a later request eligible instead.
		for _, location := range locations {
			if UsageTimezoneIdentityFor(location, nil).Key == identity.Key {
				// The pass belongs to the archive; StopUsageCacheBackfill joins it.
				return store.startUsageCacheBackfill(context.Background(), false)
			}
		}
		return nil
	}
	if !zone.revision.Valid || zone.foreignPricing || (pricing != "" && zone.pricing != pricing) {
		return UsagePreparedWindow{claimZone: &zone, claimDatabaseID: databaseID}, false, fallback()
	}
	if partial {
		installedCursor, _, err := readInstalledUsageCursor(ctx, cache.DB, zone.id)
		if err != nil {
			return UsagePreparedWindow{}, false, err
		}
		capture := store.captureUsageSnapshot
		if kind == UsageQueryKindToken {
			capture = store.captureBulkUsageSnapshot
		}
		snapshot, err := capture(ctx, filter, func(ctx context.Context, tx *sql.Tx, snapshot *usageQuerySnapshot) error {
			snapshot.Intervals = usageQueryIntervals(filter)
			if kind == UsageQueryKindToken {
				if err := loadUsageSnapshotSessions(ctx, tx, window, filter, true, snapshot); err != nil {
					return err
				}
			}
			if cursor {
				return loadUsageCursorHighWater(ctx, tx, snapshot)
			}
			return nil
		})
		if err != nil {
			return UsagePreparedWindow{}, false, err
		}
		if snapshot.DatabaseID != databaseID {
			return UsagePreparedWindow{}, false, errUsageCacheSourceChanged
		}
		if usageZoneTrusted(zone, &snapshot) && (snapshot.ChangeRevision > zone.revision.Int64 || len(lost) > 0 || snapshot.CursorHighWater > installedCursor) {
			snapshot.resetEpoch = zone.resetEpoch
			snapshot.CursorHighWater = installedCursor
			snapshot.catchingUp = true
			return UsagePreparedWindow{Snapshot: snapshot, journaled: true, kind: kind, installSeq: zone.installSeq}, true, nil
		}
	}
	if partial {
		zone, lost, window, err = cache.captureUsageZoneWindow(ctx, identity, filter, kind, false)
		if err != nil {
			return UsagePreparedWindow{}, false, err
		}
		if !zone.revision.Valid || zone.foreignPricing {
			return UsagePreparedWindow{claimZone: &zone, claimDatabaseID: databaseID}, false, fallback()
		}
	}
	limit := usageDeferredRefreshLimit
	summarizer, ok := store.usageSource.(UsageChangeSummarizer)
	if ok && usageWorkDeferred(ctx) {
		limit = usageJournalRefreshLimit(filter)
		// Check the batch size before capturing its source metadata. The
		// capture separately checks the pricing and account revisions.
		changes, err := summarizer.SummarizeUsageChanges(ctx, zone.revision.Int64)
		if err != nil {
			return UsagePreparedWindow{}, false, err
		}
		if changes.Sessions+len(lost) > limit {
			return UsagePreparedWindow{}, false, ErrUsageCacheWarming
		}
	}
	snapshot, refresh, refreshIDs, trusted, err := store.captureJournaledUsageWindow(ctx, filter, kind, cursor, databaseID, zone, lost, window)
	if errors.Is(err, errUsageCacheRevisionRewound) {
		if err := cache.resetRewoundUsage(ctx, zone.resetEpoch); err != nil {
			return UsagePreparedWindow{}, false, err
		}
		return UsagePreparedWindow{}, false, ErrUsageCacheWarming
	}
	if err != nil {
		return UsagePreparedWindow{}, false, err
	}
	if !trusted {
		return UsagePreparedWindow{Snapshot: snapshot, claimZone: &zone, claimDatabaseID: databaseID}, false, fallback()
	}
	if usageWorkDeferred(ctx) {
		if len(refreshIDs) > limit {
			return UsagePreparedWindow{}, false, ErrUsageCacheWarming
		}
		ready, err := cache.usageAccountRefreshReady(ctx, zone.id, snapshot.CursorHighWater)
		if err != nil {
			return UsagePreparedWindow{}, false, err
		}
		if !ready {
			return UsagePreparedWindow{}, false, ErrUsageCacheWarming
		}
		if len(refreshIDs) > usageDeferredRefreshLimit {
			// Even a one-row append requires reading the entire session.
			// Use the captured IDs, including missing installs, not the
			// earlier journal estimate. Fill still verifies source versions.
			fits, err := summarizer.UsageRefreshFits(ctx, refreshIDs, 200_000)
			if err != nil {
				return UsagePreparedWindow{}, false, err
			}
			if !fits {
				return UsagePreparedWindow{}, false, ErrUsageCacheWarming
			}
		}
	}
	captureDuration := time.Since(started)
	installs, timings, err := cache.refreshJournaledUsageWindow(ctx, &snapshot, refresh, refreshIDs, report)
	if err != nil {
		return UsagePreparedWindow{}, false, err
	}
	timings.capture = captureDuration
	timings.candidates = len(snapshot.Sessions)
	if err := cache.claimUsageZone(ctx, identity, zone, snapshot.ChangeRevision, snapshot.PricingIdentity, installs); err != nil {
		return UsagePreparedWindow{}, false, nil
	}
	return UsagePreparedWindow{Snapshot: snapshot, Installs: installs, timings: timings, journaled: true, kind: kind, installSeq: zone.installSeq}, true, nil
}

func (cache *UsageCache) captureUsageZoneWindow(ctx context.Context, identity usageTimezoneIdentity, filter UsageFilter, kind usageQueryKind, partial bool) (usageZoneCoverage, []string, []string, error) {
	// Window discovery and missing-install discovery share the same cache view.
	var zone usageZoneCoverage
	tx, err := cache.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return zone, nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	limit := -1
	if partial {
		limit = 1
		zone, err = readUsageZoneClaim(ctx, tx, identity.Key)
	} else {
		zone, err = readUsageZoneCoverage(ctx, tx, identity.Key)
	}
	if err != nil {
		return zone, nil, nil, err
	}
	if !zone.revision.Valid || zone.foreignPricing {
		return zone, nil, nil, nil
	}
	lost, err := usageSessionsWithoutRollup(ctx, tx, zone.id, limit)
	if err != nil {
		return zone, nil, nil, err
	}
	var window []string
	if !kind.readsJournaledTotals() {
		window, err = usageRollupWindowSessions(ctx, tx, zone.id, filter)
		if err != nil {
			return zone, nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return zone, nil, nil, err
	}
	return zone, lost, window, nil
}

func (store *Usage) captureJournaledUsageWindow(ctx context.Context, filter UsageFilter, kind usageQueryKind, cursor bool, databaseID string, zone usageZoneCoverage, lost, window []string) (usageQuerySnapshot, usageQuerySnapshot, []string, bool, error) {
	if store.usageSource != nil {
		return store.captureExternalJournaledUsageWindow(ctx, filter, cursor, databaseID, zone, lost, window)
	}
	var refresh usageQuerySnapshot
	var refreshIDs []string
	var trusted bool
	bulk := !kind.readsJournaledTotals() || len(lost) > usageDeferredRefreshLimit
	needsBulk := errors.New("usage window requires a bulk read")
	read := func(ctx context.Context, tx *sql.Tx, snapshot *usageQuerySnapshot) error {
		if snapshot.DatabaseID != databaseID {
			return errUsageCacheSourceChanged
		}
		trusted = usageZoneTrusted(zone, snapshot)
		if !trusted {
			if !bulk {
				return needsBulk
			}
			return captureUsageQueryFrom(ctx, tx, filter, kind, snapshot)
		}
		if !bulk && zone.revision.Int64 < snapshot.ChangeRevision {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
				SELECT 1 FROM usage_session_changes WHERE revision > ? AND revision <= ? LIMIT ?
			)`, zone.revision.Int64, snapshot.ChangeRevision, usageDeferredRefreshLimit+1).Scan(&count); err != nil {
				return err
			}
			if count > usageDeferredRefreshLimit {
				return needsBulk
			}
		}
		changes, err := db.LoadSessionJournalChanges(ctx, tx, "usage_session_changes", "usage", zone.revision.Int64, snapshot.ChangeRevision)
		if err != nil {
			return err
		}
		refreshIDs = append(refreshIDs, changes...)
		refreshIDs = append(refreshIDs, lost...)
		slices.Sort(refreshIDs)
		refreshIDs = slices.Compact(refreshIDs)
		if !bulk && len(refreshIDs) > usageDeferredRefreshLimit {
			return needsBulk
		}
		refresh = *snapshot
		if err := loadUsageSnapshotSessions(ctx, tx, refreshIDs, filter, false, &refresh); err != nil {
			return err
		}
		if err := refresh.loadUsageEventFingerprints(ctx, tx, refreshIDs); err != nil {
			return err
		}
		if err := loadUsageSnapshotSessions(ctx, tx, window, filter, true, snapshot); err != nil {
			return err
		}
		// Replace window metadata for refresh targets with its complete record.
		records := make(map[string]int)
		if len(refresh.Sessions) > 0 {
			for i, session := range snapshot.Sessions {
				records[session.ID] = i
			}
		}
		for i, session := range refresh.Sessions {
			if index, ok := records[session.ID]; ok {
				snapshot.Sessions[index], snapshot.Versions[index] = session, refresh.Versions[i]
			} else {
				snapshot.Sessions = append(snapshot.Sessions, session)
				snapshot.Versions = append(snapshot.Versions, refresh.Versions[i])
			}
		}
		snapshot.Intervals = usageQueryIntervals(filter)
		if cursor {
			return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(COALESCE(cache_source_id, id)),0) FROM cursor_usage_events`).Scan(&snapshot.CursorHighWater)
		}
		return nil
	}
	if !bulk {
		snapshot, err := store.captureUsageSnapshot(ctx, filter, read)
		if !errors.Is(err, needsBulk) {
			return snapshot, refresh, refreshIDs, trusted, err
		}
		// Release the archive reader before waiting, then take a fresh snapshot.
		bulk = true
		refresh, refreshIDs, trusted = usageQuerySnapshot{}, nil, false
	}
	snapshot, err := store.captureBulkUsageSnapshot(ctx, filter, read)
	return snapshot, refresh, refreshIDs, trusted, err
}

func (cache *UsageCache) refreshJournaledUsageWindow(ctx context.Context, snapshot *usageQuerySnapshot, refresh usageQuerySnapshot, refreshIDs []string, report func(string)) (map[string]usageRollupInstall, usageRollupRequestTimings, error) {
	// Deleted IDs must still reach Ensure, which removes their cached facts.
	versions := make(map[string]usageSourceVersion, len(refresh.Versions))
	for _, version := range refresh.Versions {
		versions[version.SessionID] = version
	}
	refresh.Versions = refresh.Versions[:0]
	for _, id := range refreshIDs {
		version, ok := versions[id]
		if !ok {
			version.SessionID = id
		}
		refresh.Versions = append(refresh.Versions, version)
	}
	refresh.CursorHighWater = snapshot.CursorHighWater
	if len(refreshIDs) > 0 || refresh.CursorHighWater > 0 {
		report("Checking the usage cache for this report")
		return cache.fillAndRollupUsageWindow(ctx, &refresh, snapshot, UsageFillShardMinSessions, func(string) {})
	}
	return nil, usageRollupRequestTimings{}, nil
}

func usageSessionsWithoutRollup(ctx context.Context, q db.SessionExportQuerier, timezoneID int64, limit int) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT session_id FROM usage_rollup_invalidations
		WHERE timezone_id = ? LIMIT ?`, timezoneID, limit)
	if err != nil {
		return nil, err
	}
	return db.ScanStrings(rows)
}

func usageRollupWindowSessions(ctx context.Context, q db.SessionExportQuerier, timezoneID int64, filter UsageFilter) ([]string, error) {
	from, to := usageRollupDateBounds(usageQuerySnapshot{Intervals: usageQueryIntervals(filter)})
	query := `SELECT session_id FROM usage_rollup_installs WHERE timezone_id=?`
	args := []any{timezoneID}
	if from != "" || to != "" {
		var branches []string
		for _, table := range []string{"usage_daily_rollups", "usage_rollup_exceptions"} {
			branch := `SELECT rollup_install_id FROM ` + table + ` WHERE 1=1`
			if from != "" {
				branch += ` AND local_date>=?`
				args = append(args, from)
			}
			if to != "" {
				branch += ` AND local_date<=?`
				args = append(args, to)
			}
			branches = append(branches, branch)
		}
		// Keep date seeks outermost. The scalar lookup seeks the install's
		// primary key even when ANALYZE makes a tiny install table cheap to scan.
		query = `SELECT DISTINCT (
			SELECT i.session_id FROM usage_rollup_installs i
			WHERE i.id = r.rollup_install_id AND i.timezone_id = ?
		) FROM (` + strings.Join(branches, ` UNION ALL `) + `) r`
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		// A matching date in another timezone has no install in this zone.
		if id.Valid && id.String != usageRollupCursorSessionID {
			ids = append(ids, id.String)
		}
	}
	return ids, rows.Err()
}

func verifyPreparedUsageRollup(ctx context.Context, conn *sql.Conn, key string, prepared UsagePreparedWindow) (int64, error) {
	timezoneID, _, err := verifyPreparedUsageRollupWithOptions(
		ctx, conn, key, prepared, &prepared.Snapshot, UsageFilter{}, nil,
	)
	return timezoneID, err
}

func verifyPreparedUsageRollupWithOptions(
	ctx context.Context, conn *sql.Conn, key string, prepared UsagePreparedWindow,
	snapshot *usageQuerySnapshot, filter UsageFilter, resolver *export.PricingResolver,
) (int64, bool, error) {
	if prepared.Snapshot.catchingUp {
		// Provisional totals can mix pricing catalogs; exact reads verify them.
		zone, err := readUsageZoneClaim(ctx, conn, key)
		if err != nil {
			return 0, false, err
		}
		if !usageZoneTrusted(zone, &prepared.Snapshot) {
			return 0, false, errUsageCacheSourceChanged
		}
		return zone.id, false, nil
	}
	if prepared.Snapshot.exactAccountRevision && prepared.Snapshot.CursorHighWater > 0 {
		if err := verifyUsageAccountRevision(ctx, conn, prepared.Snapshot.CursorHighWater); err != nil {
			return 0, false, err
		}
	}
	if prepared.journaled {
		return verifyJournaledUsageRollup(ctx, conn, prepared, key)
	}
	return verifyUsageRollupQueryWithOptions(
		ctx, conn, key, snapshot, prepared.Installs, filter, resolver,
		prepared.allowForwardInstalls,
	)
}

func readInstalledUsageCursor(ctx context.Context, q db.SessionExportQuerier, timezoneID int64) (int64, bool, error) {
	var revision int64
	err := q.QueryRowContext(ctx, `SELECT fact_install_revision FROM usage_rollup_installs WHERE timezone_id = ? AND session_id = ?`, timezoneID, usageRollupCursorSessionID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return revision, err == nil, err
}

func verifyJournaledUsageRollup(ctx context.Context, conn *sql.Conn, prepared UsagePreparedWindow, key string) (int64, bool, error) {
	var zone usageZoneCoverage
	err := conn.QueryRowContext(ctx, `
		SELECT id, change_revision, change_pricing
		FROM usage_rollup_timezones WHERE timezone_key = ?`, key,
	).Scan(&zone.id, &zone.revision, &zone.pricing)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, errUsageCacheSourceChanged
	}
	if err != nil {
		return 0, false, err
	}
	snapshot := prepared.Snapshot
	catalog := snapshot.PricingIdentity
	if !zone.revision.Valid || zone.revision.Int64 < snapshot.ChangeRevision || zone.pricing != catalog {
		return 0, false, errUsageCacheSourceChanged
	}
	// Only installs written since preparation can mix newer facts with this
	// snapshot's metadata. The indexed range stays bounded by concurrent work.
	// Notifications can pair a conservative source revision with newer session
	// metadata. Check the baked fields even when the revision stamp matches.
	rows, err := conn.QueryContext(ctx, `
		SELECT session_id, source_change_revision, source_pricing,
			baked_agent, baked_started_at
		FROM usage_rollup_installs
		WHERE timezone_id = ? AND install_revision >= ?`, zone.id, prepared.installSeq)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	var sessions map[string]*UsageQuerySession
	var usedForward bool
	for rows.Next() {
		var id, pricing, agent, startedAt string
		var revision int64
		if err := rows.Scan(&id, &revision, &pricing, &agent, &startedAt); err != nil {
			_ = rows.Close()
			return 0, false, err
		}
		forward := false
		if prepared.kind.readsJournaledTotals() {
			if pricing != catalog {
				_ = rows.Close()
				return 0, false, errUsageCacheSourceChanged
			}
			if revision != snapshot.ChangeRevision {
				if !prepared.allowForwardInstalls || revision < snapshot.ChangeRevision {
					_ = rows.Close()
					return 0, false, errUsageCacheSourceChanged
				}
				forward = true
				usedForward = true
			}
		}
		if sessions == nil {
			sessions = usageRollupSessionMap(snapshot)
		}
		// An accepted forward install may carry a newer revision, but its baked
		// metadata must still match the snapshot's session.
		revisionMoved := revision != snapshot.ChangeRevision && !forward
		if session, ok := sessions[id]; ok && (revisionMoved || pricing != catalog || agent != session.Agent || startedAt != session.StartedAt) {
			_ = rows.Close()
			return 0, false, errUsageCacheSourceChanged
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return 0, false, err
	}
	lost, err := usageSessionsWithoutRollup(ctx, conn, zone.id, 1)
	if err != nil {
		return 0, false, err
	}
	if len(lost) > 0 {
		return 0, false, &usageCacheMissingSessionError{SessionID: lost[0]}
	}
	if snapshot.CursorHighWater > 0 {
		var install usageRollupInstall
		err := conn.QueryRowContext(ctx, `
			SELECT id, install_revision, pricing_hash FROM usage_rollup_installs
			WHERE timezone_id = ? AND session_id = ?`, zone.id, usageRollupCursorSessionID,
		).Scan(&install.ID, &install.InstallRevision, &install.PricingHash)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, errUsageCacheSourceChanged
		}
		if err != nil {
			return 0, false, err
		}
		if err := verifyUsageRollupInstall(usageRollupCursorSessionID, prepared.Installs, map[int64]usageRollupInstall{install.ID: install}); err != nil {
			return 0, false, err
		}
	}
	return zone.id, usedForward, nil
}

func verifyUsageAccountRevision(ctx context.Context, conn *sql.Conn, expected int64) error {
	var revision int64
	if err := conn.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM usage_cache_metadata WHERE key=?`, usageCacheMetadataCursorHighWaterMark).Scan(&revision); err != nil {
		return err
	}
	if revision != expected {
		return errUsageCacheSourceChanged
	}
	return nil
}

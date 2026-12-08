package db

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

const sessionExportMaxDirtyPropagation = 4096

// sessionExportUsageCache holds a read-only snapshot of an existing persistent
// usage cache (usage-cache-v24) verified against the export's archive read
// transaction. It never creates or modifies files on disk.
type sessionExportUsageCache struct {
	tx                *sql.Tx
	ownedDB           *sql.DB
	lease             *flock.Flock
	releaseInMemory   func()
	zoneID            int64
	zoneChangeRev     int64
	hasAnyExceptions  bool
	factsDirty        map[string]bool
	rollupDirty       map[string]bool
	pricingIdentities *usagePricingIdentities
}

func (c *sessionExportUsageCache) Close() {
	if c == nil {
		return
	}
	if c.tx != nil {
		_ = c.tx.Rollback()
		c.tx = nil
	}
	if c.ownedDB != nil {
		_ = c.ownedDB.Close()
		c.ownedDB = nil
	}
	if c.lease != nil {
		_ = c.lease.Close()
		c.lease = nil
	}
	if c.releaseInMemory != nil {
		c.releaseInMemory()
		c.releaseInMemory = nil
	}
}

// openSessionExportUsageCache opens an existing compatible usage-cache-v24
// generation read-only and verifies that it is snapshot-consistent with tx.
// Returns nil whenever no usable cache exists or the cache has absorbed
// mutations newer than tx.
func (db *DB) openSessionExportUsageCache(
	ctx context.Context,
	tx *sql.Tx,
	databaseID string,
	pricingRows []export.EffectivePricingRow,
	pricingDigest string,
) *sessionExportUsageCache {
	if tx == nil || databaseID == "" || db.path == "" {
		return nil
	}
	txChangeRev, err := archiveJournalRevision(ctx, tx, archiveMetadataUsageChangeRevisionKey, "usage change")
	if err != nil || txChangeRev == 0 {
		return nil
	}
	txDeletionRev, err := archiveJournalRevision(ctx, tx, archiveMetadataSessionDeletionRevisionKey, "session deletion")
	if err != nil {
		return nil
	}

	var cacheDB *sql.DB
	var ownedDB *sql.DB
	var lease *flock.Flock
	var releaseInMemory func()
	cleanup := func() {
		if ownedDB != nil {
			_ = ownedDB.Close()
		}
		if lease != nil {
			_ = lease.Close()
		}
		if releaseInMemory != nil {
			releaseInMemory()
		}
	}

	if existing, rel, ok := db.usageCache.acquireExistingGeneration(databaseID); ok {
		cacheDB = existing.db
		releaseInMemory = rel
	} else {
		path := usageCacheGenerationPath(db.path, usageCacheFormatVersion, databaseID)
		probe := probeUsageCache(ctx, path)
		if probe.Err != nil || !probe.Exists || !probe.Compatible || probe.SourceDatabaseID != databaseID {
			return nil
		}
		// Hold a shared lease when the directory is writable so concurrent
		// retirement cannot unlink the generation while we read it. On a
		// read-only directory, skip the lease (nobody can unlink there anyway).
		if l, leaseErr := acquireUsageCacheLease(path); leaseErr == nil {
			lease = l
		}
		roDB, openErr := sql.Open(sqliteUsageDriverName, makeDSN(path, true))
		if openErr != nil {
			cleanup()
			return nil
		}
		roDB.SetMaxOpenConns(1)
		roDB.SetMaxIdleConns(1)
		ownedDB = roDB
		cacheDB = roDB
	}

	cacheTx, err := cacheDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		cleanup()
		return nil
	}
	failCleanup := func() {
		_ = cacheTx.Rollback()
		cleanup()
	}

	var cacheMutationRev, cacheDeletionRev int64
	if err := cacheTx.QueryRowContext(ctx, `
		SELECT
			CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER),
			CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER)`,
		usageCacheMetadataSourceMutation, usageCacheMetadataDeletionRevision,
	).Scan(&cacheMutationRev, &cacheDeletionRev); err != nil {
		failCleanup()
		return nil
	}
	// If the cache already reflects archive writes or deletions committed after
	// tx's snapshot, fall back to raw tx so strict snapshot isolation holds.
	if cacheMutationRev > txChangeRev || cacheDeletionRev > txDeletionRev {
		failCleanup()
		return nil
	}

	pricingIdentity := usagePricingIdentityWithDigest(pricingDigest)
	zoneID, zoneChangeRev, foundZone, err := selectSessionExportRollupZone(
		ctx, cacheTx, txChangeRev, pricingIdentity,
	)
	if err != nil || !foundZone {
		failCleanup()
		return nil
	}

	factsDirty := make(map[string]bool)
	rollupDirty := make(map[string]bool)
	archiveDirty := make(map[string]bool)

	if zoneChangeRev < txChangeRev {
		changed, err := loadSessionJournalChanges(
			ctx, tx, "usage_session_changes", "usage", zoneChangeRev, txChangeRev,
		)
		if err != nil {
			failCleanup()
			return nil
		}
		for _, id := range changed {
			archiveDirty[id] = true
			factsDirty[id] = true
			rollupDirty[id] = true
		}
	}
	if cacheDeletionRev < txDeletionRev {
		deleted, err := loadSessionExportDeletedSince(ctx, tx, cacheDeletionRev, txDeletionRev)
		if err != nil {
			failCleanup()
			return nil
		}
		for _, id := range deleted {
			archiveDirty[id] = true
			factsDirty[id] = true
			rollupDirty[id] = true
		}
	}
	invalidated, err := loadSessionExportInvalidatedRollups(ctx, cacheTx, zoneID)
	if err != nil {
		failCleanup()
		return nil
	}
	for _, id := range invalidated {
		rollupDirty[id] = true
	}

	if len(archiveDirty) > sessionExportMaxDirtyPropagation {
		failCleanup()
		return nil
	}
	if len(archiveDirty) > 0 {
		dirtyList := SortedKeys(archiveDirty)
		peers, err := findSessionExportDirtyClaudePeers(ctx, tx, cacheTx, dirtyList)
		if err != nil {
			failCleanup()
			return nil
		}
		for _, peerID := range peers {
			factsDirty[peerID] = true
			rollupDirty[peerID] = true
		}
	}

	var hasAnyExceptions bool
	if err := cacheTx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_rollup_exceptions LIMIT 1)`).Scan(&hasAnyExceptions); err != nil {
		failCleanup()
		return nil
	}

	resolver := export.NewPricingResolverWithDigest(pricingRows, pricingDigest)
	return &sessionExportUsageCache{
		tx:                cacheTx,
		ownedDB:           ownedDB,
		lease:             lease,
		releaseInMemory:   releaseInMemory,
		zoneID:            zoneID,
		zoneChangeRev:     zoneChangeRev,
		hasAnyExceptions:  hasAnyExceptions,
		factsDirty:        factsDirty,
		rollupDirty:       rollupDirty,
		pricingIdentities: newUsagePricingIdentities(resolver),
	}
}

func selectSessionExportRollupZone(
	ctx context.Context, cacheTx *sql.Tx, txChangeRev int64, pricingIdentity string,
) (int64, int64, bool, error) {
	rows, err := cacheTx.QueryContext(ctx, `
		SELECT id, change_revision, change_install_revision, change_pricing
		FROM usage_rollup_timezones
		WHERE change_revision IS NOT NULL AND change_revision <= ?
		ORDER BY (change_pricing = ?) DESC, change_revision DESC, id ASC`,
		txChangeRev, pricingIdentity,
	)
	if err != nil {
		return 0, 0, false, err
	}
	defer rows.Close()
	type candidate struct {
		id, changeRev, installRev int64
		pricing                   string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.changeRev, &c.installRev, &c.pricing); err != nil {
			return 0, 0, false, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, false, err
	}
	for _, c := range candidates {
		// Reject a zone that has installs written after its claim from an
		// archive revision beyond txChangeRev. Filtering install_revision >=
		// c.installRev uses index usage_rollup_installs_changes in O(log N).
		var ahead bool
		if err := cacheTx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM usage_rollup_installs
				WHERE timezone_id = ? AND install_revision >= ? AND source_change_revision > ?
			)`, c.id, c.installRev, txChangeRev,
		).Scan(&ahead); err != nil {
			return 0, 0, false, err
		}
		if ahead {
			continue
		}
		return c.id, c.changeRev, true, nil
	}
	return 0, 0, false, nil
}

func loadSessionExportDeletedSince(
	ctx context.Context, tx *sql.Tx, afterRev, throughRev int64,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT session_id FROM session_deletion_changes
		WHERE revision > ? AND revision <= ?`,
		afterRev, throughRev,
	)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

func loadSessionExportInvalidatedRollups(
	ctx context.Context, cacheTx *sql.Tx, zoneID int64,
) ([]string, error) {
	rows, err := cacheTx.QueryContext(ctx, `
		SELECT session_id FROM usage_rollup_invalidations
		WHERE timezone_id = ?`, zoneID,
	)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

func findSessionExportDirtyClaudePeers(
	ctx context.Context, archiveTx, cacheTx *sql.Tx, dirtyIDs []string,
) ([]string, error) {
	type claudePair struct{ msg, req string }
	pairSet := make(map[claudePair]struct{})

	// Collect Claude snapshot identities from dirty sessions in the archive.
	err := queryChunked(dirtyIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := archiveTx.QueryContext(ctx, `
			SELECT DISTINCT claude_message_id, claude_request_id
			FROM messages
			WHERE session_id IN `+placeholders+`
			  AND token_usage != '' AND model != '' AND model != '<synthetic>'
			  AND claude_message_id != ''`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var msg, req string
			if err := rows.Scan(&msg, &req); err != nil {
				return err
			}
			pairSet[claudePair{msg, req}] = struct{}{}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	// Also collect Claude snapshot identities previously cached for dirty/deleted sessions.
	err = queryChunked(dirtyIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := cacheTx.QueryContext(ctx, `
			SELECT DISTINCT f.claude_message_id, f.claude_request_id
			FROM usage_cached_sessions cs
			JOIN usage_facts f ON f.cached_session_id = cs.id
			WHERE cs.session_id IN `+placeholders+`
			  AND f.claude_message_id != ''`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var msg, req string
			if err := rows.Scan(&msg, &req); err != nil {
				return err
			}
			pairSet[claudePair{msg, req}] = struct{}{}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(pairSet) == 0 {
		return nil, nil
	}

	pairs := make([]claudePair, 0, len(pairSet))
	for p := range pairSet {
		pairs = append(pairs, p)
	}
	peerSet := make(map[string]struct{})
	const pairChunk = maxSQLVars / 2
	for i := 0; i < len(pairs); i += pairChunk {
		end := min(i+pairChunk, len(pairs))
		if err := func() error {
			tuples := make([]string, 0, end-i)
			args := make([]any, 0, (end-i)*2)
			for _, p := range pairs[i:end] {
				tuples = append(tuples, "(?, ?)")
				args = append(args, p.msg, p.req)
			}
			rows, err := cacheTx.QueryContext(ctx, `
				SELECT DISTINCT cs.session_id
				FROM usage_facts f
				JOIN usage_cached_sessions cs ON cs.id = f.cached_session_id
				WHERE f.claude_message_id != ''
				  AND (f.claude_message_id, f.claude_request_id) IN (VALUES `+strings.Join(tuples, ", ")+`)`,
				args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var sid string
				if err := rows.Scan(&sid); err != nil {
					return err
				}
				peerSet[sid] = struct{}{}
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	return SortedKeys(peerSet), nil
}

func (db *DB) attachSessionExportUsage(
	ctx context.Context, q sessionExportQuerier, rows []SessionSummaryRow,
) (*export.PricingBlock, error) {
	return db.attachSessionExportUsageWithCache(ctx, q, rows, nil)
}

func (db *DB) attachSessionExportUsageWithCache(
	ctx context.Context, q sessionExportQuerier, rows []SessionSummaryRow,
	txCache *sessionExportTxCache,
) (*export.PricingBlock, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	var pricingRows []export.EffectivePricingRow
	var pricingDigest string
	var err error
	if txCache != nil && txCache.pricingLoaded {
		pricingRows = txCache.pricingRows
		pricingDigest = txCache.pricingDigest
	} else {
		if tx, ok := q.(*sql.Tx); ok && txCache != nil && txCache.databaseID != "" {
			pricingRows, pricingDigest, err = db.snapshotPricing(ctx, tx, txCache.databaseID)
		} else {
			pricingRows, err = db.loadPricingMapFrom(ctx, q)
			if err == nil {
				pricingDigest, err = export.EffectivePricingDigest(pricingRows)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("loading pricing: %w", err)
		}
		if txCache != nil {
			txCache.pricingRows = pricingRows
			txCache.pricingDigest = pricingDigest
			txCache.pricingLoaded = true
		}
	}
	resolver := export.NewPricingResolverWithDigest(pricingRows, pricingDigest)
	var rateMemo *sessionExportRateMemo
	if txCache != nil {
		if txCache.rateMemo == nil {
			txCache.rateMemo = newSessionExportRateMemo(resolver)
		}
		rateMemo = txCache.rateMemo
	} else {
		rateMemo = newSessionExportRateMemo(resolver)
	}
	accum := make(map[string]*sessionExportUsageAccum)

	var usageCache *sessionExportUsageCache
	if txCache != nil {
		if !txCache.usageCacheTried {
			txCache.usageCacheTried = true
			if tx, ok := q.(*sql.Tx); ok && txCache.databaseID != "" {
				txCache.usageCache = db.openSessionExportUsageCache(
					ctx, tx, txCache.databaseID, pricingRows, pricingDigest,
				)
			}
		}
		usageCache = txCache.usageCache
	}

	var remaining []string
	if usageCache != nil {
		var err error
		if txCache != nil && txCache.bulkUsageCache != nil {
			remaining, err = usageCache.fillSessionExportUsageFromBulk(
				ctx, q, rows, txCache.bulkUsageCache, accum, resolver, rateMemo,
			)
		} else {
			remaining, err = usageCache.fillSessionExportUsage(
				ctx, q, rows, accum, resolver, rateMemo,
			)
		}
		if err != nil {
			return nil, err
		}
	} else {
		remaining = sessionExportIDs(rows)
	}

	if len(remaining) > 0 {
		remainingSet := make(map[string]struct{}, len(remaining))
		for _, id := range remaining {
			remainingSet[id] = struct{}{}
			if accum[id] == nil {
				accum[id] = newSessionExportUsageAccum()
			}
		}
		knownMeta := make(map[string]sessionExportUsageSessionMeta, len(remaining))
		for i := range rows {
			if _, ok := remainingSet[rows[i].ID]; !ok {
				continue
			}
			startedAt := ""
			if rows[i].StartedAt != nil {
				startedAt = *rows[i].StartedAt
			}
			knownMeta[rows[i].ID] = sessionExportUsageSessionMeta{
				agent:     rows[i].Agent,
				startedAt: startedAt,
			}
		}
		if err := forEachSessionUsageCreditWithMemo(
			ctx, q, remaining, knownMeta, resolver, rateMemo,
			func(credit sessionUsageCredit) error {
				a, ok := accum[credit.owner]
				if !ok {
					return nil
				}
				return a.add(credit)
			}); err != nil {
			return nil, err
		}
	}

	for i := range rows {
		if a, ok := accum[rows[i].ID]; ok {
			rows[i].ModelUsage = a.modelUsage()
		} else if rows[i].ModelUsage == nil {
			rows[i].ModelUsage = &SessionModelUsage{
				Models:  []string{},
				ByModel: map[string]SessionModelUsageBreakdown{},
			}
		}
	}
	block, err := resolver.BuildBlock()
	if err != nil {
		return nil, fmt.Errorf("building pricing block: %w", err)
	}
	return &block, nil
}

// fillSessionExportUsage populates accum and resolver from the usage cache:
// Tier 1 reads pre-priced usage_daily_rollups for clean, fresh, price-matched
// sessions; Tier 2 reads pre-parsed usage_facts for sessions whose facts are
// fresh but whose rollups are stale/exceptional/zero-token/authoritative.
// Returns the remaining session IDs that must fall back to raw archive queries.
func (c *sessionExportUsageCache) fillSessionExportUsage(
	ctx context.Context,
	archiveQ sessionExportQuerier,
	rows []SessionSummaryRow,
	accum map[string]*sessionExportUsageAccum,
	resolver *export.PricingResolver,
	rateMemo *sessionExportRateMemo,
) ([]string, error) {
	rowByID := make(map[string]*SessionSummaryRow, len(rows))
	cleanFactCandidates := make([]string, 0, len(rows))
	var fallbackIDs []string
	for i := range rows {
		r := &rows[i]
		rowByID[r.ID] = r
		if c.factsDirty[r.ID] {
			fallbackIDs = append(fallbackIDs, r.ID)
			continue
		}
		cleanFactCandidates = append(cleanFactCandidates, r.ID)
	}
	if len(cleanFactCandidates) == 0 {
		return fallbackIDs, nil
	}

	// SQLite triggers on usage_events record every insert/update/delete in
	// usage_session_changes, so sessions absent from factsDirty have unchanged
	// usage_events since zoneChangeRev.

	// Tier 1 candidates: cleanFactCandidates not in rollupDirty.
	rollupCandidates := make([]string, 0, len(cleanFactCandidates))
	for _, id := range cleanFactCandidates {
		if !c.rollupDirty[id] {
			rollupCandidates = append(rollupCandidates, id)
		}
	}

	// Load zero-token non-contributing fact adjustments for rollup candidates.
	// Un-deduped zero-token facts are subtracted directly in Tier 1 so giant
	// sessions with an occasional empty-usage message do not fall into Tier 2.
	zeroTokens, err := c.loadZeroTokenDataForSessions(ctx, rollupCandidates)
	if err != nil {
		return nil, err
	}

	// Load usage_rollup_installs and usage_daily_rollups in a single LEFT JOIN
	// per chunk so Tier 1 hits the cache once per page instead of twice.
	tier1Resolved := make(map[string]bool, len(rollupCandidates))
	bySession := make(map[string][]sessionExportDailyRollupRow, len(rollupCandidates))
	revertSet := make(map[string]bool)

	if len(rollupCandidates) > 0 {
		exceptionExpr := "0"
		if c.hasAnyExceptions {
			exceptionExpr = "EXISTS(SELECT 1 FROM usage_rollup_exceptions e WHERE e.rollup_install_id = i.id)"
		}
		err = queryChunked(rollupCandidates, func(chunk []string) error {
			placeholders, args := InPlaceholders(chunk)
			queryArgs := append([]any{c.zoneID}, args...)
			sqlRows, err := c.tx.QueryContext(ctx, `
				SELECT i.id, i.session_id, i.source_sync_marker, i.source_transcript_rev,
					i.has_authoritative, i.pricing_inputs, i.pricing_hash, `+exceptionExpr+`,
					r.reported_model, r.provider_id, r.rate_ok, r.rate_hash, r.pricing_timestamp,
					r.band_threshold, r.input_tokens, r.output_tokens, r.reasoning_tokens,
					r.cache_creation_tokens, r.cache_read_tokens, r.web_search_requests,
					r.estimated_cost_microdollars, r.computed_request_count,
					r.computed_aggregate_count, r.reported_count, r.base_request_count
				FROM usage_rollup_installs i
				LEFT JOIN usage_daily_rollups r ON r.rollup_install_id = i.id
				WHERE i.timezone_id = ? AND i.session_id IN `+placeholders,
				queryArgs...)
			if err != nil {
				return fmt.Errorf("reading cached rollups for export: %w", err)
			}
			defer sqlRows.Close()
			checkedInstall := make(map[int64]bool, len(chunk))
			for sqlRows.Next() {
				var installID int64
				var sessionID, syncMarker, transcriptRev string
				var pricingInputs, pricingHash string
				var hasAuthoritative, hasExceptions int
				var reportedModel, providerID, rateHash, pricingTS sql.NullString
				var rateOK, bandThreshold sql.NullInt64
				var inTok, outTok, reasonTok, crTok, rdTok, webSearch, costMicro sql.NullInt64
				var compReq, compAgg, repCnt, baseReq sql.NullInt64
				if err := sqlRows.Scan(
					&installID, &sessionID, &syncMarker, &transcriptRev,
					&hasAuthoritative, &pricingInputs, &pricingHash, &hasExceptions,
					&reportedModel, &providerID, &rateOK, &rateHash, &pricingTS,
					&bandThreshold, &inTok, &outTok, &reasonTok,
					&crTok, &rdTok, &webSearch, &costMicro,
					&compReq, &compAgg, &repCnt, &baseReq,
				); err != nil {
					return fmt.Errorf("scanning cached rollup for export: %w", err)
				}
				eligible, seenInstall := checkedInstall[installID]
				if !seenInstall {
					row := rowByID[sessionID]
					if row != nil && hasAuthoritative == 0 && hasExceptions == 0 && !zeroTokens.fallback[sessionID] &&
						syncMarker == row.syncMarker &&
						transcriptRev == row.TranscriptRevision {
						expectedHash, err := c.pricingIdentities.forEncoded(pricingInputs)
						if err != nil {
							return err
						}
						if pricingHash == expectedHash {
							eligible = true
							tier1Resolved[sessionID] = true
						}
					}
					checkedInstall[installID] = eligible
				}
				if !eligible || !reportedModel.Valid {
					continue
				}
				r := sessionExportDailyRollupRow{
					reportedModel:          reportedModel.String,
					providerID:             providerID.String,
					rateHash:               rateHash.String,
					pricingTimestamp:       pricingTS.String,
					rateOK:                 rateOK.Int64 != 0,
					bandThreshold:          int(bandThreshold.Int64),
					inputTokens:            inTok.Int64,
					outputTokens:           outTok.Int64,
					reasoningTokens:        reasonTok.Int64,
					cacheCreationTokens:    crTok.Int64,
					cacheReadTokens:        rdTok.Int64,
					webSearchRequests:      webSearch.Int64,
					costMicrodollars:       costMicro.Int64,
					computedRequestCount:   int(compReq.Int64),
					computedAggregateCount: int(compAgg.Int64),
					reportedCount:          int(repCnt.Int64),
					baseRequestCount:       int(baseReq.Int64),
				}
				if r.costMicrodollars < 0 || (!r.rateOK && r.reportedCount > 0 &&
					(r.computedRequestCount > 0 || r.computedAggregateCount > 0) &&
					r.webSearchRequests > 0) {
					revertSet[sessionID] = true
					continue
				}
				bySession[sessionID] = append(bySession[sessionID], r)
			}
			return sqlRows.Err()
		})
		if err != nil {
			return nil, err
		}
	}

	if len(bySession) > 0 || len(revertSet) > 0 {
		applyZeroTokenAdjustmentsToMap(bySession, zeroTokens.adjust, revertSet)
		for sid := range revertSet {
			delete(tier1Resolved, sid)
		}
		if rateMemo == nil {
			rateMemo = newSessionExportRateMemo(resolver)
		}
		rollupRates := make(map[sessionExportRollupRateKey]export.UsageRate, 64)
		for sid, sessionRows := range bySession {
			if revertSet[sid] {
				continue
			}
			row := rowByID[sid]
			if row == nil {
				continue
			}
			mu, err := applySessionDailyRollupRows(sessionRows, resolver, rateMemo, rollupRates, nil)
			if err != nil {
				return nil, err
			}
			row.ModelUsage = mu
		}
	}

	// Tier 2: sessions in cleanFactCandidates not resolved by Tier 1.
	tier2Candidates := make([]string, 0, len(cleanFactCandidates)-len(tier1Resolved))
	for _, id := range cleanFactCandidates {
		if !tier1Resolved[id] {
			tier2Candidates = append(tier2Candidates, id)
			if accum[id] == nil {
				accum[id] = newSessionExportUsageAccum()
			}
		}
	}
	if len(tier2Candidates) == 0 {
		return fallbackIDs, nil
	}

	tier2Fallback, err := c.fillFromCachedFacts(
		ctx, archiveQ, tier2Candidates, rowByID, accum, resolver, rateMemo,
	)
	if err != nil {
		return nil, err
	}
	fallbackIDs = append(fallbackIDs, tier2Fallback...)
	return fallbackIDs, nil
}

type sessionExportZeroTokenKey struct {
	model      string
	providerID string
}

type sessionExportZeroTokenCounts struct {
	req int
	agg int
}

type sessionExportZeroTokenData struct {
	adjust   map[string]map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts
	fallback map[string]bool
}

func scanSessionExportZeroTokenRows(rows *sql.Rows) (sessionExportZeroTokenData, error) {
	data := sessionExportZeroTokenData{
		adjust:   make(map[string]map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts),
		fallback: make(map[string]bool),
	}
	for rows.Next() {
		var sid, model, providerID string
		var reqScoped, hasDedup int
		if err := rows.Scan(&sid, &model, &providerID, &reqScoped, &hasDedup); err != nil {
			return data, err
		}
		if hasDedup != 0 {
			data.fallback[sid] = true
			continue
		}
		byModel := data.adjust[sid]
		if byModel == nil {
			byModel = make(map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts)
			data.adjust[sid] = byModel
		}
		k := sessionExportZeroTokenKey{model: model, providerID: providerID}
		cnt := byModel[k]
		if reqScoped != 0 {
			cnt.req++
		} else {
			cnt.agg++
		}
		byModel[k] = cnt
	}
	return data, rows.Err()
}

func (c *sessionExportUsageCache) loadZeroTokenDataForSessions(
	ctx context.Context, sessionIDs []string,
) (sessionExportZeroTokenData, error) {
	out := sessionExportZeroTokenData{
		adjust:   make(map[string]map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts),
		fallback: make(map[string]bool),
	}
	if len(sessionIDs) == 0 {
		return out, nil
	}
	err := queryChunked(sessionIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := c.tx.QueryContext(ctx, `
			SELECT cs.session_id, f.model, f.provider_id, f.request_scoped,
				(f.claude_message_id != '' OR f.source_uuid != '' OR f.usage_dedup_key != '')
			FROM usage_cached_sessions cs
			JOIN usage_facts f ON f.cached_session_id = cs.id
			WHERE cs.session_id IN `+placeholders+`
			  AND f.token_eligible = 1
			  AND f.reported_cost_microdollars IS NULL
			  AND f.input_tokens = 0 AND f.output_tokens = 0
			  AND f.reasoning_tokens = 0 AND f.cache_creation_tokens = 0
			  AND f.cache_read_tokens = 0 AND f.web_search_requests = 0`,
			args...)
		if err != nil {
			return fmt.Errorf("checking zero-token cached facts: %w", err)
		}
		defer rows.Close()
		part, err := scanSessionExportZeroTokenRows(rows)
		if err != nil {
			return err
		}
		for sid := range part.fallback {
			out.fallback[sid] = true
		}
		for sid, byModel := range part.adjust {
			dst := out.adjust[sid]
			if dst == nil {
				out.adjust[sid] = byModel
				continue
			}
			for k, cnt := range byModel {
				prev := dst[k]
				prev.req += cnt.req
				prev.agg += cnt.agg
				dst[k] = prev
			}
		}
		return nil
	})
	return out, err
}

func (c *sessionExportUsageCache) loadZeroTokenDataBulk(
	ctx context.Context,
) (sessionExportZeroTokenData, error) {
	rows, err := c.tx.QueryContext(ctx, `
		SELECT cs.session_id, f.model, f.provider_id, f.request_scoped,
			(f.claude_message_id != '' OR f.source_uuid != '' OR f.usage_dedup_key != '')
		FROM usage_facts f
		JOIN usage_cached_sessions cs ON cs.id = f.cached_session_id
		WHERE f.token_eligible = 1
		  AND f.reported_cost_microdollars IS NULL
		  AND f.input_tokens = 0 AND f.output_tokens = 0
		  AND f.reasoning_tokens = 0 AND f.cache_creation_tokens = 0
		  AND f.cache_read_tokens = 0 AND f.web_search_requests = 0`)
	if err != nil {
		return sessionExportZeroTokenData{}, fmt.Errorf("scanning zero-token cached facts: %w", err)
	}
	defer rows.Close()
	return scanSessionExportZeroTokenRows(rows)
}

func sessionExportDailyRollupHasTokens(r *sessionExportDailyRollupRow) bool {
	return r.inputTokens != 0 || r.outputTokens != 0 || r.reasoningTokens != 0 ||
		r.cacheCreationTokens != 0 || r.cacheReadTokens != 0 || r.webSearchRequests != 0
}

// applyZeroTokenAdjustments subtracts un-deduped zero-token fact counts from
// matching base-band rollup rows for one session. Pure zero-token rows are
// decremented first; rows carrying non-zero tokens retain at least one
// computed row unless covered by a reported row, so non-zero tokens are never
// dropped. Returns false when the session spans multiple rate_hash buckets or
// underflows and must fall back to Tier 2.
func applyZeroTokenAdjustments(
	sessionRows []sessionExportDailyRollupRow,
	byModel map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts,
) bool {
	for k, cnt := range byModel {
		reqLeft := cnt.req
		aggLeft := cnt.agg
		var seenRateHash string
		for i := range sessionRows {
			r := &sessionRows[i]
			if r.reportedModel != k.model || r.providerID != k.providerID || r.bandThreshold != -1 {
				continue
			}
			if seenRateHash == "" {
				seenRateHash = r.rateHash
			} else if r.rateHash != seenRateHash {
				return false
			}
		}
		if seenRateHash == "" {
			return false
		}
		// Pass 1: decrement pure zero-token rows first so zero-only models
		// drop cleanly without touching rows that also carry real tokens.
		for i := range sessionRows {
			r := &sessionRows[i]
			if r.reportedModel != k.model || r.providerID != k.providerID ||
				r.bandThreshold != -1 || r.reportedCount > 0 || sessionExportDailyRollupHasTokens(r) {
				continue
			}
			if reqLeft > 0 && r.computedRequestCount > 0 && r.baseRequestCount > 0 {
				sub := min(reqLeft, min(r.computedRequestCount, r.baseRequestCount))
				r.computedRequestCount -= sub
				r.baseRequestCount -= sub
				reqLeft -= sub
			}
			if aggLeft > 0 && r.computedAggregateCount > 0 {
				sub := min(aggLeft, r.computedAggregateCount)
				r.computedAggregateCount -= sub
				aggLeft -= sub
			}
		}
		// Pass 2: decrement mixed rows while preserving at least one computed
		// row whenever the row has non-zero tokens and no reported rows.
		if reqLeft > 0 || aggLeft > 0 {
			for i := range sessionRows {
				r := &sessionRows[i]
				if r.reportedModel != k.model || r.providerID != k.providerID || r.bandThreshold != -1 {
					continue
				}
				keepOne := r.reportedCount == 0 && sessionExportDailyRollupHasTokens(r)
				if reqLeft > 0 && r.computedRequestCount > 0 && r.baseRequestCount > 0 {
					avail := min(r.computedRequestCount, r.baseRequestCount)
					if keepOne && r.computedAggregateCount == 0 && avail > 0 {
						avail--
					}
					if avail > 0 {
						sub := min(reqLeft, avail)
						r.computedRequestCount -= sub
						r.baseRequestCount -= sub
						reqLeft -= sub
					}
				}
				if aggLeft > 0 && r.computedAggregateCount > 0 {
					avail := r.computedAggregateCount
					if keepOne && r.computedRequestCount == 0 && avail > 0 {
						avail--
					}
					if avail > 0 {
						sub := min(aggLeft, avail)
						r.computedAggregateCount -= sub
						aggLeft -= sub
					}
				}
			}
		}
		if reqLeft != 0 || aggLeft != 0 {
			return false
		}
	}
	return true
}

func applyZeroTokenAdjustmentsToMap(
	bySession map[string][]sessionExportDailyRollupRow,
	adjust map[string]map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts,
	revertSet map[string]bool,
) {
	for sid, byModel := range adjust {
		if revertSet[sid] {
			continue
		}
		sessionRows, ok := bySession[sid]
		if !ok {
			continue
		}
		if !applyZeroTokenAdjustments(sessionRows, byModel) {
			revertSet[sid] = true
			continue
		}
		bySession[sid] = sessionRows
	}
}

type sessionExportBulkInstall struct {
	syncMarker    string
	transcriptRev string
	rollupStart   int32
	rollupEnd     int32
}

type sessionExportBulkUsageCache struct {
	installsBySession map[string]sessionExportBulkInstall
	rollups           []sessionExportDailyRollupRow
	rateTimestamps    map[sessionExportRollupRateKey]string
	zeroTokens        sessionExportZeroTokenData
}

// loadBulkUsageCache sequentially preloads Tier 1 rollup metadata, daily rows,
// and zero-token adjustments from usage-cache-v24.db. Sessions that are dirty,
// authoritative, exceptional, or price-mismatched are skipped during scan so
// only Tier 1-eligible entries occupy memory. It uses only c.tx on the separate
// usage-cache database, so ExportAllSessionSummaries can run it concurrently
// alongside archive reads on sessions.db.
func (c *sessionExportUsageCache) loadBulkUsageCache(
	ctx context.Context,
) (*sessionExportBulkUsageCache, error) {
	bulk := &sessionExportBulkUsageCache{
		installsBySession: make(map[string]sessionExportBulkInstall, 32768),
		rollups:           make([]sessionExportDailyRollupRow, 0, 65536),
		rateTimestamps:    make(map[sessionExportRollupRateKey]string, 64),
	}
	var exceptionInstalls map[int64]bool
	if c.hasAnyExceptions {
		excRows, err := c.tx.QueryContext(ctx, `SELECT DISTINCT rollup_install_id FROM usage_rollup_exceptions`)
		if err != nil {
			return nil, fmt.Errorf("reading cached rollup exceptions: %w", err)
		}
		exceptionInstalls = make(map[int64]bool, 256)
		func() {
			defer excRows.Close()
			for excRows.Next() {
				var id int64
				if scanErr := excRows.Scan(&id); scanErr != nil {
					err = scanErr
					return
				}
				exceptionInstalls[id] = true
			}
			err = excRows.Err()
		}()
		if err != nil {
			return nil, fmt.Errorf("scanning cached rollup exceptions: %w", err)
		}
	}

	sqlRows, err := c.tx.QueryContext(ctx, `
		SELECT i.id, i.session_id, i.source_sync_marker, i.source_transcript_rev,
			i.has_authoritative, i.pricing_inputs, i.pricing_hash,
			r.reported_model, r.provider_id, r.rate_ok, r.rate_hash, r.pricing_timestamp,
			r.band_threshold, r.input_tokens, r.output_tokens, r.reasoning_tokens,
			r.cache_creation_tokens, r.cache_read_tokens, r.web_search_requests,
			r.estimated_cost_microdollars, r.computed_request_count,
			r.computed_aggregate_count, r.reported_count, r.base_request_count
		FROM usage_rollup_installs i
		LEFT JOIN usage_daily_rollups r ON r.rollup_install_id = i.id
		WHERE i.timezone_id = ?`, c.zoneID)
	if err != nil {
		return nil, fmt.Errorf("bulk reading cached rollups for export: %w", err)
	}
	func() {
		defer sqlRows.Close()
		internPool := make(map[string]string, 128)
		intern := func(s string) string {
			if s == "" {
				return ""
			}
			if v, ok := internPool[s]; ok {
				return v
			}
			internPool[s] = s
			return s
		}
		var lastInstallID int64 = -1
		var lastSessionID string
		var lastEligible bool
		var curInst sessionExportBulkInstall
		flush := func() {
			if lastInstallID >= 0 && lastEligible {
				curInst.rollupEnd = int32(len(bulk.rollups))
				bulk.installsBySession[lastSessionID] = curInst
			}
		}
		for sqlRows.Next() {
			var installID int64
			var sessionID, syncMarker, transcriptRev string
			var pricingInputs, pricingHash string
			var hasAuthoritative int
			var reportedModel, providerID, rateHash, pricingTS sql.NullString
			var rateOK, bandThreshold sql.NullInt64
			var inTok, outTok, reasonTok, crTok, rdTok, webSearch, costMicro sql.NullInt64
			var compReq, compAgg, repCnt, baseReq sql.NullInt64
			if scanErr := sqlRows.Scan(
				&installID, &sessionID, &syncMarker, &transcriptRev,
				&hasAuthoritative, &pricingInputs, &pricingHash,
				&reportedModel, &providerID, &rateOK, &rateHash, &pricingTS,
				&bandThreshold, &inTok, &outTok, &reasonTok,
				&crTok, &rdTok, &webSearch, &costMicro,
				&compReq, &compAgg, &repCnt, &baseReq,
			); scanErr != nil {
				err = scanErr
				return
			}
			if installID != lastInstallID {
				flush()
				lastInstallID = installID
				lastSessionID = sessionID
				lastEligible = false
				if hasAuthoritative == 0 && !exceptionInstalls[installID] &&
					!c.factsDirty[sessionID] && !c.rollupDirty[sessionID] {
					expectedHash, hashErr := c.pricingIdentities.forEncoded(pricingInputs)
					if hashErr != nil {
						err = hashErr
						return
					}
					if pricingHash == expectedHash {
						lastEligible = true
						curInst = sessionExportBulkInstall{
							syncMarker:    syncMarker,
							transcriptRev: transcriptRev,
							rollupStart:   int32(len(bulk.rollups)),
						}
					}
				}
			}
			if !lastEligible || !reportedModel.Valid {
				continue
			}
			rm := intern(reportedModel.String)
			pid := intern(providerID.String)
			rh := intern(rateHash.String)
			ts := ""
			if rh != "" {
				rk := sessionExportRollupRateKey{
					providerID:    pid,
					reportedModel: rm,
					rateHash:      rh,
				}
				if _, ok := bulk.rateTimestamps[rk]; !ok {
					bulk.rateTimestamps[rk] = pricingTS.String
				}
			} else {
				ts = pricingTS.String
			}
			bulk.rollups = append(bulk.rollups, sessionExportDailyRollupRow{
				reportedModel:          rm,
				providerID:             pid,
				rateHash:               rh,
				pricingTimestamp:       ts,
				rateOK:                 rateOK.Int64 != 0,
				bandThreshold:          int(bandThreshold.Int64),
				inputTokens:            inTok.Int64,
				outputTokens:           outTok.Int64,
				reasoningTokens:        reasonTok.Int64,
				cacheCreationTokens:    crTok.Int64,
				cacheReadTokens:        rdTok.Int64,
				webSearchRequests:      webSearch.Int64,
				costMicrodollars:       costMicro.Int64,
				computedRequestCount:   int(compReq.Int64),
				computedAggregateCount: int(compAgg.Int64),
				reportedCount:          int(repCnt.Int64),
				baseRequestCount:       int(baseReq.Int64),
			})
		}
		flush()
		err = sqlRows.Err()
	}()
	if err != nil {
		return nil, fmt.Errorf("bulk scanning cached rollups for export: %w", err)
	}

	bulk.zeroTokens, err = c.loadZeroTokenDataBulk(ctx)
	if err != nil {
		return nil, err
	}
	return bulk, nil
}

func (c *sessionExportUsageCache) fillSessionExportUsageFromBulk(
	ctx context.Context,
	archiveQ sessionExportQuerier,
	rows []SessionSummaryRow,
	bulk *sessionExportBulkUsageCache,
	accum map[string]*sessionExportUsageAccum,
	resolver *export.PricingResolver,
	rateMemo *sessionExportRateMemo,
) ([]string, error) {
	if rateMemo == nil {
		rateMemo = newSessionExportRateMemo(resolver)
	}
	rollupRates := make(map[sessionExportRollupRateKey]export.UsageRate, 64)
	var fallbackIDs []string
	var tier2Candidates []string
	var tier2RowByID map[string]*SessionSummaryRow
	addTier2 := func(r *SessionSummaryRow) {
		tier2Candidates = append(tier2Candidates, r.ID)
		if tier2RowByID == nil {
			tier2RowByID = make(map[string]*SessionSummaryRow, 64)
		}
		tier2RowByID[r.ID] = r
		if accum[r.ID] == nil {
			accum[r.ID] = newSessionExportUsageAccum()
		}
	}

	var scratch []sessionExportDailyRollupRow
	for i := range rows {
		r := &rows[i]
		if c.factsDirty[r.ID] {
			fallbackIDs = append(fallbackIDs, r.ID)
			continue
		}
		if c.rollupDirty[r.ID] || bulk.zeroTokens.fallback[r.ID] {
			addTier2(r)
			continue
		}
		inst, ok := bulk.installsBySession[r.ID]
		if !ok || inst.syncMarker != r.syncMarker || inst.transcriptRev != r.TranscriptRevision {
			addTier2(r)
			continue
		}
		rollups := bulk.rollups[inst.rollupStart:inst.rollupEnd]
		if len(rollups) == 0 {
			r.ModelUsage = &SessionModelUsage{
				Models:  []string{},
				ByModel: map[string]SessionModelUsageBreakdown{},
			}
			continue
		}
		reverted := false
		for j := range rollups {
			dr := &rollups[j]
			if dr.costMicrodollars < 0 || (!dr.rateOK && dr.reportedCount > 0 &&
				(dr.computedRequestCount > 0 || dr.computedAggregateCount > 0) &&
				dr.webSearchRequests > 0) {
				reverted = true
				break
			}
		}
		if reverted {
			addTier2(r)
			continue
		}
		if adj, hasZero := bulk.zeroTokens.adjust[r.ID]; hasZero {
			scratch = append(scratch[:0], rollups...)
			if !applyZeroTokenAdjustments(scratch, adj) {
				addTier2(r)
				continue
			}
			rollups = scratch
		}
		mu, err := applySessionDailyRollupRows(rollups, resolver, rateMemo, rollupRates, bulk.rateTimestamps)
		if err != nil {
			return nil, err
		}
		r.ModelUsage = mu
	}

	if len(tier2Candidates) == 0 {
		return fallbackIDs, nil
	}
	tier2Fallback, err := c.fillFromCachedFacts(
		ctx, archiveQ, tier2Candidates, tier2RowByID, accum, resolver, rateMemo,
	)
	if err != nil {
		return nil, err
	}
	fallbackIDs = append(fallbackIDs, tier2Fallback...)
	return fallbackIDs, nil
}

type sessionExportDailyRollupRow struct {
	reportedModel          string
	providerID             string
	rateHash               string
	pricingTimestamp       string
	rateOK                 bool
	bandThreshold          int
	inputTokens            int64
	outputTokens           int64
	reasoningTokens        int64
	cacheCreationTokens    int64
	cacheReadTokens        int64
	webSearchRequests      int64
	costMicrodollars       int64
	computedRequestCount   int
	computedAggregateCount int
	reportedCount          int
	baseRequestCount       int
}

type sessionExportRollupRateKey struct {
	providerID    string
	reportedModel string
	rateHash      string
}

func resolveSessionExportRollupRate(
	r *sessionExportDailyRollupRow,
	rateMemo *sessionExportRateMemo,
	rollupRates map[sessionExportRollupRateKey]export.UsageRate,
	rateTimestamps map[sessionExportRollupRateKey]string,
) (export.UsageRate, error) {
	if r.rateHash != "" {
		k := sessionExportRollupRateKey{
			providerID:    r.providerID,
			reportedModel: r.reportedModel,
			rateHash:      r.rateHash,
		}
		if rate, ok := rollupRates[k]; ok {
			return rate, rate.BilledErr
		}
		ts := r.pricingTimestamp
		if ts == "" && rateTimestamps != nil {
			ts = rateTimestamps[k]
		}
		rate, err := rateMemo.resolve(r.providerID, r.reportedModel, ts)
		rollupRates[k] = rate
		return rate, err
	}
	return rateMemo.resolve(r.providerID, r.reportedModel, r.pricingTimestamp)
}

// applySessionDailyRollupRows builds a SessionModelUsage directly from Tier 1
// daily rollup rows and records pricing provenance in resolver. A single-model
// fast path avoids intermediate per-session accumulator maps for the common case.
func applySessionDailyRollupRows(
	sessionRows []sessionExportDailyRollupRow,
	resolver *export.PricingResolver,
	rateMemo *sessionExportRateMemo,
	rollupRates map[sessionExportRollupRateKey]export.UsageRate,
	rateTimestamps map[sessionExportRollupRateKey]string,
) (*SessionModelUsage, error) {
	var (
		contributing bool
		allPriced    = true
		totalIn      int
		totalOut     int
		totalCR      int
		totalRD      int
		totalReason  int
		totalCost    money.Money

		firstModel     string
		firstComputed  bool
		firstReported  bool
		firstAllPriced = true
		byModel        map[string]*sessionExportModelUsageAccum
	)

	for i := range sessionRows {
		r := &sessionRows[i]
		computed := r.computedRequestCount > 0 || r.computedAggregateCount > 0
		reported := r.reportedCount > 0
		if !computed && !reported {
			continue
		}
		inTok := int(r.inputTokens)
		outTok := int(r.outputTokens)
		crTok := int(r.cacheCreationTokens)
		rdTok := int(r.cacheReadTokens)
		reasonTok := int(r.reasoningTokens)

		var rowCost money.Money
		addCost := r.rateOK || reported
		if addCost {
			rowCost = money.Money{Microdollars: r.costMicrodollars}
		}

		if !contributing {
			contributing = true
			firstModel = r.reportedModel
			totalIn = inTok
			totalOut = outTok
			totalCR = crTok
			totalRD = rdTok
			totalReason = reasonTok
			if addCost {
				totalCost = rowCost
			}
			if !r.rateOK && computed {
				allPriced = false
				firstAllPriced = false
			}
			firstComputed = computed
			firstReported = reported
		} else if byModel == nil && r.reportedModel == firstModel {
			totalIn += inTok
			totalOut += outTok
			totalCR += crTok
			totalRD += rdTok
			totalReason += reasonTok
			if addCost {
				var err error
				totalCost, err = money.Add(totalCost, rowCost)
				if err != nil {
					return nil, fmt.Errorf("summing session export cost: %w", err)
				}
			}
			if !r.rateOK && computed {
				allPriced = false
				firstAllPriced = false
			}
			if computed {
				firstComputed = true
			}
			if reported {
				firstReported = true
			}
		} else {
			if byModel == nil {
				byModel = make(map[string]*sessionExportModelUsageAccum, 4)
				byModel[firstModel] = &sessionExportModelUsageAccum{
					contributing:             true,
					inputTokens:              totalIn,
					outputTokens:             totalOut,
					cacheCreationInputTokens: totalCR,
					cacheReadInputTokens:     totalRD,
					reasoningTokens:          totalReason,
					cost:                     totalCost,
					allPriced:                firstAllPriced,
					computed:                 firstComputed,
					reported:                 firstReported,
				}
			}
			totalIn += inTok
			totalOut += outTok
			totalCR += crTok
			totalRD += rdTok
			totalReason += reasonTok
			ma := byModel[r.reportedModel]
			if ma == nil {
				ma = &sessionExportModelUsageAccum{allPriced: true}
				byModel[r.reportedModel] = ma
			}
			ma.contributing = true
			ma.inputTokens += inTok
			ma.outputTokens += outTok
			ma.cacheCreationInputTokens += crTok
			ma.cacheReadInputTokens += rdTok
			ma.reasoningTokens += reasonTok
			if reported {
				ma.reported = true
			}
			if computed {
				ma.computed = true
			}
			if !r.rateOK && computed {
				allPriced = false
				ma.allPriced = false
			}
			if addCost {
				var err error
				totalCost, err = money.Add(totalCost, rowCost)
				if err != nil {
					return nil, fmt.Errorf("summing session export cost: %w", err)
				}
				ma.cost, err = money.Add(ma.cost, rowCost)
				if err != nil {
					return nil, fmt.Errorf("summing session export model cost: %w", err)
				}
			}
		}

		rate, rateErr := resolveSessionExportRollupRate(r, rateMemo, rollupRates, rateTimestamps)
		if reported {
			resolver.RecordResolvedCounts(
				r.reportedModel, rate.CatalogModel, rate.Catalog,
				r.reportedCount, 0, 0, nil,
			)
		}
		if computed {
			if !rate.Catalog.OK {
				resolver.RecordResolvedComputed(r.reportedModel, rate.CatalogModel, rate.Catalog)
			} else {
				if rateErr != nil {
					return nil, rateErr
				}
				var bandPtr *int
				reqCount := r.computedRequestCount
				if r.bandThreshold >= 0 {
					b := r.bandThreshold
					bandPtr = &b
				} else {
					reqCount = r.baseRequestCount
				}
				resolver.RecordResolvedCounts(
					r.reportedModel, rate.BilledModel, rate.Billed,
					0, reqCount, r.computedAggregateCount, bandPtr,
				)
			}
		}
	}

	if !contributing {
		return &SessionModelUsage{
			Models:  []string{},
			ByModel: map[string]SessionModelUsageBreakdown{},
		}, nil
	}
	if byModel == nil {
		hasCost := allPriced
		return &SessionModelUsage{
			Models:                   []string{firstModel},
			InputTokens:              totalIn,
			OutputTokens:             totalOut,
			CacheCreationInputTokens: totalCR,
			CacheReadInputTokens:     totalRD,
			ReasoningTokens:          totalReason,
			Cost:                     totalCost,
			HasCost:                  hasCost,
			ByModel: map[string]SessionModelUsageBreakdown{
				firstModel: {
					Model:                    firstModel,
					InputTokens:              totalIn,
					OutputTokens:             totalOut,
					CacheCreationInputTokens: totalCR,
					CacheReadInputTokens:     totalRD,
					ReasoningTokens:          totalReason,
					Cost:                     totalCost,
					HasCost:                  firstAllPriced,
					CostSource:               sessionExportCostSource(firstComputed, firstReported),
				},
			},
		}, nil
	}
	models := make([]string, 0, len(byModel))
	for m := range byModel {
		models = append(models, m)
	}
	slices.Sort(models)
	return &SessionModelUsage{
		Models:                   models,
		InputTokens:              totalIn,
		OutputTokens:             totalOut,
		CacheCreationInputTokens: totalCR,
		CacheReadInputTokens:     totalRD,
		ReasoningTokens:          totalReason,
		Cost:                     totalCost,
		HasCost:                  allPriced,
		ByModel:                  sessionExportModelUsageBreakdowns(byModel),
	}, nil
}

// fillFromCachedFacts computes exact session export usage from pre-parsed
// usage_facts in the usage cache for sessions whose cached facts match the
// archive snapshot. Returns any sessions not cached or mismatched.
func (c *sessionExportUsageCache) fillFromCachedFacts(
	ctx context.Context,
	archiveQ sessionExportQuerier,
	candidateIDs []string,
	rowByID map[string]*SessionSummaryRow,
	accum map[string]*sessionExportUsageAccum,
	resolver *export.PricingResolver,
	rateMemo *sessionExportRateMemo,
) ([]string, error) {
	cachedIDBySession := make(map[string]int64, len(candidateIDs))
	freshIDs := make([]string, 0, len(candidateIDs))
	var fallbackIDs []string

	err := queryChunked(candidateIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := c.tx.QueryContext(ctx, `
			SELECT id, session_id, source_sync_marker, source_transcript_rev
			FROM usage_cached_sessions
			WHERE session_id IN `+placeholders, args...)
		if err != nil {
			return fmt.Errorf("reading cached sessions for export facts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var cachedID int64
			var sessionID, syncMarker, transcriptRev string
			if err := rows.Scan(&cachedID, &sessionID, &syncMarker, &transcriptRev); err != nil {
				return err
			}
			row := rowByID[sessionID]
			if row != nil && syncMarker == row.syncMarker &&
				transcriptRev == row.TranscriptRevision {
				cachedIDBySession[sessionID] = cachedID
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	freshCachedIDs := make([]int64, 0, len(cachedIDBySession))
	freshCachedSet := make(map[int64]bool, len(cachedIDBySession))
	for _, id := range candidateIDs {
		if cid, ok := cachedIDBySession[id]; ok {
			freshIDs = append(freshIDs, id)
			freshCachedIDs = append(freshCachedIDs, cid)
			freshCachedSet[cid] = true
		} else {
			fallbackIDs = append(fallbackIDs, id)
		}
	}
	if len(freshIDs) == 0 {
		return fallbackIDs, nil
	}

	type cachedFactRow struct {
		cachedSessionID       int64
		sessionID             string
		agent                 string
		source                string
		messageOrdinal        sql.NullInt64
		ts                    string
		pricingTS             string
		model                 string
		providerID            string
		inputTokens           int
		outputTokens          int
		reasoningTokens       int
		cacheCreationTokens   int
		cacheCreation1hTokens int
		cacheReadTokens       int
		webSearchRequests     int
		cost                  sql.NullInt64
		costSource            string
		costStatus            string
		requestScoped         bool
		claudeMessageID       string
		claudeRequestID       string
		sourceUUID            string
		usageDedupKey         string
	}

	var factRows []cachedFactRow
	for start := 0; start < len(freshCachedIDs); start += maxSQLVars {
		end := min(start+maxSQLVars, len(freshCachedIDs))
		chunk := freshCachedIDs[start:end]
		if err := func() error {
			placeholders := make([]string, len(chunk))
			args := make([]any, len(chunk))
			for i, id := range chunk {
				placeholders[i] = "?"
				args[i] = id
			}
			rows, err := c.tx.QueryContext(ctx, `
				SELECT cs.id, cs.session_id, f.source, f.message_ordinal,
					f.raw_timestamp, f.uses_session_start, f.model, f.provider_id,
					f.input_tokens, f.output_tokens, f.reasoning_tokens,
					f.cache_creation_tokens, f.cache_creation_1h_tokens,
					f.cache_read_tokens, f.web_search_requests,
					f.reported_cost_microdollars, f.cost_source, f.cost_status,
					f.request_scoped, f.claude_message_id, f.claude_request_id,
					f.source_uuid, f.usage_dedup_key
				FROM usage_cached_sessions cs
				JOIN usage_facts f ON f.cached_session_id = cs.id
				WHERE cs.id IN (`+strings.Join(placeholders, ",")+`)
				  AND f.token_eligible = 1`, args...)
			if err != nil {
				return fmt.Errorf("reading cached facts for export: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var f cachedFactRow
				var usesStart, reqScoped int
				if err := rows.Scan(
					&f.cachedSessionID, &f.sessionID, &f.source, &f.messageOrdinal,
					&f.pricingTS, &usesStart, &f.model, &f.providerID,
					&f.inputTokens, &f.outputTokens, &f.reasoningTokens,
					&f.cacheCreationTokens, &f.cacheCreation1hTokens,
					&f.cacheReadTokens, &f.webSearchRequests,
					&f.cost, &f.costSource, &f.costStatus,
					&reqScoped, &f.claudeMessageID, &f.claudeRequestID,
					&f.sourceUUID, &f.usageDedupKey,
				); err != nil {
					return fmt.Errorf("scanning cached fact for export: %w", err)
				}
				f.requestScoped = reqScoped != 0
				f.ts = f.pricingTS
				if row := rowByID[f.sessionID]; row != nil {
					f.agent = row.Agent
					if usesStart != 0 && row.StartedAt != nil {
						f.ts = *row.StartedAt
					}
				}
				factRows = append(factRows, f)
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}

	// Sort candidate facts in the same order as sessionExportUsageQuery:
	// (session_id ASC, ts ASC, COALESCE(message_ordinal, -1) ASC).
	slices.SortStableFunc(factRows, func(a, b cachedFactRow) int {
		if d := cmp.Compare(a.sessionID, b.sessionID); d != 0 {
			return d
		}
		if d := cmp.Compare(a.ts, b.ts); d != 0 {
			return d
		}
		ao, bo := int64(-1), int64(-1)
		if a.messageOrdinal.Valid {
			ao = a.messageOrdinal.Int64
		}
		if b.messageOrdinal.Valid {
			bo = b.messageOrdinal.Int64
		}
		return cmp.Compare(ao, bo)
	})

	// Load Claude snapshot peers from usage_facts for any Claude facts.
	type claudePair struct{ msg, req string }
	pairSet := make(map[claudePair]struct{})
	for i := range factRows {
		if factRows[i].claudeMessageID != "" {
			pairSet[claudePair{factRows[i].claudeMessageID, factRows[i].claudeRequestID}] = struct{}{}
		}
	}
	if len(pairSet) > 0 {
		pairs := make([]claudePair, 0, len(pairSet))
		for p := range pairSet {
			pairs = append(pairs, p)
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].msg != pairs[j].msg {
				return pairs[i].msg < pairs[j].msg
			}
			return pairs[i].req < pairs[j].req
		})
		var peerRows []cachedFactRow
		peerUsesStart := make([]bool, 0)
		peerSessionSet := make(map[string]struct{})
		const pairChunk = maxSQLVars / 2
		for i := 0; i < len(pairs); i += pairChunk {
			end := min(i+pairChunk, len(pairs))
			if err := func() error {
				tuples := make([]string, 0, end-i)
				args := make([]any, 0, (end-i)*2)
				for _, p := range pairs[i:end] {
					tuples = append(tuples, "(?, ?)")
					args = append(args, p.msg, p.req)
				}
				rows, err := c.tx.QueryContext(ctx, `
					SELECT cs.id, cs.session_id, f.source, f.message_ordinal,
						f.raw_timestamp, f.uses_session_start, f.model, f.provider_id,
						f.input_tokens, f.output_tokens, f.reasoning_tokens,
						f.cache_creation_tokens, f.cache_creation_1h_tokens,
						f.cache_read_tokens, f.web_search_requests,
						f.reported_cost_microdollars, f.cost_source, f.cost_status,
						f.request_scoped, f.claude_message_id, f.claude_request_id,
						f.source_uuid, f.usage_dedup_key
					FROM usage_facts f
					JOIN usage_cached_sessions cs ON cs.id = f.cached_session_id
					WHERE f.claude_message_id != ''
					  AND f.token_eligible = 1 AND f.source = 'message'
					  AND (f.claude_message_id, f.claude_request_id) IN (VALUES `+strings.Join(tuples, ", ")+`)`,
					args...)
				if err != nil {
					return fmt.Errorf("reading cached Claude snapshot peers for export: %w", err)
				}
				defer rows.Close()
				for rows.Next() {
					var f cachedFactRow
					var usesStart, reqScoped int
					if err := rows.Scan(
						&f.cachedSessionID, &f.sessionID, &f.source, &f.messageOrdinal,
						&f.pricingTS, &usesStart, &f.model, &f.providerID,
						&f.inputTokens, &f.outputTokens, &f.reasoningTokens,
						&f.cacheCreationTokens, &f.cacheCreation1hTokens,
						&f.cacheReadTokens, &f.webSearchRequests,
						&f.cost, &f.costSource, &f.costStatus,
						&reqScoped, &f.claudeMessageID, &f.claudeRequestID,
						&f.sourceUUID, &f.usageDedupKey,
					); err != nil {
						return fmt.Errorf("scanning cached Claude snapshot peer for export: %w", err)
					}
					if freshCachedSet[f.cachedSessionID] {
						continue
					}
					f.requestScoped = reqScoped != 0
					f.ts = f.pricingTS
					peerRows = append(peerRows, f)
					peerUsesStart = append(peerUsesStart, usesStart != 0)
					peerSessionSet[f.sessionID] = struct{}{}
				}
				return rows.Err()
			}(); err != nil {
				return nil, err
			}
		}
		if len(peerRows) > 0 {
			peerMeta, err := loadSessionExportUsageSessionMeta(ctx, archiveQ, SortedKeys(peerSessionSet))
			if err != nil {
				return nil, err
			}
			livePeers := peerRows[:0]
			for i := range peerRows {
				m, ok := peerMeta[peerRows[i].sessionID]
				if !ok {
					continue
				}
				peerRows[i].agent = m.agent
				if peerUsesStart[i] {
					peerRows[i].ts = m.startedAt
				}
				livePeers = append(livePeers, peerRows[i])
			}
			peerRows = livePeers
		}
		slices.SortStableFunc(peerRows, func(a, b cachedFactRow) int {
			if d := cmp.Compare(a.sessionID, b.sessionID); d != 0 {
				return d
			}
			if d := cmp.Compare(a.ts, b.ts); d != 0 {
				return d
			}
			ao, bo := int64(-1), int64(-1)
			if a.messageOrdinal.Valid {
				ao = a.messageOrdinal.Int64
			}
			if b.messageOrdinal.Valid {
				bo = b.messageOrdinal.Int64
			}
			return cmp.Compare(ao, bo)
		})
		factRows = append(factRows, peerRows...)
	}

	snapshotRows := make([]activity.UsageRow, len(factRows))
	for i := range factRows {
		f := &factRows[i]
		ordinal := int64(-1)
		if f.messageOrdinal.Valid {
			ordinal = f.messageOrdinal.Int64
		}
		snapshotRows[i] = activity.UsageRow{
			SessionID:         f.sessionID,
			Timestamp:         f.ts,
			MessageOrdinal:    ordinal,
			OutputTokens:      f.outputTokens,
			WebSearchRequests: f.webSearchRequests,
			ClaudeMessageID:   f.claudeMessageID,
			ClaudeRequestID:   f.claudeRequestID,
		}
	}
	snapshotMask, snapshotAttribution, snapshotWebSearches := activity.ClaudeSnapshotSurvivorSelection(snapshotRows)
	seen := make(map[string]map[activity.UsageDedupToken]struct{}, len(freshIDs))
	for _, id := range freshIDs {
		seen[id] = make(map[activity.UsageDedupToken]struct{})
	}
	if rateMemo == nil {
		rateMemo = newSessionExportRateMemo(resolver)
	}
	for i := range factRows {
		if !snapshotMask[i] {
			continue
		}
		owner := snapshotAttribution[i]
		ownerSeen, ok := seen[owner]
		if !ok {
			continue
		}
		f := &factRows[i]
		ident := activity.UsageIdentity{
			UsageSource:     f.source,
			Agent:           f.agent,
			ClaudeMessageID: f.claudeMessageID,
			ClaudeRequestID: f.claudeRequestID,
			SourceUUID:      f.sourceUUID,
			UsageDedupKey:   f.usageDedupKey,
		}
		if !activity.KeepSessionUsageRow(ownerSeen, ident) {
			continue
		}
		credit := sessionUsageCredit{
			owner:                    owner,
			row:                      usageScanRow{sessionID: f.sessionID, messageOrdinal: f.messageOrdinal, model: f.model},
			inputTokens:              f.inputTokens,
			outputTokens:             f.outputTokens,
			cacheCreationInputTokens: f.cacheCreationTokens,
			cacheReadInputTokens:     f.cacheReadTokens,
			reasoningTokens:          f.reasoningTokens,
		}
		cost := f.cost
		if f.costSource == CopilotReportedCostSource && cost.Valid {
			credit.authoritative = &money.Money{Microdollars: cost.Int64}
			cost = sql.NullInt64{}
			resolver.RecordUnattributedReported()
		}
		var priceErr error
		credit.cost, credit.priced, credit.contributes, credit.reported, priceErr = priceSessionExportTokens(
			f.providerID, f.model, f.pricingTS,
			f.inputTokens, f.outputTokens, f.reasoningTokens,
			f.cacheCreationTokens, f.cacheCreation1hTokens, f.cacheReadTokens,
			snapshotWebSearches[i], f.requestScoped,
			cost, f.costStatus, resolver, rateMemo,
		)
		if priceErr != nil {
			return nil, priceErr
		}
		if a := accum[owner]; a != nil {
			if err := a.add(credit); err != nil {
				return nil, err
			}
		}
	}
	return fallbackIDs, nil
}

// sessionExportRateMemo caches resolved catalog and billed rates across usage
// rows within one export page or transaction using PricingResolver.PriceChanges
// intervals so timestamp-dependent GenAI and Kimi rules remain exact.
type sessionExportRateMemo struct {
	resolver   *export.PricingResolver
	hasChanges bool
	changes    []time.Time
	minBound   time.Time
	maxBound   time.Time
	byInterval map[sessionExportRateKey]export.UsageRate
	byRawTS    map[sessionExportRawRateKey]export.UsageRate
}

type sessionExportRateKey struct {
	providerID string
	model      string
	interval   int
}

type sessionExportRawRateKey struct {
	providerID string
	model      string
	pricingTS  string
}

func newSessionExportRateMemo(resolver *export.PricingResolver) *sessionExportRateMemo {
	return &sessionExportRateMemo{
		resolver:   resolver,
		byInterval: make(map[sessionExportRateKey]export.UsageRate, 32),
		byRawTS:    make(map[sessionExportRawRateKey]export.UsageRate, 32),
	}
}

func (m *sessionExportRateMemo) resolve(
	providerID, model, pricingTS string,
) (export.UsageRate, error) {
	if pricingTS == "" {
		k := sessionExportRateKey{providerID: providerID, model: model, interval: -1}
		if rate, ok := m.byInterval[k]; ok {
			return rate, rate.BilledErr
		}
		rate := m.resolver.UsageRateAt(providerID, model, time.Time{})
		m.byInterval[k] = rate
		return rate, rate.BilledErr
	}
	ts := usagePricingTimestamp(pricingTS)
	if ts.IsZero() {
		k := sessionExportRateKey{providerID: providerID, model: model, interval: -1}
		if rate, ok := m.byInterval[k]; ok {
			return rate, rate.BilledErr
		}
		rate := m.resolver.UsageRateAt(providerID, model, time.Time{})
		m.byInterval[k] = rate
		return rate, rate.BilledErr
	}
	// Lazily initialize a 1-year window of PriceChanges centered around the first
	// observed timestamp and expand up to 5 years when older/newer rows arrive.
	const maxRateWindowSpan = 5 * 365 * 24 * time.Hour
	if !m.hasChanges {
		m.minBound = ts.Add(-180 * 24 * time.Hour)
		m.maxBound = ts.Add(180 * 24 * time.Hour)
		m.changes = m.resolver.PriceChanges(m.minBound, m.maxBound)
		m.hasChanges = true
	} else if ts.Before(m.minBound) || !ts.Before(m.maxBound) {
		newMin := m.minBound
		newMax := m.maxBound
		if ts.Before(newMin) {
			newMin = ts.Add(-180 * 24 * time.Hour)
		}
		if !ts.Before(newMax) {
			newMax = ts.Add(180 * 24 * time.Hour)
		}
		if newMax.Sub(newMin) <= maxRateWindowSpan {
			m.minBound = newMin
			m.maxBound = newMax
			m.changes = m.resolver.PriceChanges(m.minBound, m.maxBound)
			for k := range m.byInterval {
				if k.interval >= 0 {
					delete(m.byInterval, k)
				}
			}
		}
	}
	if !ts.Before(m.minBound) && ts.Before(m.maxBound) {
		idx := sort.Search(len(m.changes), func(i int) bool {
			return ts.Before(m.changes[i])
		})
		k := sessionExportRateKey{providerID: providerID, model: model, interval: idx}
		if rate, ok := m.byInterval[k]; ok {
			return rate, rate.BilledErr
		}
		rate := m.resolver.UsageRateAt(providerID, model, ts)
		m.byInterval[k] = rate
		return rate, rate.BilledErr
	}
	rk := sessionExportRawRateKey{providerID: providerID, model: model, pricingTS: pricingTS}
	if rate, ok := m.byRawTS[rk]; ok {
		return rate, rate.BilledErr
	}
	rate := m.resolver.UsageRateAt(providerID, model, ts)
	m.byRawTS[rk] = rate
	return rate, rate.BilledErr
}

// priceSessionExportTokens mirrors sessionRowCostWithWebSearchRequests using a
// shared rate memo so repeated rows do not re-run catalog/GenAI resolution.
func priceSessionExportTokens(
	providerID, model, pricingTS string,
	inTok, outTok, reasoningTok, crTok, cr1hTok, rdTok, webSearches int,
	requestScoped bool,
	reportedCost sql.NullInt64, costStatus string,
	resolver *export.PricingResolver, rateMemo *sessionExportRateMemo,
) (cost money.Money, priced, contributes, reported bool, err error) {
	rate, err := rateMemo.resolve(providerID, model, pricingTS)
	if reportedCost.Valid {
		reportedCost = ReportedCostForPricing(reportedCost, costStatus, func() bool {
			return rate.Catalog.OK
		})
	}
	if reportedCost.Valid {
		resolver.RecordResolvedReported(model, rate.CatalogModel, rate.Catalog)
		return money.Money{Microdollars: reportedCost.Int64}, true, true, true, nil
	}
	if !activity.UsageDataContributes(
		false, inTok, outTok, reasoningTok, crTok, rdTok, webSearches,
	) {
		return money.Money{}, true, false, false, nil
	}
	if !rate.Catalog.OK {
		resolver.RecordResolvedComputed(model, rate.CatalogModel, rate.Catalog)
		fee, feeErr := export.WebSearchFee(webSearches)
		if feeErr != nil {
			return money.Money{}, false, false, false, feeErr
		}
		return fee, false, true, false, nil
	}
	if err != nil {
		return money.Money{}, false, false, false, err
	}
	cost, err = rate.Billed.Rates.CostForTokensScoped(
		requestScoped,
		inTok, outTok, reasoningTok, crTok, cr1hTok, rdTok,
	)
	if err != nil {
		return money.Money{}, false, false, false,
			fmt.Errorf("pricing session usage for model %q: %w", model, err)
	}
	cost, err = export.AddWebSearchFee(cost, webSearches)
	if err != nil {
		return money.Money{}, false, false, false,
			fmt.Errorf("pricing session usage for model %q: %w", model, err)
	}
	RecordComputedUsagePricing(
		resolver,
		model,
		rate.BilledModel,
		rate.Billed,
		requestScoped,
		inTok,
		crTok,
		rdTok,
	)
	return cost, true, true, false, nil
}

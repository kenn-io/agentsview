package exportdb

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/gofrs/flock"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

const (
	sessionExportMaxDirtyPropagation = 4096
	sessionExportRawFallbackBatch    = 250
)

// sessionExportUsageCache holds a read-only snapshot of an existing persistent
// usage cache (usage-cache-v24) verified against the export's archive read
// transaction. It never creates or modifies files on disk.
type sessionExportUsageCache struct {
	tx                *sql.Tx
	ownedDB           *sql.DB
	lease             *flock.Flock
	releaseInMemory   func()
	zoneID            int64
	hasAnyExceptions  bool
	zoneSessions      int // installs in the rollup zone, one per cached session
	dirty             map[string]bool
	pricingIdentities *usagedb.UsagePricingIdentities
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

// sessionExportUsageCachePin is a read snapshot of usage-cache-v24 taken
// before the export's archive transaction. The daemon commits archive writes
// before advancing the cache, so an archive snapshot taken after this pin has
// absorbed every mutation and deletion revision the pinned cache reflects.
type sessionExportUsageCachePin struct {
	tx               *sql.Tx
	ownedDB          *sql.DB
	lease            *flock.Flock
	releaseInMemory  func()
	databaseID       string
	mutationRevision int64
	deletionRevision int64
}

func (p *sessionExportUsageCachePin) close() {
	if p == nil {
		return
	}
	if p.tx != nil {
		_ = p.tx.Rollback()
		p.tx = nil
	}
	if p.ownedDB != nil {
		_ = p.ownedDB.Close()
		p.ownedDB = nil
	}
	if p.lease != nil {
		_ = p.lease.Close()
		p.lease = nil
	}
	if p.releaseInMemory != nil {
		p.releaseInMemory()
		p.releaseInMemory = nil
	}
}

// beginSessionExportSnapshot pins the usage cache, then starts the archive
// read transaction, so a live daemon advancing the cache between the two
// cannot push the cache ahead of the archive snapshot. The pin is nil when the
// export reports no usage or no compatible cache exists.
func (store *Export) beginSessionExportSnapshot(
	ctx context.Context, withUsage bool,
) (*sql.Tx, *sessionExportUsageCachePin, error) {
	var pin *sessionExportUsageCachePin
	if withUsage && store.Path() != "" {
		// A missing id fails the export inside the archive transaction; here
		// it only means there is no cache to pin.
		if id, err := db.SessionExportMetadataValue(
			ctx, store.Reader(), db.ArchiveMetadataDatabaseIDKey, db.ErrDatabaseIDMissing, "database id",
		); err == nil {
			pin = store.pinSessionExportUsageCache(ctx, id)
		}
	}
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		pin.close()
		return nil, nil, err
	}
	return tx, pin, nil
}

// pinSessionExportUsageCache opens an existing compatible usage-cache-v24
// generation read-only and starts its read snapshot by reading its revisions.
// It returns nil whenever no usable cache exists. It never creates or
// modifies files on disk.
func (store *Export) pinSessionExportUsageCache(
	ctx context.Context, databaseID string,
) *sessionExportUsageCachePin {
	pin := &sessionExportUsageCachePin{databaseID: databaseID}
	var cacheDB *sql.DB
	if existing, rel, ok := store.UsageCache.AcquireExistingGeneration(databaseID); ok {
		cacheDB = existing.DB
		pin.releaseInMemory = rel
	} else {
		path := usagedb.UsageCacheGenerationPath(store.Path(), usagedb.UsageCacheFormatVersion, databaseID)
		probe := usagedb.ProbeUsageCache(ctx, path)
		if probe.Err != nil || !probe.Exists || !probe.Compatible || probe.SourceDatabaseID != databaseID {
			return nil
		}
		// Hold a shared lease when the directory is writable so concurrent
		// retirement cannot unlink the generation while we read it. On a
		// read-only directory, skip the lease (nobody can unlink there anyway).
		if l, leaseErr := usagedb.AcquireUsageCacheLease(path); leaseErr == nil {
			pin.lease = l
		}
		roDB, openErr := sql.Open(db.SQLiteUsageDriverName, db.MakeDSN(path, true))
		if openErr != nil {
			pin.close()
			return nil
		}
		roDB.SetMaxOpenConns(1)
		roDB.SetMaxIdleConns(1)
		pin.ownedDB = roDB
		cacheDB = roDB
	}

	cacheTx, err := cacheDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		pin.close()
		return nil
	}
	pin.tx = cacheTx
	// SQLite starts a deferred read snapshot at the first SELECT, so this
	// query is what pins the cache ahead of the archive transaction.
	var sourceDatabaseID string
	if err := cacheTx.QueryRowContext(ctx, `
		SELECT
			CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER),
			CAST((SELECT value FROM usage_cache_metadata WHERE key = ?) AS INTEGER),
			COALESCE((SELECT value FROM usage_cache_metadata WHERE key = ?), '')`,
		usagedb.UsageCacheMetadataSourceMutation, usagedb.UsageCacheMetadataDeletionRevision,
		usagedb.UsageCacheMetadataSourceDatabaseID,
	).Scan(&pin.mutationRevision, &pin.deletionRevision, &sourceDatabaseID); err != nil ||
		sourceDatabaseID != databaseID {
		pin.close()
		return nil
	}
	return pin
}

// openSessionExportUsageCache verifies that pin is snapshot-consistent with tx
// and takes ownership of it. Returns nil (closing pin) whenever the cache
// belongs to another database or has absorbed mutations newer than tx.
func (store *Export) openSessionExportUsageCache(
	ctx context.Context,
	tx *sql.Tx,
	pin *sessionExportUsageCachePin,
	databaseID string,
	pricingRows []export.EffectivePricingRow,
	pricingDigest string,
) *sessionExportUsageCache {
	if pin == nil {
		return nil
	}
	if tx == nil || databaseID == "" || pin.databaseID != databaseID {
		pin.close()
		return nil
	}
	cacheTx := pin.tx
	failCleanup := pin.close
	txChangeRev, err := db.ArchiveJournalRevision(ctx, tx, db.ArchiveMetadataUsageChangeRevisionKey, "usage change")
	if err != nil || txChangeRev == 0 {
		failCleanup()
		return nil
	}
	txDeletionRev, err := db.ArchiveJournalRevision(ctx, tx, db.ArchiveMetadataSessionDeletionRevisionKey, "session deletion")
	if err != nil {
		failCleanup()
		return nil
	}
	cacheMutationRev, cacheDeletionRev := pin.mutationRevision, pin.deletionRevision
	// Pinning the cache first keeps it at or behind tx. A cache ahead of tx
	// means the archive was replaced or written without the cache ordering,
	// so fall back to raw tx to keep strict snapshot isolation.
	if cacheMutationRev > txChangeRev || cacheDeletionRev > txDeletionRev {
		failCleanup()
		return nil
	}

	pricingIdentity := usagedb.UsagePricingIdentityWithDigest(pricingDigest)
	zoneID, zoneChangeRev, foundZone, err := selectSessionExportRollupZone(
		ctx, cacheTx, txChangeRev, pricingIdentity,
	)
	if err != nil || !foundZone {
		failCleanup()
		return nil
	}

	dirty := make(map[string]bool)
	archiveDirty := make(map[string]bool)

	if zoneChangeRev < txChangeRev {
		changed, err := db.LoadSessionJournalChanges(
			ctx, tx, "usage_session_changes", "usage", zoneChangeRev, txChangeRev,
		)
		if err != nil {
			failCleanup()
			return nil
		}
		for _, id := range changed {
			archiveDirty[id] = true
			dirty[id] = true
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
			dirty[id] = true
		}
	}
	invalidated, err := loadSessionExportInvalidatedRollups(ctx, cacheTx, zoneID)
	if err != nil {
		failCleanup()
		return nil
	}
	for _, id := range invalidated {
		dirty[id] = true
	}

	if len(archiveDirty) > sessionExportMaxDirtyPropagation {
		failCleanup()
		return nil
	}
	if len(archiveDirty) > 0 {
		dirtyList := db.SortedKeys(archiveDirty)
		peers, err := findSessionExportDirtyClaudePeers(ctx, tx, cacheTx, dirtyList)
		if err != nil {
			failCleanup()
			return nil
		}
		for _, peerID := range peers {
			dirty[peerID] = true
		}
	}

	var hasAnyExceptions bool
	if err := cacheTx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_rollup_exceptions LIMIT 1)`).Scan(&hasAnyExceptions); err != nil {
		failCleanup()
		return nil
	}
	var zoneSessions int
	if err := cacheTx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM usage_rollup_installs WHERE timezone_id = ?`, zoneID,
	).Scan(&zoneSessions); err != nil {
		failCleanup()
		return nil
	}

	resolver := export.NewPricingResolverWithDigest(pricingRows, pricingDigest)
	return &sessionExportUsageCache{
		tx:                cacheTx,
		ownedDB:           pin.ownedDB,
		lease:             pin.lease,
		releaseInMemory:   pin.releaseInMemory,
		zoneID:            zoneID,
		hasAnyExceptions:  hasAnyExceptions,
		zoneSessions:      zoneSessions,
		dirty:             dirty,
		pricingIdentities: usagedb.NewUsagePricingIdentities(resolver),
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
	return db.ScanStrings(rows)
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
	return db.ScanStrings(rows)
}

func findSessionExportDirtyClaudePeers(
	ctx context.Context, archiveTx, cacheTx *sql.Tx, dirtyIDs []string,
) ([]string, error) {
	type claudePair struct{ msg, req string }
	pairSet := make(map[claudePair]struct{})

	// Collect Claude snapshot identities from dirty sessions in the archive.
	err := db.QueryChunked(dirtyIDs, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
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
	err = db.QueryChunked(dirtyIDs, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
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
	const pairChunk = db.MaxSQLVars / 2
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
	return db.SortedKeys(peerSet), nil
}

func (store *Export) attachSessionExportUsageWithCache(
	ctx context.Context, q db.SessionExportQuerier, rows []SessionSummaryRow,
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
		var dbID string
		if txCache != nil {
			dbID = txCache.identity.DatabaseID
		}
		pricingRows, pricingDigest, err = store.LoadExportPricingSnapshot(ctx, q, dbID)
		if err != nil {
			return nil, err
		}
		if txCache != nil {
			txCache.pricingRows = pricingRows
			txCache.pricingDigest = pricingDigest
			txCache.pricingLoaded = true
		}
	}
	resolver := export.NewPricingResolverWithDigest(pricingRows, pricingDigest)
	var rateMemo *usagedb.UsageRateMemo
	if txCache != nil {
		if txCache.rateMemo == nil {
			txCache.rateMemo = usagedb.NewUsageRateMemo(resolver)
		}
		rateMemo = txCache.rateMemo
	} else {
		rateMemo = usagedb.NewUsageRateMemo(resolver)
	}

	var usageCache *sessionExportUsageCache
	if txCache != nil {
		if !txCache.usageCacheTried {
			txCache.usageCacheTried = true
			pin := txCache.usageCachePin
			txCache.usageCachePin = nil
			if tx, ok := q.(*sql.Tx); ok {
				txCache.usageCache = store.openSessionExportUsageCache(
					ctx, tx, pin, txCache.identity.DatabaseID, pricingRows, pricingDigest,
				)
			} else {
				pin.close()
			}
		}
		usageCache = txCache.usageCache
	}

	var remaining []string
	if usageCache != nil {
		var preloaded *sessionExportBulkUsageCache
		if txCache != nil {
			preloaded = txCache.bulkUsageCache
		}
		var cacheErr error
		remaining, cacheErr = usageCache.fillSessionExportUsage(
			ctx, rows, preloaded, resolver, rateMemo,
		)
		if txCache != nil {
			txCache.bulkUsageCache = nil
		}
		if cacheErr != nil {
			if ctx.Err() != nil {
				return nil, cacheErr
			}
			// Degrade cleanly to the pinned archive transaction if a cache
			// read fails after open (e.g., damaged cache page). Reset partial
			// usage and provenance so no rows are double-counted.
			for i := range rows {
				rows[i].ModelUsage = nil
			}
			resolver = export.NewPricingResolverWithDigest(pricingRows, pricingDigest)
			rateMemo = usagedb.NewUsageRateMemo(resolver)
			txCache.close()
			if txCache != nil {
				txCache.rateMemo = rateMemo
				txCache.bulkUsageCache = nil
			}
			remaining = sessionExportIDs(rows)
		}
	} else {
		remaining = sessionExportIDs(rows)
	}

	if len(remaining) > 0 {
		if err := attachSessionExportRawUsageBatched(
			ctx, q, rows, remaining, resolver, rateMemo,
		); err != nil {
			return nil, err
		}
	}

	for i := range rows {
		if rows[i].ModelUsage == nil {
			rows[i].ModelUsage = emptySessionModelUsage()
		}
	}
	block, err := resolver.BuildBlock()
	if err != nil {
		return nil, fmt.Errorf("building pricing block: %w", err)
	}
	return &block, nil
}

// attachSessionExportRawUsageBatched resolves usage for fallback sessions from
// the pinned archive transaction in bounded batches so cold-cache bulk exports
// do not retain raw message rows for the entire archive at once.
func attachSessionExportRawUsageBatched(
	ctx context.Context,
	q db.SessionExportQuerier,
	rows []SessionSummaryRow,
	remaining []string,
	resolver *export.PricingResolver,
	rateMemo *usagedb.UsageRateMemo,
) error {
	rowIdxByID := make(map[string]int, len(rows))
	for i := range rows {
		rowIdxByID[rows[i].ID] = i
	}
	for start := 0; start < len(remaining); start += sessionExportRawFallbackBatch {
		end := min(start+sessionExportRawFallbackBatch, len(remaining))
		batchIDs := remaining[start:end]
		accum := make(map[string]*usagedb.SessionExportUsageAccum, len(batchIDs))
		knownMeta := make(map[string]usagedb.SessionExportUsageSessionMeta, len(batchIDs))
		for _, id := range batchIDs {
			accum[id] = usagedb.NewSessionExportUsageAccum()
			idx := rowIdxByID[id]
			startedAt := ""
			if rows[idx].StartedAt != nil {
				startedAt = *rows[idx].StartedAt
			}
			knownMeta[id] = usagedb.SessionExportUsageSessionMeta{
				Agent:     rows[idx].Agent,
				StartedAt: startedAt,
			}
		}
		if err := usagedb.ForEachSessionUsageCreditWithMemo(
			ctx, q, batchIDs, knownMeta, resolver, rateMemo,
			func(credit usagedb.SessionUsageCredit) error {
				a, ok := accum[credit.Owner]
				if !ok {
					return nil
				}
				return a.Add(credit)
			},
		); err != nil {
			return err
		}
		for _, id := range batchIDs {
			if a := accum[id]; a != nil {
				rows[rowIdxByID[id]].ModelUsage = a.ModelUsage()
			}
		}
	}
	return nil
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

const sessionExportZeroTokenBaseSQL = `
	SELECT cs.session_id, f.model, f.provider_id, f.request_scoped,
		(f.claude_message_id != '' OR f.source_uuid != '' OR f.usage_dedup_key != '')
	FROM usage_facts f
	JOIN usage_cached_sessions cs ON cs.id = f.cached_session_id
	WHERE f.token_eligible = 1
	  AND f.reported_cost_microdollars IS NULL
	  AND f.input_tokens = 0 AND f.output_tokens = 0
	  AND f.reasoning_tokens = 0 AND f.cache_creation_tokens = 0
	  AND f.cache_read_tokens = 0 AND f.web_search_requests = 0`

func scanSessionExportZeroTokenRows(rows *sql.Rows, dst *sessionExportZeroTokenData) error {
	for rows.Next() {
		var sid, model, providerID string
		var reqScoped, hasDedup int
		if err := rows.Scan(&sid, &model, &providerID, &reqScoped, &hasDedup); err != nil {
			return err
		}
		if hasDedup != 0 {
			dst.fallback[sid] = true
			continue
		}
		byModel := dst.adjust[sid]
		if byModel == nil {
			byModel = make(map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts, 1)
			dst.adjust[sid] = byModel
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
	return rows.Err()
}

func (c *sessionExportUsageCache) loadZeroTokenData(
	ctx context.Context, sessionIDs []string,
) (sessionExportZeroTokenData, error) {
	out := sessionExportZeroTokenData{
		adjust:   make(map[string]map[sessionExportZeroTokenKey]sessionExportZeroTokenCounts),
		fallback: make(map[string]bool),
	}
	if sessionIDs == nil {
		rows, err := c.tx.QueryContext(ctx, sessionExportZeroTokenBaseSQL)
		if err != nil {
			return out, fmt.Errorf("scanning zero-token cached facts: %w", err)
		}
		defer rows.Close()
		if err := scanSessionExportZeroTokenRows(rows, &out); err != nil {
			return out, fmt.Errorf("scanning zero-token cached facts: %w", err)
		}
		return out, nil
	}
	err := db.QueryChunked(sessionIDs, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
		rows, err := c.tx.QueryContext(ctx,
			sessionExportZeroTokenBaseSQL+` AND cs.session_id IN `+placeholders,
			args...,
		)
		if err != nil {
			return fmt.Errorf("checking zero-token cached facts: %w", err)
		}
		defer rows.Close()
		return scanSessionExportZeroTokenRows(rows, &out)
	})
	return out, err
}

func sessionExportDailyRollupHasTokens(r *sessionExportDailyRollupRow) bool {
	return r.inputTokens != 0 || r.outputTokens != 0 || r.reasoningTokens != 0 ||
		r.cacheCreationTokens != 0 || r.cacheReadTokens != 0 || r.webSearchRequests != 0
}

func rollupRowNeedsFallback(r *sessionExportDailyRollupRow) bool {
	return r.costMicrodollars < 0 || (!r.rateOK && r.reportedCount > 0 &&
		(r.computedRequestCount > 0 || r.computedAggregateCount > 0) &&
		r.webSearchRequests > 0)
}

// applyZeroTokenAdjustments subtracts un-deduped zero-token fact counts from
// matching base-band rollup rows for one session. Pure zero-token rows are
// decremented first; rows carrying non-zero tokens retain at least one
// computed row unless covered by a reported row, so non-zero tokens are never
// dropped. Returns false when the session spans multiple rate_hash buckets or
// underflows and must fall back to the archive transaction.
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

func sessionExportRollupSelectSQL(exceptionExpr string) string {
	return `
	SELECT i.id, i.session_id, i.source_sync_marker, i.source_transcript_rev,
		i.has_authoritative, i.pricing_inputs, i.pricing_hash, ` + exceptionExpr + `,
		r.reported_model, r.provider_id, r.rate_ok, r.rate_hash, r.pricing_timestamp,
		r.band_threshold, r.input_tokens, r.output_tokens, r.reasoning_tokens,
		r.cache_creation_tokens, r.cache_read_tokens, r.web_search_requests,
		r.estimated_cost_microdollars, r.computed_request_count,
		r.computed_aggregate_count, r.reported_count, r.base_request_count
	FROM usage_rollup_installs i
	JOIN usage_cached_sessions cs
	  ON cs.session_id = i.session_id
	 AND cs.install_revision = i.fact_install_revision
	LEFT JOIN usage_daily_rollups r ON r.rollup_install_id = i.id
	WHERE i.timezone_id = ?`
}

// loadBulkUsageCache sequentially preloads Tier 1 rollup metadata, daily rows,
// and zero-token adjustments for the whole rollup zone from usage-cache-v24.db.
// It uses only c.tx on the separate usage-cache database, so
// ExportAllSessionSummaries can run it concurrently with archive queries.
func (c *sessionExportUsageCache) loadBulkUsageCache(
	ctx context.Context,
) (*sessionExportBulkUsageCache, error) {
	return c.loadRollupCache(ctx, nil)
}

// loadRollupCache loads Tier 1-eligible installs, daily rollups, and zero-token
// adjustments for either the whole zone (sessionIDs == nil) or a chunked set of
// session IDs. Ineligible sessions (dirty, authoritative, exceptional,
// fact-revision-mismatched, price-mismatched, or undecodable pricing_inputs)
// are skipped during scan so they fall back cleanly to the pinned archive
// transaction.
func (c *sessionExportUsageCache) loadRollupCache(
	ctx context.Context, sessionIDs []string,
) (*sessionExportBulkUsageCache, error) {
	instCap := c.zoneSessions
	rollupCap := c.zoneSessions * 2
	if sessionIDs != nil {
		instCap = len(sessionIDs)
		rollupCap = len(sessionIDs) * 2
	}
	bulk := &sessionExportBulkUsageCache{
		installsBySession: make(map[string]sessionExportBulkInstall, instCap),
		rollups:           make([]sessionExportDailyRollupRow, 0, rollupCap),
		rateTimestamps:    make(map[sessionExportRollupRateKey]string, 64),
	}

	var exceptionInstalls map[int64]bool
	exceptionExpr := "0"
	if c.hasAnyExceptions {
		if sessionIDs == nil {
			excRows, err := c.tx.QueryContext(ctx, `
				SELECT DISTINCT e.rollup_install_id
				FROM usage_rollup_exceptions e
				JOIN usage_rollup_installs i ON i.id = e.rollup_install_id
				WHERE i.timezone_id = ?`, c.zoneID)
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
		} else {
			exceptionExpr = "EXISTS(SELECT 1 FROM usage_rollup_exceptions e WHERE e.rollup_install_id = i.id)"
		}
	}

	internPool := make(map[string]string, 128)
	intern := func(s string) string {
		if v, ok := internPool[s]; ok {
			return v
		}
		internPool[s] = s
		return s
	}

	scanRollupQuery := func(query string, args ...any) error {
		sqlRows, err := c.tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("reading cached rollups for export: %w", err)
		}
		defer sqlRows.Close()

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
			var hasAuthoritative, hasException int
			var reportedModel, providerID, rateHash, pricingTS sql.NullString
			var rateOK, bandThreshold sql.NullInt64
			var inTok, outTok, reasonTok, crTok, rdTok, webSearch, costMicro sql.NullInt64
			var compReq, compAgg, repCnt, baseReq sql.NullInt64
			if err := sqlRows.Scan(
				&installID, &sessionID, &syncMarker, &transcriptRev,
				&hasAuthoritative, &pricingInputs, &pricingHash, &hasException,
				&reportedModel, &providerID, &rateOK, &rateHash, &pricingTS,
				&bandThreshold, &inTok, &outTok, &reasonTok,
				&crTok, &rdTok, &webSearch, &costMicro,
				&compReq, &compAgg, &repCnt, &baseReq,
			); err != nil {
				return fmt.Errorf("scanning cached rollups for export: %w", err)
			}
			if installID != lastInstallID {
				flush()
				lastInstallID = installID
				lastSessionID = sessionID
				lastEligible = false
				if hasAuthoritative == 0 && hasException == 0 && !exceptionInstalls[installID] && !c.dirty[sessionID] {
					expectedHash, hashErr := c.pricingIdentities.ForEncoded(pricingInputs)
					if hashErr == nil && pricingHash == expectedHash {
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
		return sqlRows.Err()
	}

	selectSQL := sessionExportRollupSelectSQL(exceptionExpr)
	if sessionIDs == nil {
		if err := scanRollupQuery(selectSQL, c.zoneID); err != nil {
			return nil, err
		}
	} else {
		const chunkSize = db.MaxSQLVars - 1
		if err := db.QueryChunkedSize(sessionIDs, chunkSize, func(chunk []string) error {
			placeholders, idArgs := db.InPlaceholders(chunk)
			args := make([]any, 0, len(idArgs)+1)
			args = append(args, c.zoneID)
			args = append(args, idArgs...)
			return scanRollupQuery(
				selectSQL+` AND i.session_id IN `+placeholders,
				args...,
			)
		}); err != nil {
			return nil, err
		}
	}

	var err error
	bulk.zeroTokens, err = c.loadZeroTokenData(ctx, sessionIDs)
	if err != nil {
		return nil, err
	}
	return bulk, nil
}

// fillSessionExportUsage populates ModelUsage directly on rows from Tier 1
// pre-priced usage_daily_rollups (either preloaded in bulk or loaded per
// chunk) and returns the session IDs that must fall back to the pinned archive
// transaction.
func (c *sessionExportUsageCache) fillSessionExportUsage(
	ctx context.Context,
	rows []SessionSummaryRow,
	preloaded *sessionExportBulkUsageCache,
	resolver *export.PricingResolver,
	rateMemo *usagedb.UsageRateMemo,
) ([]string, error) {
	bulk := preloaded
	if bulk == nil {
		candidates := make([]string, 0, len(rows))
		for i := range rows {
			if !c.dirty[rows[i].ID] {
				candidates = append(candidates, rows[i].ID)
			}
		}
		if len(candidates) == 0 {
			return sessionExportIDs(rows), nil
		}
		var err error
		bulk, err = c.loadRollupCache(ctx, candidates)
		if err != nil {
			return nil, err
		}
	}

	rollupRates := make(map[sessionExportRollupRateKey]export.UsageRate, 64)
	var fallbackIDs []string
	var scratch []sessionExportDailyRollupRow

	for i := range rows {
		r := &rows[i]
		if c.dirty[r.ID] || bulk.zeroTokens.fallback[r.ID] {
			fallbackIDs = append(fallbackIDs, r.ID)
			continue
		}
		inst, ok := bulk.installsBySession[r.ID]
		if !ok || inst.syncMarker != r.syncMarker || inst.transcriptRev != r.TranscriptRevision {
			fallbackIDs = append(fallbackIDs, r.ID)
			continue
		}
		rollups := bulk.rollups[inst.rollupStart:inst.rollupEnd]
		if len(rollups) == 0 {
			r.ModelUsage = emptySessionModelUsage()
			continue
		}
		reverted := false
		for j := range rollups {
			if rollupRowNeedsFallback(&rollups[j]) {
				reverted = true
				break
			}
		}
		if reverted {
			fallbackIDs = append(fallbackIDs, r.ID)
			continue
		}
		if adj, hasZero := bulk.zeroTokens.adjust[r.ID]; hasZero {
			scratch = append(scratch[:0], rollups...)
			if !applyZeroTokenAdjustments(scratch, adj) {
				fallbackIDs = append(fallbackIDs, r.ID)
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
	rateMemo *usagedb.UsageRateMemo,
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
		rate, err := rateMemo.Resolve(r.providerID, r.reportedModel, ts)
		rollupRates[k] = rate
		return rate, err
	}
	return rateMemo.Resolve(r.providerID, r.reportedModel, r.pricingTimestamp)
}

// applySessionDailyRollupRows builds a SessionModelUsage directly from Tier 1
// daily rollup rows and records pricing provenance in resolver. A single-model
// fast path avoids intermediate per-session accumulator maps for the common case.
func applySessionDailyRollupRows(
	sessionRows []sessionExportDailyRollupRow,
	resolver *export.PricingResolver,
	rateMemo *usagedb.UsageRateMemo,
	rollupRates map[sessionExportRollupRateKey]export.UsageRate,
	rateTimestamps map[sessionExportRollupRateKey]string,
) (*usagedb.SessionModelUsage, error) {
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
		byModel        map[string]*usagedb.SessionExportModelUsageAccum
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
				byModel = make(map[string]*usagedb.SessionExportModelUsageAccum, 4)
				byModel[firstModel] = &usagedb.SessionExportModelUsageAccum{
					Contributing:             true,
					InputTokens:              totalIn,
					OutputTokens:             totalOut,
					CacheCreationInputTokens: totalCR,
					CacheReadInputTokens:     totalRD,
					ReasoningTokens:          totalReason,
					Cost:                     totalCost,
					AllPriced:                firstAllPriced,
					Computed:                 firstComputed,
					Reported:                 firstReported,
				}
			}
			totalIn += inTok
			totalOut += outTok
			totalCR += crTok
			totalRD += rdTok
			totalReason += reasonTok
			ma := byModel[r.reportedModel]
			if ma == nil {
				ma = &usagedb.SessionExportModelUsageAccum{AllPriced: true}
				byModel[r.reportedModel] = ma
			}
			ma.Contributing = true
			ma.InputTokens += inTok
			ma.OutputTokens += outTok
			ma.CacheCreationInputTokens += crTok
			ma.CacheReadInputTokens += rdTok
			ma.ReasoningTokens += reasonTok
			if reported {
				ma.Reported = true
			}
			if computed {
				ma.Computed = true
			}
			if !r.rateOK && computed {
				allPriced = false
				ma.AllPriced = false
			}
			if addCost {
				var err error
				totalCost, err = money.Add(totalCost, rowCost)
				if err != nil {
					return nil, fmt.Errorf("summing session export cost: %w", err)
				}
				ma.Cost, err = money.Add(ma.Cost, rowCost)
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
		return emptySessionModelUsage(), nil
	}
	if byModel == nil {
		return &usagedb.SessionModelUsage{
			Models:                   []string{firstModel},
			InputTokens:              totalIn,
			OutputTokens:             totalOut,
			CacheCreationInputTokens: totalCR,
			CacheReadInputTokens:     totalRD,
			ReasoningTokens:          totalReason,
			Cost:                     totalCost,
			HasCost:                  allPriced,
			ByModel: map[string]usagedb.SessionModelUsageBreakdown{
				firstModel: {
					Model:                    firstModel,
					InputTokens:              totalIn,
					OutputTokens:             totalOut,
					CacheCreationInputTokens: totalCR,
					CacheReadInputTokens:     totalRD,
					ReasoningTokens:          totalReason,
					Cost:                     totalCost,
					HasCost:                  firstAllPriced,
					CostSource:               usagedb.SessionExportCostSource(firstComputed, firstReported),
				},
			},
		}, nil
	}
	models := make([]string, 0, len(byModel))
	for m := range byModel {
		models = append(models, m)
	}
	slices.Sort(models)
	return &usagedb.SessionModelUsage{
		Models:                   models,
		InputTokens:              totalIn,
		OutputTokens:             totalOut,
		CacheCreationInputTokens: totalCR,
		CacheReadInputTokens:     totalRD,
		ReasoningTokens:          totalReason,
		Cost:                     totalCost,
		HasCost:                  allPriced,
		ByModel:                  usagedb.SessionExportModelUsageBreakdowns(byModel),
	}, nil
}

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/signals"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// Bump when the Go or PostgreSQL frustration classifier changes a verdict.
const frustrationMarkerRulesVersion = 1

func frustrationSessionVersion(column string) string {
	return `(` + column + `::text || ':' || COALESCE(to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''))`
}

func frustrationCountValid(column, rulesParam string) string {
	return `c.rules_version = ` + rulesParam + ` AND c.session_version = ` + frustrationSessionVersion("s."+column)
}

// ensureFrustrationCountsPG reports false when setup failed.
func ensureFrustrationCountsPG(ctx context.Context, pg *sql.DB) bool {
	_, err := pg.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS session_frustration_counts (
        session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
        session_version TEXT NOT NULL,
        rules_version INTEGER NOT NULL,
        marker_count INTEGER NOT NULL
    )`)
	if err != nil && !IsReadOnlyError(err) {
		log.Printf("pg schema: frustration counts setup failed: %v", err)
	}
	return err == nil
}

func (s *Store) loadStoredFrustrationCounts(ctx context.Context, ids []string, versions map[string]string, versionColumn string) (map[string]int, error) {
	counts := make(map[string]int)
	rows, err := s.DB().QueryContext(ctx, `SELECT c.session_id, c.session_version, c.marker_count FROM session_frustration_counts c JOIN sessions s ON s.id = c.session_id WHERE c.session_id = ANY($1) AND `+frustrationCountValid(versionColumn, "$2"), ids, frustrationMarkerRulesVersion)
	if isUndefinedTable(err) || isInsufficientPrivilege(err) {
		return counts, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, version string
		var count int
		if err := rows.Scan(&id, &version, &count); err != nil {
			return nil, err
		}
		if versions[id] == version {
			counts[id] = count
		}
	}
	return counts, rows.Err()
}

// Optional saves belong to the store and must not hold up the response.
func (s *Store) storeFrustrationCountsForRead(versions map[string]string, counts map[string]int, versionColumn string) {
	queue := &s.runtimeState().frustrationSaves
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if queue.closed {
		return
	}
	if queue.ctx == nil {
		queue.ctx, queue.cancel = context.WithCancel(context.Background())
		queue.jobs = make(chan frustrationCountSave, 1)
	}
	select {
	case queue.jobs <- frustrationCountSave{versions: versions, counts: counts, versionColumn: versionColumn}:
	default:
		return
	}
	if !queue.running {
		queue.running = true
		queue.wg.Add(1)
		go s.runFrustrationCountSaves(queue)
	}
}

func (s *Store) runFrustrationCountSaves(queue *frustrationSaveQueue) {
	defer queue.wg.Done()
	for {
		select {
		case <-queue.ctx.Done():
			return
		case save := <-queue.jobs:
			if queue.ctx.Err() != nil {
				return
			}
			// Saves outlive requests but stop when the store closes.
			if err := s.storeFrustrationCounts(queue.ctx, save.versions, save.counts, save.versionColumn); err != nil && !isUndefinedTable(err) && !IsReadOnlyError(err) && queue.ctx.Err() == nil {
				log.Printf("storing frustration counts: %v", err)
			}
		}
		queue.mu.Lock()
		if len(queue.jobs) == 0 {
			queue.running = false
			queue.mu.Unlock()
			return
		}
		queue.mu.Unlock()
	}
}

func (s *Store) storeFrustrationCounts(ctx context.Context, versions map[string]string, counts map[string]int, versionColumn string) error {
	_, err := s.writeFrustrationCounts(ctx, versions, counts, versionColumn)
	return err
}

func (s *Store) writeFrustrationCounts(ctx context.Context, versions map[string]string, counts map[string]int, versionColumn string) (map[string]string, error) {
	if s.cockroach {
		batchCtx, cancel := context.WithTimeout(ctx, frustrationFillChunkTimeout)
		defer cancel()
		return s.writeFrustrationCountBatch(batchCtx, versions, counts, versionColumn)
	}
	// Bound the transaction-scoped advisory locks held by each statement.
	remaining := make(map[string]string)
	batch := make(map[string]string)
	writeBatch := func() error {
		batchCtx, cancel := context.WithTimeout(ctx, frustrationFillChunkTimeout)
		skipped, err := s.writeFrustrationCountBatch(batchCtx, batch, counts, versionColumn)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			skipped = batch
			err = nil
		}
		maps.Copy(remaining, skipped)
		return err
	}
	for id, version := range versions {
		batch[id] = version
		if len(batch) == 512 {
			if err := writeBatch(); err != nil {
				return nil, err
			}
			clear(batch)
		}
	}
	if len(batch) > 0 {
		if err := writeBatch(); err != nil {
			return nil, err
		}
	}
	return remaining, nil
}

func (s *Store) writeFrustrationCountBatch(ctx context.Context, versions map[string]string, counts map[string]int, versionColumn string) (map[string]string, error) {
	ids := make([]string, 0, len(versions))
	tokens := make([]string, 0, len(versions))
	values := make([]int32, 0, len(versions))
	for id, version := range versions {
		ids = append(ids, id)
		tokens = append(tokens, version)
		values = append(values, int32(counts[id]))
	}
	want := `SELECT t.id, t.version, t.count FROM unnest($1::text[], $2::text[], $3::integer[]) AS t(id, version, count)
        JOIN sessions s ON s.id = t.id AND ` + frustrationSessionVersion("s."+versionColumn) + ` = t.version`
	query := `INSERT INTO session_frustration_counts (session_id, session_version, rules_version, marker_count)
        SELECT t.id, t.version, $4, t.count FROM (` + want + `) t ORDER BY t.id`
	if !s.cockroach {
		query = `WITH want AS MATERIALIZED (` + want + `),
		acquired AS MATERIALIZED (
			SELECT w.* FROM want w
			WHERE pg_try_advisory_xact_lock(
				hashtextextended(current_schema() || ':frustration:' || w.id, 0)
			)
		),
		free AS MATERIALIZED (
			SELECT c.session_id FROM session_frustration_counts c
			WHERE c.session_id IN (SELECT id FROM acquired)
			ORDER BY c.session_id FOR UPDATE OF c SKIP LOCKED
		)
        INSERT INTO session_frustration_counts (session_id, session_version, rules_version, marker_count)
		SELECT a.id, a.version, $4, a.count FROM acquired a
		WHERE NOT EXISTS (
			SELECT 1 FROM session_frustration_counts c WHERE c.session_id = a.id
		) OR a.id IN (SELECT session_id FROM free)
		ORDER BY a.id`
	}
	query += ` ON CONFLICT (session_id) DO UPDATE SET session_version = EXCLUDED.session_version, rules_version = EXCLUDED.rules_version, marker_count = EXCLUDED.marker_count
        WHERE session_frustration_counts.rules_version <= EXCLUDED.rules_version`
	query += ` RETURNING session_id`
	rows, err := s.DB().QueryContext(ctx, query, ids, tokens, values, frustrationMarkerRulesVersion)
	if err != nil {
		return nil, fmt.Errorf("writing frustration counts: %w", err)
	}
	defer rows.Close()
	remaining := make(map[string]string, len(versions))
	maps.Copy(remaining, versions)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("reading saved frustration counts: %w", err)
		}
		delete(remaining, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading saved frustration counts: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing saved frustration counts: %w", err)
	}
	if len(remaining) == 0 {
		return remaining, nil
	}
	// A changed session or a newer rules version cannot be saved by retrying.
	ids = ids[:0]
	for id := range remaining {
		ids = append(ids, id)
	}
	rows, err = s.DB().QueryContext(ctx, `SELECT s.id, `+frustrationSessionVersion("s."+versionColumn)+` FROM sessions s LEFT JOIN session_frustration_counts c ON c.session_id = s.id WHERE s.id = ANY($1) AND (c.session_id IS NULL OR c.rules_version <= $2)`, ids, frustrationMarkerRulesVersion)
	if err != nil {
		return nil, fmt.Errorf("checking skipped frustration counts: %w", err)
	}
	defer rows.Close()
	retry := make(map[string]string)
	for rows.Next() {
		var id, version string
		if err := rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		if remaining[id] == version {
			retry[id] = version
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return retry, nil
}

func (s *Store) scanFrustrationCounts(ctx context.Context, ids []string, versionColumn string) (map[string]int, map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	pool := s.DB()
	if pool == nil {
		return s.scanFrustrationSlice(ctx, ids, versionColumn)
	}
	n := min(4, len(ids))
	if limit := pool.Stats().MaxOpenConnections; limit > 0 {
		n = min(n, limit/2)
		state := s.runtimeState()
		// Serving sizes the pool before scans start and keeps that size.
		state.frustrationScansOnce.Do(func() { state.frustrationScans = semaphore.NewWeighted(int64(limit - 1)) })
		if err := state.frustrationScans.Acquire(ctx, int64(n)); err != nil {
			return nil, nil, err
		}
		defer state.frustrationScans.Release(int64(n))
	}
	if n < 2 {
		return s.scanFrustrationSlice(ctx, ids, versionColumn)
	}
	return s.scanFrustrationParallel(ctx, ids, versionColumn, n)
}

func (s *Store) scanFrustrationParallel(ctx context.Context, ids []string, versionColumn string, n int) (map[string]int, map[string]string, error) {
	parts := make([][]string, n)
	for i, id := range ids {
		parts[i%n] = append(parts[i%n], id)
	}
	counts := make([]map[string]int, n)
	versions := make([]map[string]string, n)
	g, groupCtx := errgroup.WithContext(ctx)
	for i, part := range parts {
		g.Go(func() error {
			var err error
			counts[i], versions[i], err = s.scanFrustrationSlice(groupCtx, part, versionColumn)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	mergedCounts := make(map[string]int, len(ids))
	mergedVersions := make(map[string]string, len(ids))
	for i := range parts {
		maps.Copy(mergedCounts, counts[i])
		maps.Copy(mergedVersions, versions[i])
	}
	// Each slice reads its own snapshot. The counts describe one committed
	// state only when no session changed after its slice read it; otherwise
	// scan them again in one statement. A concurrent sync can therefore cost
	// both the parallel scan and one full serial scan.
	current, err := analyticsdb.ScanTrendVersions(s.pg.QueryContext(ctx, `SELECT id, `+frustrationSessionVersion(versionColumn)+` FROM sessions WHERE id = ANY($1)`, ids))
	if err != nil {
		return nil, nil, fmt.Errorf("reading session versions: %w", err)
	}
	if !maps.Equal(current, mergedVersions) {
		return s.scanFrustrationSlice(ctx, ids, versionColumn)
	}
	return mergedCounts, mergedVersions, nil
}

func (s *Store) scanFrustrationSlice(ctx context.Context, ids []string, versionColumn string) (map[string]int, map[string]string, error) {
	encoding := s.serverEncoding
	if s.cockroach {
		encoding = "UTF8"
	}
	counts := make(map[string]int, len(ids))
	versions := make(map[string]string, len(ids))
	query, args := pgFrustrationQuery(encoding, frustrationSessionVersion(versionColumn), ids)
	rows, err := s.pg.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("querying frustration markers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, content string
		var version *string
		var decided bool
		if err := rows.Scan(&id, &version, &decided, &content); err != nil {
			return nil, nil, fmt.Errorf("scanning frustration marker: %w", err)
		}
		if version != nil {
			versions[id] = *version
			continue
		}
		if decided || signals.IsFrustrationMarker(content) {
			counts[id]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterating frustration markers: %w", err)
	}
	return counts, versions, nil
}

// staleFrustrationSessions lists stale sessions in Dashboard order.
func (s *Store) staleFrustrationSessions(ctx context.Context, versionColumn string) ([]string, error) {
	where := db.BuildAnalyticsWhere(db.AnalyticsFilter{}, db.NewQueryBuilder(s.sessionDialect(), 1), "s.", "", nil)
	rows, err := s.pg.QueryContext(ctx, `SELECT s.id FROM sessions s LEFT JOIN session_frustration_counts c ON c.session_id=s.id WHERE `+where+` AND (c.session_id IS NULL OR (c.rules_version <= $1 AND NOT (`+frustrationCountValid(versionColumn, "$1")+`))) ORDER BY s.is_automated, COALESCE(s.started_at, s.created_at) DESC NULLS LAST, s.id`, frustrationMarkerRulesVersion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) canFillFrustrationCounts(ctx context.Context) (bool, error) {
	var writable bool
	err := s.pg.QueryRowContext(ctx, `SELECT COALESCE(NOT pg_is_in_recovery() AND current_setting('transaction_read_only') = 'off' AND has_table_privilege(to_regclass('session_frustration_counts'), 'SELECT') AND has_table_privilege(to_regclass('session_frustration_counts'), 'INSERT') AND has_table_privilege(to_regclass('session_frustration_counts'), 'UPDATE'), false)`).Scan(&writable)
	return writable, err
}

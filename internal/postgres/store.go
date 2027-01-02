package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

// Compile-time check: *Store satisfies archivedb.Store.
var _ archivedb.Store = (*Store)(nil)

// NewStore opens a PostgreSQL connection using the shared Open()
// helper and returns a Store.
// When allowInsecure is true, non-loopback connections without
// TLS produce a warning instead of failing.
func NewStore(
	ctx context.Context, pgURL, schema string, allowInsecure bool,
) (*Store, error) {
	pg, err := Open(ctx, pgURL, schema, allowInsecure)
	if err != nil {
		return nil, err
	}
	if err = RejectHostedPush(ctx, pg); err != nil {
		pg.Close()
		if errors.Is(err, ErrHostedProjectionOwned) {
			return nil, errors.New("hosted schema requires raw_tenant and the hosted read adapter")
		}
		return nil, err
	}
	cockroach, encoding, err := pgEngine(ctx, pg)
	if err != nil {
		pg.Close()
		return nil, err
	}
	return &Store{pg: pg, ownedDB: pg, cockroach: cockroach, serverEncoding: encoding}, nil
}

// servePoolConns is the most connections a serving pool opens. Page requests
// run in parallel, so serving needs more than the default pool of 5. The pool
// keeps all of them idle after a burst; with fewer idle slots, database/sql
// closes the excess connections at once and the next burst reconnects.
const servePoolConns = 15

// sizeServePool sizes a serving pool to servePoolConns, or to the role's
// connection limit when that is lower, so a page request waits for a
// connection instead of failing with SQLSTATE 53300. CockroachDB has no
// role connection limits in pg_roles, so it is not queried.
func sizeServePool(ctx context.Context, pg *sql.DB, cockroach bool) error {
	limit := servePoolConns
	if !cockroach {
		var roleLimit int
		if err := pg.QueryRowContext(ctx,
			`SELECT rolconnlimit FROM pg_catalog.pg_roles WHERE rolname = session_user`,
		).Scan(&roleLimit); err != nil {
			return fmt.Errorf("reading the role connection limit: %w", err)
		}
		if roleLimit > 0 && roleLimit < limit {
			limit = roleLimit
		}
	}
	pg.SetMaxOpenConns(limit)
	pg.SetMaxIdleConns(limit)
	return nil
}

// NewHostedServeStore opens a HostedStore whose pool is sized for `pg serve`.
// Other callers use NewHostedStore and keep the default pool.
func NewHostedServeStore(ctx context.Context, pgURL, schema, tenant string, allowInsecure bool) (*HostedStore, error) {
	h, err := NewHostedStore(ctx, pgURL, schema, tenant, allowInsecure)
	if err != nil {
		return nil, err
	}
	if err := sizeServePool(ctx, h.DB(), h.physical.cockroach); err != nil {
		_ = h.Close()
		return nil, err
	}
	return h, nil
}

// pgEngine reports whether pg is CockroachDB, else its server encoding.
func pgEngine(ctx context.Context, pg hostedQuerier) (bool, string, error) {
	version, err := sessionVersionColumnPG(ctx, pg)
	if err != nil {
		return false, "", err
	}
	if version == "crdb_internal_mvcc_timestamp" {
		return true, "", nil
	}
	var encoding string
	if err := pg.QueryRowContext(ctx, `SELECT current_setting('server_encoding')`).Scan(&encoding); err != nil {
		return false, "", fmt.Errorf("reading server encoding: %w", err)
	}
	return false, encoding, nil
}

// NewHostedStore opens the read adapter with the same fixed tenant boundary as
// custody. It fails before serving queries if the runtime role or schema is unsafe.
func NewHostedStore(ctx context.Context, pgURL, schema, tenant string, allowInsecure bool) (*HostedStore, error) {
	pg, err := OpenHosted(ctx, pgURL, schema, tenant, allowInsecure)
	if err != nil {
		return nil, err
	}
	h, err := newHostedAdapter(ctx, pg, tenant)
	if err != nil {
		pg.Close()
		return nil, err
	}
	return h, nil
}

// DB returns the underlying *sql.DB for operations that need
// direct access (e.g. schema compatibility checks), or nil for a borrowed view.
func (s *Store) DB() *sql.DB {
	if s.readTx != nil {
		return nil
	}
	if s.ownedDB != nil {
		return s.ownedDB
	}
	// Preserve directly constructed stores used by internal callers and tests.
	pool, _ := s.pg.(*sql.DB)
	return pool
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	if pool := s.DB(); pool != nil {
		s.stopServeMaintenance()
		queue := &s.runtimeState().frustrationSaves
		queue.mu.Lock()
		queue.closed = true
		if queue.cancel != nil {
			queue.cancel()
		}
		queue.mu.Unlock()
		queue.wg.Wait()
		s.saveActivityInputs()
		var cacheErr error
		if s.usageCache != nil {
			cacheErr = s.usageCache.Close()
		}
		return errors.Join(cacheErr, pool.Close())
	}
	return nil
}

func (s *Store) SetCustomPricing(p map[string]config.CustomModelRate) {
	s.runtimeState().pricingMu.Lock()
	defer s.runtimeState().pricingMu.Unlock()
	s.runtimeState().customPricing = p
	s.runtimeState().pricingGeneration++
	s.forgetPricingLoad()
}

// SetCursorSecret sets the HMAC key used for cursor signing.
func (s *Store) SetCursorSecret(secret []byte) {
	s.runtimeState().cursorMu.Lock()
	defer s.runtimeState().cursorMu.Unlock()
	s.runtimeState().cursorSecret = append([]byte(nil), secret...)
}

// ReadOnly returns true because PG serve still treats the remote
// session store as remote; local file, upload, and batch-ingest
// paths stay blocked while dashboard curation uses dedicated methods.
func (s *Store) ReadOnly() bool { return true }

// InsightGenerationAvailable reports whether startup proved this PG role can
// persist generated insights.
func (s *Store) InsightGenerationAvailable() bool {
	s.runtimeState().insightCapabilityMu.RLock()
	defer s.runtimeState().insightCapabilityMu.RUnlock()
	return s.runtimeState().insightGenerationAvailable
}

func (s *Store) setInsightGenerationAvailable(available bool) {
	s.runtimeState().insightCapabilityMu.Lock()
	defer s.runtimeState().insightCapabilityMu.Unlock()
	s.runtimeState().insightGenerationAvailable = available
}

// DetectInsightGenerationAvailability probes whether this PG connection can
// insert into insights. PG serve uses it to expose generate routes only when
// the configured role can actually persist the result.
func (s *Store) DetectInsightGenerationAvailability(
	ctx context.Context,
) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf(
			"beginning insight generation capability probe: %w",
			err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	available, err := probeInsightGenerationAvailabilityTx(
		ctx, tx,
	)
	if err != nil {
		return err
	}
	s.setInsightGenerationAvailable(available)
	return nil
}

func probeInsightGenerationAvailabilityTx(
	ctx context.Context, tx *sql.Tx,
) (bool, error) {
	var id int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO insights DEFAULT VALUES RETURNING id`,
	).Scan(&id); err != nil {
		if IsReadOnlyError(err) {
			return false, nil
		}
		return false, fmt.Errorf(
			"probing insight generation capability: %w", err,
		)
	}
	return true, nil
}

const sessionVersionColumns = `message_count, updated_at`

type sessionVersionRow struct {
	count     int
	updatedAt time.Time
}

func (v *sessionVersionRow) fields() []any { return []any{&v.count, &v.updatedAt} }
func (v *sessionVersionRow) version() int64 {
	return db.SessionVersionMarker(FormatISO8601(v.updatedAt))
}

// GetSessionVersion returns the message count and a compact version marker.
func (s *Store) GetSessionVersion(ctx context.Context, id string) (int, int64, bool) {
	var v sessionVersionRow
	if err := s.pg.QueryRowContext(ctx, "SELECT "+sessionVersionColumns+" FROM sessions WHERE id = $1", id).Scan(v.fields()...); err != nil {
		return 0, 0, false
	}
	return v.count, v.version(), true
}

const maxPGInsights = 500

type pgInsightRowScanner interface {
	Scan(...any) error
}

func scanPGInsight(rs pgInsightRowScanner) (annotationdb.Insight, error) {
	var s annotationdb.Insight
	var project, model, prompt sql.NullString
	var createdAt time.Time
	err := rs.Scan(
		&s.ID, &s.Type, &s.DateFrom, &s.DateTo,
		&project, &s.Agent, &model, &prompt, &s.Content,
		&s.Kind, &s.SchemaVersion, &s.TemplateID,
		&s.TemplateVersion, &s.AggregateHash, &s.CacheKey,
		&s.CacheStatus, &s.ProvenanceJSON, &s.StructuredJSON,
		&createdAt,
	)
	if err != nil {
		return s, err
	}
	if project.Valid {
		s.Project = &project.String
	}
	if model.Valid {
		s.Model = &model.String
	}
	if prompt.Valid {
		s.Prompt = &prompt.String
	}
	s.CreatedAt = FormatISO8601(createdAt)
	return s, nil
}

func mapPGWriteError(action string, err error) error {
	if err == nil {
		return nil
	}
	if IsReadOnlyError(err) {
		return fmt.Errorf("%s: %w: %w", action, db.ErrReadOnly, err)
	}
	return fmt.Errorf("%s: %w", action, err)
}

func buildPGInsightFilter(
	f annotationdb.InsightFilter, pb *paramBuilder,
) string {
	var preds []string
	add := func(expr string, val any) {
		preds = append(preds, expr+" = "+pb.add(val))
	}
	if f.Type != "" {
		add("type", f.Type)
	}
	if f.GlobalOnly {
		preds = append(preds, "project IS NULL")
	} else if f.Project != "" {
		add("project", f.Project)
	}
	if f.DateFrom != "" {
		preds = append(preds, "date_from >= "+pb.add(f.DateFrom))
	}
	if f.DateTo != "" {
		preds = append(preds, "date_to <= "+pb.add(f.DateTo))
	}
	if len(preds) == 0 {
		return "TRUE"
	}
	return strings.Join(preds, " AND ")
}

// InsertInsight stores a dashboard insight in PG. For friction_review insights
// carrying a digest revision in provenance_json, revision verification and
// insertion run in one transaction coordinated with friction digest updates so
// a concurrent trash, restore, or permanent deletion cannot leave a stale
// summary committed.
func (s *Store) InsertInsight(ctx context.Context, insight annotationdb.Insight) (int64, error) {
	const insertSQL = `INSERT INTO insights (
			type, date_from, date_to, project,
			agent, model, prompt, content,
			kind, schema_version, template_id,
			template_version, aggregate_hash, cache_key,
			cache_status, provenance_json, structured_json
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10, $11,
			$12, $13, $14,
			$15, $16, $17
		) RETURNING id`
	args := []any{
		insight.Type, insight.DateFrom, insight.DateTo, insight.Project,
		insight.Agent, insight.Model, insight.Prompt, insight.Content,
		insight.Kind, insight.SchemaVersion, insight.TemplateID,
		insight.TemplateVersion, insight.AggregateHash, insight.CacheKey,
		insight.CacheStatus, insight.ProvenanceJSON, insight.StructuredJSON,
	}
	if insight.Type == "llm_canned" && insight.Kind == "friction_review" &&
		insight.DateFrom != "" && insight.DateFrom == insight.DateTo {
		wantRev, hasRev := annotationdb.FrictionDigestRevisionFromProvenance(insight.ProvenanceJSON)
		if hasRev || !s.cockroach {
			tx, err := s.beginTx(ctx, nil)
			if err != nil {
				return 0, mapPGWriteError("beginning friction insight tx", err)
			}
			defer func() { _ = tx.Rollback() }()
			if !s.cockroach {
				if err := lockPGFrictionInsightDateTx(ctx, tx, insight.DateFrom); err != nil {
					return 0, mapPGWriteError("locking friction insight date", err)
				}
			}
			if hasRev {
				var currentRev int
				err := tx.QueryRowContext(ctx,
					`SELECT revision FROM friction_digests WHERE date = $1`, insight.DateFrom,
				).Scan(&currentRev)
				if errors.Is(err, sql.ErrNoRows) || (err == nil && currentRev != wantRev) {
					return 0, annotationdb.ErrStaleFrictionInsight
				}
				if err != nil {
					return 0, mapPGWriteError("verifying friction digest revision", err)
				}
			}
			var id int64
			if err := tx.QueryRowContext(ctx, insertSQL, args...).Scan(&id); err != nil {
				return 0, mapPGWriteError("inserting insight", err)
			}
			if err := tx.Commit(); err != nil {
				return 0, mapPGWriteError("committing friction insight", err)
			}
			return id, nil
		}
	}
	var id int64
	if err := s.pg.QueryRowContext(ctx, insertSQL, args...).Scan(&id); err != nil {
		return 0, mapPGWriteError("inserting insight", err)
	}
	return id, nil
}

// DeleteInsight removes a dashboard insight from PG.
func (s *Store) DeleteInsight(ctx context.Context, id int64) error {
	_, err := s.pg.ExecContext(ctx,
		"DELETE FROM insights WHERE id = $1",
		id,
	)
	if err != nil {
		return mapPGWriteError(fmt.Sprintf("deleting insight %d", id), err)
	}
	return nil
}

// ListInsights returns dashboard insights in created_at order.
func (s *Store) ListInsights(
	ctx context.Context, f annotationdb.InsightFilter,
) ([]annotationdb.Insight, error) {
	pb := &paramBuilder{}
	where := buildPGInsightFilter(f, pb)
	rows, err := s.pg.QueryContext(ctx,
		`SELECT id, type, date_from, date_to,
			project, agent, model, prompt, content,
			kind, schema_version, template_id,
			template_version, aggregate_hash, cache_key,
			cache_status, provenance_json, structured_json,
			created_at
		 FROM insights
		 WHERE `+where+`
		 ORDER BY created_at DESC, id DESC
		 LIMIT `+strconv.Itoa(maxPGInsights),
		pb.args...,
	)
	if err != nil {
		return nil, fmt.Errorf("querying insights: %w", err)
	}
	defer rows.Close()

	insights := make([]annotationdb.Insight, 0)
	for rows.Next() {
		row, err := scanPGInsight(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning insight: %w", err)
		}
		insights = append(insights, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if !s.FrictionAvailable() && len(insights) > 0 {
		filtered := insights[:0]
		for _, row := range insights {
			stale, err := s.isFrictionReviewInsightStaleReadOnly(ctx, row)
			if err != nil {
				return nil, err
			}
			if !stale {
				filtered = append(filtered, row)
			}
		}
		insights = filtered
	}
	return insights, nil
}

// GetInsight returns a single insight by ID.
func (s *Store) GetInsight(
	ctx context.Context, id int64,
) (*annotationdb.Insight, error) {
	row := s.pg.QueryRowContext(ctx,
		`SELECT id, type, date_from, date_to,
			project, agent, model, prompt, content,
			kind, schema_version, template_id,
			template_version, aggregate_hash, cache_key,
			cache_status, provenance_json, structured_json,
			created_at
		 FROM insights
		 WHERE id = $1`,
		id,
	)
	insight, err := scanPGInsight(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting insight %d: %w", id, err)
	}
	stale, err := s.isFrictionReviewInsightStaleReadOnly(ctx, insight)
	if err != nil {
		return nil, err
	}
	if stale {
		return nil, nil
	}
	return &insight, nil
}

// GetCachedInsight returns the newest insight with the cache key.
func (s *Store) GetCachedInsight(
	ctx context.Context, cacheKey string,
) (*annotationdb.Insight, error) {
	if strings.TrimSpace(cacheKey) == "" {
		return nil, nil
	}
	row := s.pg.QueryRowContext(ctx,
		`SELECT id, type, date_from, date_to,
			project, agent, model, prompt, content,
			kind, schema_version, template_id,
			template_version, aggregate_hash, cache_key,
			cache_status, provenance_json, structured_json,
			created_at
		 FROM insights
		 WHERE cache_key = $1
		 ORDER BY created_at DESC, id DESC
		 LIMIT 1`,
		cacheKey,
	)
	insight, err := scanPGInsight(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting cached insight: %w", err)
	}
	stale, err := s.isFrictionReviewInsightStaleReadOnly(ctx, insight)
	if err != nil {
		return nil, err
	}
	if stale {
		return nil, nil
	}
	return &insight, nil
}

// RenameSession updates the visible session name in PG.
func (s *Store) RenameSession(ctx context.Context,
	id string, displayName *string,
) error {
	_, err := s.pg.ExecContext(ctx,
		`UPDATE sessions
		 SET display_name = $2,
		     updated_at = NOW()
		 WHERE id = $1 AND deleted_at IS NULL`,
		id, displayName,
	)
	if err != nil {
		return mapPGWriteError("renaming session "+id, err)
	}
	return nil
}

// SoftDeleteSession moves a session to user trash.
func (s *Store) SoftDeleteSession(ctx context.Context, id string) error {
	_, err := s.SoftDeleteSessions(ctx, []string{id})
	return err
}

func pgSubagentTree(roots string) string {
	return `s.id IN (
		WITH RECURSIVE tree(id) AS (
			SELECT s.id FROM sessions s WHERE ` + roots + `
			UNION
			SELECT child.id FROM sessions child JOIN tree ON child.parent_session_id = tree.id
			WHERE child.relationship_type = 'subagent'
		)
		SELECT id FROM tree
	)`
}

var pgTrashedSubagentTree = pgSubagentTree("s.id = $1") +
	` AND s.deleted_at = (SELECT deleted_at FROM sessions WHERE id = $1)`

// SoftDeleteSessions moves multiple sessions and their subagents to user trash.
func (s *Store) SoftDeleteSessions(ctx context.Context, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	return retryPGCuration(ctx, func() (int, error) { return s.softDeleteSessions(ctx, ids) })
}

func (s *Store) softDeleteSessions(ctx context.Context, ids []string) (int, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return 0, mapPGWriteError("begin soft-delete tx", err)
	}
	defer func() { _ = tx.Rollback() }()
	trashed, err := queryStrings(ctx, tx,
		`UPDATE sessions s SET deleted_at = date_trunc('milliseconds', NOW()),
		 deletion_cause = NULL, updated_at = NOW()
		 WHERE s.deleted_at IS NULL AND `+pgSubagentTree("s.id = ANY($1) AND s.deleted_at IS NULL")+`
		 RETURNING s.id`, ids)
	if err != nil {
		return 0, mapPGWriteError("soft deleting sessions", err)
	}
	if len(trashed) > 0 {
		if err := reconcilePGFrictionForSessionsTx(ctx, tx, trashed, false); err != nil {
			return 0, mapPGWriteError("reconciling friction for trashed sessions", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, mapPGWriteError("commit soft-delete tx", err)
	}
	return len(trashed), nil
}

// RestoreSession restores a trashed session and invalidates source freshness
// so changes made while it was trashed are parsed.
func (s *Store) RestoreSession(ctx context.Context, id string) (int64, error) {
	return retryPGCuration(ctx, func() (int64, error) { return s.restoreSession(ctx, id) })
}

func (s *Store) restoreSession(ctx context.Context, id string) (int64, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return 0, mapPGWriteError("begin restore transaction", err)
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := queryStrings(ctx, tx, "SELECT s.id FROM sessions s WHERE "+pgTrashedSubagentTree+" ORDER BY s.id FOR UPDATE", id)
	if err != nil {
		return 0, mapPGWriteError("locking trashed sessions", err)
	}
	var (
		n        int64
		restored []string
	)
	for _, member := range ids {
		count, err := restorePGSessionTx(ctx, tx, member)
		if err != nil {
			return 0, mapPGWriteError("restoring session "+member, err)
		}
		if count > 0 {
			restored = append(restored, member)
		}
		n += count
	}
	if len(restored) > 0 {
		if err := reconcilePGFrictionForSessionsWithSeatsTx(ctx, tx, restored, false, s.frictionSeatPatternsSlice()); err != nil {
			return 0, mapPGWriteError("reconciling friction for restored sessions", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, mapPGWriteError("committing restore transaction", err)
	}
	return n, nil
}

// Restoring one member ends the old whole-thread trash action. Leave other
// materialized members in trash, and retain the source scope baseline so a
// subsequent push cannot undo this PostgreSQL curation decision.
func restorePGSessionTx(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	// Cap the version at the stale marker instead of overwriting it. Any
	// version below CurrentDataVersion marks the row stale for a reparse, but
	// a session parsed before a counting change keeps its older version so
	// usage readers still correct the totals it stored.
	res, err := tx.ExecContext(ctx, `UPDATE sessions
		SET deleted_at = NULL, deletion_cause = NULL,
			data_version = CASE WHEN EXISTS (SELECT 1 FROM image_text WHERE session_id = $1) THEN GREATEST(LEAST(data_version, $2::int), $3::int) ELSE LEAST(data_version, $2::int) END, updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NOT NULL`,
		id, max(db.CurrentDataVersion()-1, 0), db.ImageTextDataVersion)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n > 0 {
		_, err = tx.ExecContext(ctx, `UPDATE sessions scope
			SET trash_includes_codex_pages = FALSE, updated_at = NOW()
			FROM sessions candidate
			WHERE candidate.id = $1 AND candidate.provenance_kind = 'legacy'
				AND scope.provenance_kind = 'legacy' AND scope.trash_includes_codex_pages
				AND scope.agent = candidate.agent
				AND (scope.id = candidate.id OR (left(right(candidate.id, 37), 1) = '_'
					AND scope.id = left(candidate.id, -37)))
				AND `+pgCodexScopeOwnerMatchSQL, id)
		if err != nil {
			return 0, err
		}
	}
	return n, nil
}

// DeleteSessionIfTrashed permanently deletes a trashed session.
func (s *Store) DeleteSessionIfTrashed(ctx context.Context,
	id string,
) (int64, error) {
	return retryPGCuration(ctx, func() (int64, error) { return s.deleteSessionIfTrashed(ctx, id) })
}

func (s *Store) deleteSessionIfTrashed(ctx context.Context, id string) (int64, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return 0, mapPGWriteError(
			"begin delete-if-trashed tx for "+id,
			err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	sessionIDs, excludedIDs, scopedIDs, err := readPGTrashedSessionExclusions(
		ctx, tx,
		pgTrashedSubagentTree,
		id,
	)
	if err != nil {
		return 0, mapPGWriteError(
			"locking trashed session "+id,
			err,
		)
	}
	if len(sessionIDs) == 0 {
		return 0, nil
	}

	if err := insertPGTrashedSessionExclusions(ctx, tx, excludedIDs, scopedIDs); err != nil {
		return 0, mapPGWriteError(
			"recording excluded trashed session "+id,
			err,
		)
	}

	n, err := deletePGTrashedSessionRows(ctx, tx, sessionIDs)
	if err != nil {
		return 0, mapPGWriteError(
			"deleting trashed session "+id, err,
		)
	}
	if err := deletePGExcludedTrashedSessionRows(ctx, tx, excludedIDs); err != nil {
		return 0, mapPGWriteError(
			"purging excluded session aliases for "+id, err,
		)
	}
	if err := tx.Commit(); err != nil {
		return 0, mapPGWriteError(
			"commit delete-if-trashed "+id,
			err,
		)
	}
	return n, nil
}

// ListTrashedSessions returns trashed sessions in most-recent order.
func (s *Store) ListTrashedSessions(
	ctx context.Context,
) ([]db.Session, error) {
	rows, err := s.pg.QueryContext(ctx,
		"SELECT "+pgSessionCols+
			" FROM sessions WHERE deleted_at IS NOT NULL"+
			" ORDER BY deleted_at DESC, "+listingdb.TrashedWithParentSQL,
	)
	if err != nil {
		return nil, fmt.Errorf("querying trashed sessions: %w", err)
	}
	defer rows.Close()
	return scanPGSessionRows(rows)
}

// EmptyTrash permanently deletes every trashed session.
func (s *Store) EmptyTrash(ctx context.Context) (int, error) {
	return s.emptyTrash(ctx, false)
}

func (s *Store) emptyTrash(ctx context.Context, legacyOnly bool) (int, error) {
	return retryPGCuration(ctx, func() (int, error) { return s.emptyTrashOnce(ctx, legacyOnly) })
}

func (s *Store) emptyTrashOnce(ctx context.Context, legacyOnly bool) (int, error) {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return 0, mapPGWriteError("begin empty-trash tx", err)
	}
	defer func() { _ = tx.Rollback() }()

	where := "s.deleted_at IS NOT NULL"
	if legacyOnly {
		where += " AND s.provenance_kind='legacy'"
	}
	sessionIDs, excludedIDs, scopedIDs, err := readPGTrashedSessionExclusions(
		ctx, tx, where,
	)
	if err != nil {
		return 0, mapPGWriteError("locking trashed sessions", err)
	}
	if len(sessionIDs) == 0 {
		if err := tx.Commit(); err != nil {
			return 0, mapPGWriteError("commit empty-trash", err)
		}
		return 0, nil
	}

	if err := insertPGTrashedSessionExclusions(ctx, tx, excludedIDs, scopedIDs); err != nil {
		return 0, mapPGWriteError("recording excluded trashed sessions", err)
	}

	n, err := deletePGTrashedSessionRows(ctx, tx, sessionIDs)
	if err != nil {
		return 0, mapPGWriteError("emptying trash", err)
	}
	if legacyOnly {
		err = deleteLegacyExcludedSessionRows(ctx, tx, excludedIDs)
	} else {
		err = deletePGExcludedTrashedSessionRows(ctx, tx, excludedIDs)
	}
	if err != nil {
		return 0, mapPGWriteError("purging excluded trashed session aliases", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, mapPGWriteError("commit empty-trash", err)
	}
	return int(n), nil
}

func readPGTrashedSessionExclusions(
	ctx context.Context, tx *sql.Tx, where string, args ...any,
) ([]string, []string, []string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT s.id, sa.alias_id, rsa.session_id, rsaa.alias_id, s.trash_includes_codex_pages
		 FROM sessions s
		 LEFT JOIN session_aliases sa ON sa.session_id = s.id
		 LEFT JOIN session_aliases rsa ON rsa.alias_id = s.id
		 LEFT JOIN session_aliases rsaa ON rsaa.session_id = rsa.session_id
		 WHERE `+where+`
		 FOR UPDATE OF s`,
		args...,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()

	sessionIDs := []string{}
	scopedIDs := []string{}
	excludedIDs := []string{}
	sessionSeen := map[string]struct{}{}
	excludedSeen := map[string]struct{}{}
	addExcludedID := func(id string) {
		if id == "" {
			return
		}
		if _, ok := excludedSeen[id]; ok {
			return
		}
		excludedSeen[id] = struct{}{}
		excludedIDs = append(excludedIDs, id)
	}
	for rows.Next() {
		var id string
		var scope bool
		var aliasID sql.NullString
		var reverseSessionID sql.NullString
		var reverseAliasID sql.NullString
		if err := rows.Scan(
			&id, &aliasID, &reverseSessionID, &reverseAliasID, &scope,
		); err != nil {
			return nil, nil, nil, err
		}
		if _, ok := sessionSeen[id]; !ok {
			sessionSeen[id] = struct{}{}
			sessionIDs = append(sessionIDs, id)
			if scope {
				scopedIDs = append(scopedIDs, id)
			}
		}
		addExcludedID(id)
		if aliasID.Valid {
			addExcludedID(aliasID.String)
		}
		if reverseSessionID.Valid {
			addExcludedID(reverseSessionID.String)
		}
		if reverseAliasID.Valid {
			addExcludedID(reverseAliasID.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	rows.Close()
	if len(scopedIDs) > 0 {
		children, err := tx.QueryContext(ctx, `SELECT candidate.id FROM sessions candidate
			JOIN sessions scope ON scope.id = left(candidate.id, -37)
			WHERE candidate.provenance_kind = 'legacy' AND left(right(candidate.id, 37), 1) = '_'
				AND scope.id = ANY($1) AND scope.agent = candidate.agent
				AND `+pgCodexScopeOwnerMatchSQL+`
			ORDER BY candidate.id FOR UPDATE OF candidate`, scopedIDs)
		if err != nil {
			return nil, nil, nil, err
		}
		defer children.Close()
		for children.Next() {
			var id string
			if err := children.Scan(&id); err != nil {
				return nil, nil, nil, err
			}
			if _, ok := sessionSeen[id]; !ok {
				sessionIDs = append(sessionIDs, id)
			}
			// The owned thread exclusion covers this page. EmptyTrash may
			// also have selected it above; neither path should turn inherited
			// scope into a global exact-ID exclusion.
			delete(excludedSeen, id)
		}
		if err := children.Err(); err != nil {
			return nil, nil, nil, err
		}
		excludedIDs = slices.DeleteFunc(excludedIDs, func(id string) bool {
			_, keep := excludedSeen[id]
			return !keep
		})
	}
	return sessionIDs, excludedIDs, scopedIDs, nil
}

func deletePGTrashedSessionRows(
	ctx context.Context, tx *sql.Tx, ids []string,
) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	var hasCommitLinks bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('commit_links') IS NOT NULL`).Scan(&hasCommitLinks); err != nil {
		return 0, err
	}
	if hasCommitLinks {
		if _, err := tx.ExecContext(ctx, `DELETE FROM commit_links
			WHERE session_id = ANY($1) AND call_index <> -1`, ids); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE commit_links
			SET retained=TRUE,turn_ordinal=NULL,turn_text=''
			WHERE session_id = ANY($1) AND call_index = -1`, ids); err != nil {
			return 0, err
		}
	}
	deleted, err := queryStrings(ctx, tx,
		`DELETE FROM sessions
		 WHERE id = ANY($1)
		 RETURNING id`,
		ids,
	)
	if err != nil {
		return 0, err
	}
	if err := reconcilePGFrictionForSessionsTx(ctx, tx, deleted, true); err != nil {
		return 0, err
	}
	return int64(len(deleted)), nil
}

func deletePGExcludedTrashedSessionRows(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var hasCommitLinks bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('commit_links') IS NOT NULL`).Scan(&hasCommitLinks); err != nil {
		return err
	}
	if hasCommitLinks {
		deleted, err := deletePGExcludedSessionRows(ctx, tx, ids)
		if err != nil {
			return err
		}
		return reconcilePGFrictionForSessionsTx(ctx, tx, deleted, true)
	}
	deleted, err := queryStrings(ctx, tx, `DELETE FROM sessions WHERE id = ANY($1) RETURNING id`, ids)
	if err != nil {
		return err
	}
	return reconcilePGFrictionForSessionsTx(ctx, tx, deleted, true)
}

package annotationdb

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
)

// ErrStaleFrictionInsight reports that the friction digest revision changed
// (or was removed) while a friction_review insight was being generated.
var ErrStaleFrictionInsight = errors.New("friction digest changed while generating summary")

// FrictionDigestRevisionFromProvenance extracts source_versions.friction_digest_revision
// from a canned insight's provenance JSON, if present and valid.
func FrictionDigestRevisionFromProvenance(provJSON string) (int, bool) {
	return friction.DigestRevisionFromProvenance(provJSON)
}

// Insight represents a row in the insights table.
type Insight struct {
	ID              int64   `json:"id"`
	Type            string  `json:"type"`
	DateFrom        string  `json:"date_from"`
	DateTo          string  `json:"date_to"`
	Project         *string `json:"project"`
	Agent           string  `json:"agent"`
	Model           *string `json:"model"`
	Prompt          *string `json:"prompt"`
	Content         string  `json:"content"`
	Kind            string  `json:"kind,omitempty"`
	SchemaVersion   string  `json:"schema_version,omitempty"`
	TemplateID      string  `json:"template_id,omitempty"`
	TemplateVersion string  `json:"template_version,omitempty"`
	AggregateHash   string  `json:"aggregate_hash,omitempty"`
	CacheKey        string  `json:"cache_key,omitempty"`
	CacheStatus     string  `json:"cache_status,omitempty"`
	ProvenanceJSON  string  `json:"provenance_json,omitempty"`
	StructuredJSON  string  `json:"structured_json,omitempty"`
	CreatedAt       string  `json:"created_at"`
}

// InsightFilter specifies how to query insights.
type InsightFilter struct {
	Type       string // "daily_activity" or "agent_analysis"
	Project    string // "" = no filter
	GlobalOnly bool   // true = project IS NULL only
	DateFrom   string // YYYY-MM-DD, "" = no filter
	DateTo     string // YYYY-MM-DD, "" = no filter
}

const insightBaseCols = `id, type, date_from, date_to,
	project, agent, model, prompt, content,
	kind, schema_version, template_id, template_version,
	aggregate_hash, cache_key, cache_status,
	provenance_json, structured_json, created_at`

func scanInsightRow(rs db.RowScanner) (Insight, error) {
	var s Insight
	err := rs.Scan(
		&s.ID, &s.Type, &s.DateFrom, &s.DateTo,
		&s.Project, &s.Agent,
		&s.Model, &s.Prompt, &s.Content,
		&s.Kind, &s.SchemaVersion, &s.TemplateID,
		&s.TemplateVersion, &s.AggregateHash, &s.CacheKey,
		&s.CacheStatus, &s.ProvenanceJSON, &s.StructuredJSON,
		&s.CreatedAt,
	)
	return s, err
}

func buildInsightFilter(
	f InsightFilter,
) (string, []any) {
	var preds []string
	var args []any

	if f.Type != "" {
		preds = append(preds, "type = ?")
		args = append(args, f.Type)
	}
	if f.GlobalOnly {
		preds = append(preds, "project IS NULL")
	} else if f.Project != "" {
		preds = append(preds, "project = ?")
		args = append(args, f.Project)
	}
	if f.DateFrom != "" {
		preds = append(preds, "date_from >= ?")
		args = append(args, f.DateFrom)
	}
	if f.DateTo != "" {
		preds = append(preds, "date_to <= ?")
		args = append(args, f.DateTo)
	}

	if len(preds) == 0 {
		return "1=1", nil
	}
	return strings.Join(preds, " AND "), args
}

// InsightGenerationAvailable reports whether this archive can persist a
// generated insight. Check before invoking an agent, not only when saving.
func (store *Annotation) InsightGenerationAvailable() bool {
	return !store.ReadOnly() && !store.UsageOnlyStorage()
}

// InsertInsight inserts an insight and returns its ID. For friction_review
// insights carrying a digest revision in provenance_json, the revision is
// verified inside the same transaction so a concurrent trash, restore, or
// permanent deletion cannot leave a stale summary stored.
func (store *Annotation) InsertInsight(ctx context.Context, s Insight) (int64, error) {
	if err := store.RequireDerivedTextStorage("insights"); err != nil {
		return 0, err
	}
	const insertSQL = `
		INSERT INTO insights (
			type, date_from, date_to, project,
			agent, model, prompt, content,
			kind, schema_version, template_id,
			template_version, aggregate_hash, cache_key,
			cache_status, provenance_json, structured_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	args := []any{
		s.Type, s.DateFrom, s.DateTo, s.Project,
		s.Agent, s.Model, s.Prompt, s.Content,
		s.Kind, s.SchemaVersion, s.TemplateID,
		s.TemplateVersion, s.AggregateHash, s.CacheKey,
		s.CacheStatus, s.ProvenanceJSON, s.StructuredJSON,
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()

	if s.Type == "llm_canned" && s.Kind == "friction_review" &&
		s.DateFrom != "" && s.DateFrom == s.DateTo {
		if wantRev, ok := FrictionDigestRevisionFromProvenance(s.ProvenanceJSON); ok {
			tx, err := store.Writer().BeginTx(ctx, nil)
			if err != nil {
				return 0, fmt.Errorf("beginning friction insight tx: %w", err)
			}
			defer func() { _ = tx.Rollback() }()
			var currentRev int
			err = tx.QueryRowContext(ctx,
				`SELECT revision FROM friction_digests WHERE date = ?`, s.DateFrom,
			).Scan(&currentRev)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && currentRev != wantRev) {
				return 0, ErrStaleFrictionInsight
			}
			if err != nil {
				return 0, fmt.Errorf("verifying friction digest revision: %w", err)
			}
			res, err := tx.ExecContext(ctx, insertSQL, args...)
			if err != nil {
				return 0, fmt.Errorf("inserting insight: %w", err)
			}
			id, err := res.LastInsertId()
			if err != nil {
				return 0, fmt.Errorf("reading inserted insight id: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return 0, fmt.Errorf("committing friction insight: %w", err)
			}
			return id, nil
		}
	}

	res, err := store.Writer().Exec(ctx, insertSQL, args...)
	if err != nil {
		return 0, fmt.Errorf("inserting insight: %w", err)
	}
	return res.LastInsertId()
}

// GetCachedInsight returns the newest insight saved with cacheKey.
// Returns nil, nil if no cache entry exists.
func (store *Annotation) GetCachedInsight(
	ctx context.Context, cacheKey string,
) (*Insight, error) {
	if strings.TrimSpace(cacheKey) == "" {
		return nil, nil
	}
	row := store.Reader().QueryRowContext(
		ctx,
		"SELECT "+insightBaseCols+
			" FROM insights WHERE cache_key = ?"+
			" ORDER BY created_at DESC, id DESC LIMIT 1",
		cacheKey,
	)
	s, err := scanInsightRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf(
			"getting cached insight: %w", err,
		)
	}
	if store.ReadOnly() {
		stale, err := store.isFrictionReviewInsightStaleReadOnly(ctx, s)
		if err != nil {
			return nil, err
		}
		if stale {
			return nil, nil
		}
	}
	return &s, nil
}

const maxInsights = 500

// ListInsights returns insights matching the filter,
// ordered by created_at DESC, capped at 500 rows.
func (store *Annotation) ListInsights(
	ctx context.Context, f InsightFilter,
) ([]Insight, error) {
	where, args := buildInsightFilter(f)
	query := "SELECT " + insightBaseCols +
		" FROM insights WHERE " + where +
		" ORDER BY created_at DESC, id DESC" +
		" LIMIT " + strconv.Itoa(maxInsights)

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying insights: %w", err)
	}
	defer rows.Close()

	var insights []Insight
	for rows.Next() {
		s, err := scanInsightRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning insight: %w", err)
		}
		insights = append(insights, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if store.ReadOnly() && len(insights) > 0 {
		filtered := insights[:0]
		for _, s := range insights {
			stale, err := store.isFrictionReviewInsightStaleReadOnly(ctx, s)
			if err != nil {
				return nil, err
			}
			if !stale {
				filtered = append(filtered, s)
			}
		}
		insights = filtered
	}
	return insights, nil
}

// GetInsight returns a single insight by ID.
// Returns nil, nil if not found.
func (store *Annotation) GetInsight(
	ctx context.Context, id int64,
) (*Insight, error) {
	row := store.Reader().QueryRowContext(
		ctx,
		"SELECT "+insightBaseCols+
			" FROM insights WHERE id = ?",
		id,
	)
	s, err := scanInsightRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf(
			"getting insight %d: %w", id, err,
		)
	}
	if store.ReadOnly() {
		stale, err := store.isFrictionReviewInsightStaleReadOnly(ctx, s)
		if err != nil {
			return nil, err
		}
		if stale {
			return nil, nil
		}
	}
	return &s, nil
}

// isFrictionReviewInsightStaleReadOnly mirrors the PostgreSQL read-only stale
// check so a read-only SQLite archive never serves pre-upgrade deleted or
// trashed session text from saved friction_review insights while still serving
// clean, revision-matched summaries generated after a session was trashed.
func (store *Annotation) isFrictionReviewInsightStaleReadOnly(ctx context.Context, insight Insight) (bool, error) {
	if insight.Type != "llm_canned" || insight.Kind != "friction_review" ||
		insight.DateFrom == "" || insight.DateFrom != insight.DateTo {
		return false, nil
	}
	var (
		rawSnap         string
		rev             int
		sessionsScanned int
	)
	err := store.Reader().QueryRowContext(ctx,
		`SELECT snapshot_json, revision, sessions_scanned FROM friction_digests WHERE date = ?`,
		insight.DateFrom,
	).Scan(&rawSnap, &rev, &sessionsScanned)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking friction insight digest for %s: %w", insight.DateFrom, err)
	}
	wantRev, hasRev := FrictionDigestRevisionFromProvenance(insight.ProvenanceJSON)
	if hasRev && rev != wantRev {
		return true, nil
	}

	var (
		snap    friction.StoredSnapshot
		hasSnap bool
	)
	trimmed := strings.TrimSpace(rawSnap)
	if trimmed != "" && trimmed != "{}" {
		snap, err = friction.DecodeStoredSnapshot([]byte(rawSnap))
		if err != nil {
			return false, fmt.Errorf("decoding friction snapshot for %s: %w", insight.DateFrom, err)
		}
		hasSnap = true
	}
	skippedSet := make(map[string]bool, len(snap.SessionsSkipped))
	for _, id := range snap.SessionsSkipped {
		if id != "" {
			skippedSet[id] = true
		}
	}

	var (
		deletedMembers int
		trashedMembers int
		liveScanned    int
	)
	memberRows, err := store.Reader().QueryContext(ctx, `
		SELECT ds.subject_id,
		       (s.id IS NULL) AS deleted,
		       (s.id IS NOT NULL AND s.deleted_at IS NOT NULL) AS trashed
		FROM friction_digest_sessions ds
		LEFT JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.date = ? AND ds.subject_kind = 'session'`,
		insight.DateFrom,
	)
	if err != nil {
		return false, fmt.Errorf("checking friction insight member freshness for %s: %w", insight.DateFrom, err)
	}
	defer memberRows.Close()
	for memberRows.Next() {
		var (
			id               string
			deleted, trashed bool
		)
		if err := memberRows.Scan(&id, &deleted, &trashed); err != nil {
			return false, fmt.Errorf("scanning friction insight member freshness for %s: %w", insight.DateFrom, err)
		}
		switch {
		case deleted:
			deletedMembers++
		case trashed:
			trashedMembers++
		default:
			if !skippedSet[id] {
				liveScanned++
			}
		}
	}
	if err := memberRows.Err(); err != nil {
		return false, fmt.Errorf("checking friction insight member freshness for %s: %w", insight.DateFrom, err)
	}
	if err := memberRows.Close(); err != nil {
		return false, fmt.Errorf("checking friction insight member freshness for %s: %w", insight.DateFrom, err)
	}
	if deletedMembers > 0 {
		return true, nil
	}
	if trashedMembers > 0 && (!hasRev || sessionsScanned > liveScanned) {
		return true, nil
	}

	if !hasSnap {
		return false, nil
	}
	checkIDs := map[string]bool{}
	for _, sig := range snap.Signals {
		if cmp.Or(sig.SubjectKind, friction.SubjectSession) == friction.SubjectSession && sig.SubjectID != "" {
			checkIDs[sig.SubjectID] = true
		}
	}
	for _, id := range snap.SessionsSkipped {
		if id != "" {
			checkIDs[id] = true
		}
	}
	if len(checkIDs) == 0 {
		return false, nil
	}
	allIDs := slices.Sorted(maps.Keys(checkIDs))
	liveCount := 0
	for chunk := range slices.Chunk(allIDs, db.MaxSQLVars) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		var n int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sessions WHERE deleted_at IS NULL AND id IN (`+ph+`)`, args...,
		).Scan(&n); err != nil {
			return false, fmt.Errorf("checking live sessions for friction insight %s: %w", insight.DateFrom, err)
		}
		liveCount += n
	}
	if liveCount < len(allIDs) {
		return true, nil
	}
	digestSigs := map[string]map[friction.FindingSignature]int{}
	friction.AccumulateDigestSignalSignatures(digestSigs, snap, func(string) bool { return true })
	if len(digestSigs) == 0 {
		return false, nil
	}
	currentSigs, err := db.LoadSQLiteFindingSignatures(ctx, store.Reader(), slices.Sorted(maps.Keys(digestSigs)), store.ArchiveContent())
	if err != nil {
		return false, fmt.Errorf("checking friction signal freshness for insight %s: %w", insight.DateFrom, err)
	}
	return len(friction.StaleSignalSessionIDs(digestSigs, currentSigs)) > 0, nil
}

// CopyInsightsFrom copies all insights from the database at
// sourcePath into this database using ATTACH/DETACH.
func (store *Annotation) CopyInsightsFrom(ctx context.Context, sourcePath string) error {
	if err := store.RequireDerivedTextStorage("insights"); err != nil {
		return err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()

	// Pin a single connection for the ATTACH/INSERT/DETACH
	// sequence. database/sql's pool doesn't guarantee the
	// same underlying connection across separate Exec calls,
	// and ATTACH is connection-scoped.
	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(
			ctx, conn, "DETACH DATABASE old_db",
		)
	}()

	hasCol := func(name string) bool {
		var count int
		err := conn.QueryRowContext(ctx,
			`SELECT count(*)
			 FROM old_db.pragma_table_info('insights')
			 WHERE name = ?`,
			name,
		).Scan(&count)
		return err == nil && count > 0
	}
	colExpr := func(name string) string {
		if hasCol(name) {
			return "COALESCE(" + name + ", '')"
		}
		return "''"
	}

	_, err = conn.ExecContext(ctx, `
		INSERT OR IGNORE INTO insights
			(id, type, date_from, date_to, project,
			 agent, model, prompt, content,
			 kind, schema_version, template_id,
			 template_version, aggregate_hash, cache_key,
			 cache_status, provenance_json, structured_json,
			 created_at)
		SELECT id, type, date_from, date_to, project,
			agent, model, prompt, content,
			`+colExpr("kind")+`,
			`+colExpr("schema_version")+`,
			`+colExpr("template_id")+`,
			`+colExpr("template_version")+`,
			`+colExpr("aggregate_hash")+`,
			`+colExpr("cache_key")+`,
			`+colExpr("cache_status")+`,
			`+colExpr("provenance_json")+`,
			`+colExpr("structured_json")+`,
			created_at
		FROM old_db.insights`)
	if err != nil {
		return fmt.Errorf("copying insights: %w", err)
	}
	return nil
}

// DeleteInsight removes an insight by ID.
func (store *Annotation) DeleteInsight(ctx context.Context, id int64) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	_, err := store.Writer().Exec(ctx,
		"DELETE FROM insights WHERE id = ?", id,
	)
	return err
}

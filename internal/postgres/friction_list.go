package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
)

func pgNullIntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	return new(int(v.Int64))
}

// ListFrictionFindings mirrors internal/db/frictiondb/friction_list.go.
func (s *Store) ListFrictionFindings(
	ctx context.Context, f frictiondb.FrictionFindingFilter,
) ([]db.FrictionFinding, string, error) {
	limit := frictiondb.NormalizeFrictionLimit(f.Limit)
	offset, err := frictiondb.DecodeFrictionCursor(f.Cursor)
	if err != nil {
		return nil, "", err
	}
	pb := &paramBuilder{}
	preds := []string{"s.deleted_at IS NULL"}
	if f.Date != "" {
		preds = append(preds, `ff.session_id IN (SELECT subject_id FROM friction_digest_sessions
			WHERE date = `+pb.add(f.Date)+` AND subject_kind = 'session')`)
	}
	if f.Kind != "" {
		preds = append(preds, "ff.kind = "+pb.add(f.Kind))
	}
	if f.SessionID != "" {
		preds = append(preds, "ff.session_id = "+pb.add(f.SessionID))
	}
	if f.Fingerprint != "" {
		preds = append(preds, "ff.fingerprint = "+pb.add(f.Fingerprint))
	}
	limitParam := pb.add(limit + 1)
	offsetParam := pb.add(offset)
	retryCols, retryJoin := frictiondb.FrictionRetrySQL(false)
	rows, err := s.pg.QueryContext(ctx, `WITH page AS (
			SELECT ff.*, s.agent,
				(s.friction_rules_version <> '' AND s.friction_rules_version = ff.rules_version) AS finding_current
			FROM friction_findings ff JOIN sessions s ON s.id = ff.session_id
			WHERE `+strings.Join(preds, " AND ")+`
			ORDER BY ff.session_id, ff.seq, ff.id LIMIT `+limitParam+` OFFSET `+offsetParam+`
		)
		SELECT ff.session_id, ff.kind, ff.detector, ff.message_ordinal,
			ff.call_index, ff.tool_name, ff.label, ff.text, ff.evidence,
			ff.title, ff.fingerprint, ff.occurred_at, ff.seq, ff.rules_version, `+retryCols+`
		FROM page ff `+retryJoin+`
		ORDER BY ff.session_id, ff.seq, ff.id`, pb.args...)
	if err != nil {
		return nil, "", fmt.Errorf("listing friction findings: %w", err)
	}
	defer rows.Close()
	out := make([]db.FrictionFinding, 0, limit+1)
	for rows.Next() {
		var (
			r                        db.FrictionFinding
			ordinal, callIndex       sql.NullInt64
			retryOrdinal, retryIndex sql.NullInt64
			occurred                 sql.NullTime
		)
		if err := rows.Scan(&r.SessionID, &r.Kind, &r.Detector, &ordinal,
			&callIndex, &r.ToolName, &r.Label, &r.Text, &r.Evidence,
			&r.Title, &r.Fingerprint, &occurred, &r.Seq, &r.RulesVersion, &retryOrdinal, &retryIndex); err != nil {
			return nil, "", fmt.Errorf("scanning friction finding: %w", err)
		}
		r.MessageOrdinal = pgNullIntPtr(ordinal)
		r.CallIndex = pgNullIntPtr(callIndex)
		r.Retry = frictiondb.FrictionRetryPosition(retryOrdinal, retryIndex)
		if occurred.Valid {
			r.OccurredAt = new(occurred.Time.UTC())
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("listing friction findings: %w", err)
	}
	if len(out) > limit {
		return out[:limit], frictiondb.EncodeFrictionCursor(offset + limit), nil
	}
	return out, "", nil
}

// ListFrictionDigests mirrors internal/db/frictiondb/friction_list.go.
func (s *Store) ListFrictionDigests(
	ctx context.Context, from, to string,
) ([]frictiondb.FrictionDigest, error) {
	out, err := s.listFrictionDigestRows(ctx, from, to)
	if err != nil || len(out) == 0 {
		return out, err
	}
	nonLiveByDate, err := s.nonLiveDigestedSessions(ctx)
	if err != nil {
		return nil, err
	}
	if err := frictiondb.AdjustLiveDigestCounts(ctx, s, out, nonLiveByDate); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) listFrictionDigestRows(
	ctx context.Context, from, to string,
) ([]frictiondb.FrictionDigest, error) {
	pb := &paramBuilder{}
	var preds []string
	if from != "" {
		preds = append(preds, "date >= "+pb.add(from))
	}
	if to != "" {
		preds = append(preds, "date <= "+pb.add(to))
	}
	where := ""
	if len(preds) > 0 {
		where = "WHERE " + strings.Join(preds, " AND ")
	}
	rows, err := s.pg.QueryContext(ctx, `
		SELECT date, timezone, rules_version, built_at, revision,
			sessions_scanned, markdown_sha256, run_id
		FROM friction_digests `+where+`
		ORDER BY date DESC`, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("listing friction digests: %w", err)
	}
	defer rows.Close()
	out := []frictiondb.FrictionDigest{}
	for rows.Next() {
		var d frictiondb.FrictionDigest
		if err := rows.Scan(&d.Date, &d.Timezone, &d.RulesVersion, &d.BuiltAt,
			&d.Revision, &d.SessionsScanned, &d.MarkdownSHA256, &d.RunID); err != nil {
			return nil, fmt.Errorf("scanning friction digest: %w", err)
		}
		d.BuiltAt = d.BuiltAt.UTC()
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing friction digests: %w", err)
	}
	return out, nil
}

// ListFrictionPatterns mirrors internal/db/frictiondb/friction_list.go.
func (s *Store) ListFrictionPatterns(
	ctx context.Context, f frictiondb.FrictionPatternFilter,
) ([]frictiondb.FrictionPattern, string, error) {
	limit := frictiondb.NormalizeFrictionLimit(f.Limit)
	offset, err := frictiondb.DecodeFrictionCursor(f.Cursor)
	if err != nil {
		return nil, "", err
	}
	pb := &paramBuilder{}
	var basePreds []string
	if f.Kind != "" {
		basePreds = append(basePreds, "p.kind = "+pb.add(f.Kind))
	}
	issueColumns, issueJoin := s.frictionIssueSelect(ctx)
	if f.FilingState != "" {
		if !strings.Contains(issueJoin, "friction_filing_state") {
			// A schema without filing state has no pattern in any state.
			return []frictiondb.FrictionPattern{}, "", nil
		}
		basePreds = append(basePreds, "f.state = "+pb.add(f.FilingState))
	}
	if f.Fingerprints != nil {
		if len(f.Fingerprints) == 0 {
			return []frictiondb.FrictionPattern{}, "", nil
		}
		basePreds = append(basePreds, "p.fingerprint = ANY("+pb.add(f.Fingerprints)+")")
	}

	var (
		nonLiveByDate map[string]map[string]bool
		nonLiveLast   map[string]bool
	)
	if !f.IncludeNonLive {
		nonLiveByDate, err = s.nonLiveDigestedSessions(ctx)
		if err != nil {
			return nil, "", err
		}
		nonLiveLast, err = s.nonLivePatternLastSubjects(ctx, issueJoin, basePreds, pb.args)
		if err != nil {
			return nil, "", err
		}
	}

	if len(nonLiveByDate) == 0 && len(nonLiveLast) == 0 {
		preds := slices.Clone(basePreds)
		if f.Since != "" {
			preds = append(preds, "p.last_seen_date >= "+pb.add(f.Since))
		}
		if f.MinSessions > 0 {
			preds = append(preds, "p.session_count >= "+pb.add(f.MinSessions))
		}
		where := ""
		if len(preds) > 0 {
			where = "WHERE " + strings.Join(preds, " AND ")
		}
		limitParam := pb.add(limit + 1)
		offsetParam := pb.add(offset)
		out, err := s.queryFrictionPatterns(ctx, `
			SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
				p.last_seen_date, p.occurrence_count, p.session_count,
				p.last_subject_id, p.last_ordinal, `+issueColumns+`
			FROM friction_patterns p `+issueJoin+` `+where+`
			ORDER BY p.occurrence_count DESC, p.last_seen_date DESC, p.fingerprint ASC
			LIMIT `+limitParam+` OFFSET `+offsetParam, pb.args...)
		if err != nil {
			return nil, "", err
		}
		if len(out) > limit {
			return out[:limit], frictiondb.EncodeFrictionCursor(offset + limit), nil
		}
		return out, "", nil
	}

	where := ""
	if len(basePreds) > 0 {
		where = "WHERE " + strings.Join(basePreds, " AND ")
	}
	all, err := s.queryFrictionPatterns(ctx, `
		SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
			p.last_seen_date, p.occurrence_count, p.session_count,
			p.last_subject_id, p.last_ordinal, `+issueColumns+`
		FROM friction_patterns p `+issueJoin+` `+where, pb.args...)
	if err != nil {
		return nil, "", err
	}
	return frictiondb.RecomputeNonLivePatterns(ctx, s, all, nonLiveByDate, nonLiveLast, f, limit, offset)
}

func (s *Store) nonLiveDigestedSessions(ctx context.Context) (map[string]map[string]bool, error) {
	rows, err := s.pg.QueryContext(ctx, `
		SELECT ds.date, ds.subject_id
		FROM friction_digest_sessions ds
		LEFT JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.subject_kind = 'session'
		  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)`)
	if err != nil {
		return nil, fmt.Errorf("checking non-live digested friction sessions: %w", err)
	}
	defer rows.Close()
	byDate := map[string]map[string]bool{}
	for rows.Next() {
		var date, id string
		if err := rows.Scan(&date, &id); err != nil {
			return nil, fmt.Errorf("scanning non-live digested friction session: %w", err)
		}
		if byDate[date] == nil {
			byDate[date] = map[string]bool{}
		}
		byDate[date][id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checking non-live digested friction sessions: %w", err)
	}
	return byDate, nil
}

func (s *Store) nonLivePatternLastSubjects(
	ctx context.Context, issueJoin string, basePreds []string, baseArgs []any,
) (map[string]bool, error) {
	preds := append(slices.Clone(basePreds),
		`NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = p.last_subject_id AND s.deleted_at IS NULL)`,
		`NOT EXISTS (SELECT 1 FROM friction_digest_sessions ds WHERE ds.subject_id = p.last_subject_id AND ds.subject_kind = 'diagnostic')`,
	)
	rows, err := s.pg.QueryContext(ctx, `
		SELECT p.fingerprint
		FROM friction_patterns p `+issueJoin+`
		WHERE `+strings.Join(preds, " AND "), baseArgs...)
	if err != nil {
		return nil, fmt.Errorf("checking non-live friction pattern subjects: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, fmt.Errorf("scanning non-live friction pattern subject: %w", err)
		}
		out[fp] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checking non-live friction pattern subjects: %w", err)
	}
	return out, nil
}

func (s *Store) queryFrictionPatterns(
	ctx context.Context, query string, args ...any,
) ([]frictiondb.FrictionPattern, error) {
	rows, err := s.pg.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing friction patterns: %w", err)
	}
	defer rows.Close()
	out := []frictiondb.FrictionPattern{}
	for rows.Next() {
		var (
			p       frictiondb.FrictionPattern
			ordinal sql.NullInt64
			issue   frictionIssueScan
		)
		if err := rows.Scan(append([]any{
			&p.Fingerprint, &p.Kind, &p.Title, &p.FirstSeenDate,
			&p.LastSeenDate, &p.OccurrenceCount, &p.SessionCount,
			&p.LastSubjectID, &ordinal,
		}, issue.targets()...)...); err != nil {
			return nil, fmt.Errorf("scanning friction pattern: %w", err)
		}
		p.LastOrdinal = pgNullIntPtr(ordinal)
		p.Issue = issue.link(p.Fingerprint)
		p.Filing = issue.filing(p.Fingerprint)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing friction patterns: %w", err)
	}
	return out, nil
}

// LiveSessionIDs mirrors internal/db/frictiondb/friction_list.go.
func (s *Store) LiveSessionIDs(
	ctx context.Context, ids []string,
) (map[string]bool, error) {
	live := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return live, nil
	}
	rows, err := s.pg.QueryContext(ctx,
		`SELECT id FROM sessions WHERE id = ANY($1) AND deleted_at IS NULL`,
		ids)
	if err != nil {
		return nil, fmt.Errorf("checking live friction sessions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning live friction session: %w", err)
		}
		live[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("checking live friction sessions: %w", err)
	}
	return live, nil
}

var _ frictiondb.FrictionReader = (*Store)(nil)

var _ frictiondb.FrictionReader = (*Store)(nil)

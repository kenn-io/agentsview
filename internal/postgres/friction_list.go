package postgres

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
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
	if !s.FrictionAvailable() {
		staleIDs, _, staleErr := staleUnverifiedPGFindings(ctx, s.pg, f.SessionID)
		if staleErr != nil {
			if !isUndefinedTable(staleErr) {
				return nil, "", staleErr
			}
		} else if len(staleIDs) > 0 {
			preds = append(preds, "NOT (ff.id = ANY("+pb.add(staleIDs)+"))")
		}
		if f.Date != "" {
			staleAllowed, staleAllowedErr := stalePGDigestSignalSignatures(ctx, s.pg, nil)
			if staleAllowedErr != nil {
				if !isUndefinedTable(staleAllowedErr) {
					return nil, "", staleAllowedErr
				}
			} else if len(staleAllowed) > 0 {
				var rawSnap string
				err := s.pg.QueryRowContext(ctx,
					`SELECT snapshot_json FROM friction_digests WHERE date = $1`, f.Date,
				).Scan(&rawSnap)
				if err != nil && !errors.Is(err, sql.ErrNoRows) && !isUndefinedTable(err) {
					return nil, "", fmt.Errorf("reading friction digest %s for finding date filter: %w", f.Date, err)
				}
				if trimmed := strings.TrimSpace(rawSnap); trimmed != "" && trimmed != "{}" {
					snap, err := friction.DecodeStoredSnapshot([]byte(rawSnap))
					if err != nil {
						return nil, "", fmt.Errorf("decoding friction digest %s for finding date filter: %w", f.Date, err)
					}
					if dropped := friction.DroppedStaleMemberIDs(snap, staleAllowed); len(dropped) > 0 {
						preds = append(preds, "NOT (ff.session_id = ANY("+pb.add(dropped)+"))")
					}
				}
			}
		}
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
	// Close rows before querying live counts so single-connection pools
	// (MaxOpenConns=1) do not block on a second connection.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("listing friction digests: %w", err)
	}
	if !s.FrictionAvailable() && len(out) > 0 {
		staleAllowed, staleErr := stalePGDigestSignalSignatures(ctx, s.pg, nil)
		if staleErr != nil {
			if IsReadOnlyError(staleErr) {
				// Fail closed when the role cannot verify whether saved
				// digests still match current friction_findings.
				return nil, nil
			}
			if !isUndefinedTable(staleErr) {
				return nil, staleErr
			}
		}
		dates := make([]string, len(out))
		for i, d := range out {
			dates[i] = d.Date
		}
		liveRows, err := s.pg.QueryContext(ctx, `
			SELECT ds.date, ds.subject_id,
			       (s.id IS NOT NULL AND s.deleted_at IS NULL) AS live
			FROM friction_digest_sessions ds
			LEFT JOIN sessions s ON s.id = ds.subject_id
			WHERE ds.date = ANY($1) AND ds.subject_kind = 'session'`, dates)
		if err != nil {
			if !isUndefinedTable(err) {
				return nil, fmt.Errorf("checking live friction digest counts: %w", err)
			}
		} else {
			defer liveRows.Close()
			liveByDate := map[string]map[string]bool{}
			dirtyDates := map[string]bool{}
			for liveRows.Next() {
				var (
					date, id string
					live     bool
				)
				if err := liveRows.Scan(&date, &id, &live); err != nil {
					return nil, fmt.Errorf("scanning live friction digest count: %w", err)
				}
				if live {
					if liveByDate[date] == nil {
						liveByDate[date] = map[string]bool{}
					}
					liveByDate[date][id] = true
					if _, isStale := staleAllowed[id]; isStale {
						dirtyDates[date] = true
					}
				} else {
					dirtyDates[date] = true
				}
			}
			if err := liveRows.Err(); err != nil {
				return nil, fmt.Errorf("checking live friction digest counts: %w", err)
			}
			if err := liveRows.Close(); err != nil {
				return nil, fmt.Errorf("checking live friction digest counts: %w", err)
			}
			if len(dirtyDates) > 0 {
				snapRows, err := s.pg.QueryContext(ctx,
					`SELECT date, snapshot_json FROM friction_digests WHERE date = ANY($1)`,
					slices.Sorted(maps.Keys(dirtyDates)))
				if err != nil {
					return nil, fmt.Errorf("checking skipped friction digest sessions: %w", err)
				}
				defer snapRows.Close()
				scannedByDate := map[string]int{}
				for snapRows.Next() {
					var date, rawSnap string
					if err := snapRows.Scan(&date, &rawSnap); err != nil {
						return nil, fmt.Errorf("scanning skipped friction digest sessions: %w", err)
					}
					trimmed := strings.TrimSpace(rawSnap)
					if trimmed == "" || trimmed == "{}" {
						scannedByDate[date] = len(liveByDate[date])
						continue
					}
					snap, err := friction.DecodeStoredSnapshot([]byte(rawSnap))
					if err != nil {
						return nil, fmt.Errorf("decoding friction digest sessions for %s: %w", date, err)
					}
					liveSet := liveByDate[date]
					rebuilt, _ := friction.SanitizeSnapshotForReadOnly(
						snap, liveSet, true,
						func(id string) bool { return liveSet[id] },
						func(string) bool { return false },
						staleAllowed,
					)
					scannedByDate[date] = rebuilt.SessionsScanned
				}
				if err := snapRows.Err(); err != nil {
					return nil, fmt.Errorf("checking skipped friction digest sessions: %w", err)
				}
				for i := range out {
					if !dirtyDates[out[i].Date] {
						continue
					}
					if scanned, ok := scannedByDate[out[i].Date]; ok && scanned < out[i].SessionsScanned {
						out[i].SessionsScanned = scanned
					}
				}
			}
		}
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
	if !s.FrictionAvailable() {
		dirty, failClosed, err := s.hasDirtyFrictionPatternsReadOnly(ctx)
		if err != nil {
			return nil, "", err
		}
		if failClosed {
			return []frictiondb.FrictionPattern{}, "", nil
		}
		if dirty {
			return s.listFrictionPatternsReadOnly(ctx, f, offset, limit)
		}
	}
	pb := &paramBuilder{}
	var preds []string
	if f.Kind != "" {
		preds = append(preds, "p.kind = "+pb.add(f.Kind))
	}
	if f.Since != "" {
		preds = append(preds, "p.last_seen_date >= "+pb.add(f.Since))
	}
	if f.MinSessions > 0 {
		preds = append(preds, "p.session_count >= "+pb.add(f.MinSessions))
	}
	issueColumns, issueJoin := s.frictionIssueSelect(ctx)
	if f.FilingState != "" {
		if !strings.Contains(issueJoin, "friction_filing_state") {
			// A schema without filing state has no pattern in any state.
			return []frictiondb.FrictionPattern{}, "", nil
		}
		preds = append(preds, "f.state = "+pb.add(f.FilingState))
	}
	if f.Fingerprints != nil {
		if len(f.Fingerprints) == 0 {
			return []frictiondb.FrictionPattern{}, "", nil
		}
		preds = append(preds, "p.fingerprint = ANY("+pb.add(f.Fingerprints)+")")
	}
	where := ""
	if len(preds) > 0 {
		where = "WHERE " + strings.Join(preds, " AND ")
	}
	limitParam := pb.add(limit + 1)
	offsetParam := pb.add(offset)
	rows, err := s.pg.QueryContext(ctx, `
		SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
			p.last_seen_date, p.occurrence_count, p.session_count,
			p.last_subject_id, p.last_ordinal, `+issueColumns+`
		FROM friction_patterns p `+issueJoin+` `+where+`
		ORDER BY p.occurrence_count DESC, p.last_seen_date DESC, p.fingerprint ASC
		LIMIT `+limitParam+` OFFSET `+offsetParam, pb.args...)
	if err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	defer rows.Close()
	out := make([]frictiondb.FrictionPattern, 0, limit+1)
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
			return nil, "", fmt.Errorf("scanning friction pattern: %w", err)
		}
		p.LastOrdinal = pgNullIntPtr(ordinal)
		p.Issue = issue.link(p.Fingerprint)
		p.Filing = issue.filing(p.Fingerprint)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = frictiondb.EncodeFrictionCursor(offset + limit)
	}
	if err := s.attachPatternSources(ctx, out); err != nil {
		return nil, "", err
	}
	return out, nextCursor, nil
}

func (s *Store) attachPatternSources(ctx context.Context, patterns []frictiondb.FrictionPattern) error {
	if len(patterns) == 0 {
		return nil
	}
	if !s.frictionTablePresent(ctx, &s.runtimeState().frictionFindingsPresent, "friction_findings") {
		return nil
	}
	sessionIDs, byFP := frictiondb.PatternSourceLookup(patterns)
	if len(sessionIDs) == 0 {
		return nil
	}
	rows, err := s.pg.QueryContext(ctx, `
		SELECT session_id, kind, tool_name, label, text, title, fingerprint
		FROM friction_findings
		WHERE session_id = ANY($1)
		ORDER BY id DESC`, sessionIDs)
	if err != nil {
		return fmt.Errorf("loading friction pattern sources: %w", err)
	}
	defer rows.Close()
	var findings []db.FrictionFinding
	for rows.Next() {
		var f db.FrictionFinding
		if err := rows.Scan(&f.SessionID, &f.Kind, &f.ToolName, &f.Label, &f.Text, &f.Title, &f.Fingerprint); err != nil {
			return fmt.Errorf("scanning friction pattern source: %w", err)
		}
		findings = append(findings, f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	frictiondb.AttachPatternSources(patterns, findings, byFP)
	return nil
}

func (s *Store) hasDirtyFrictionPatternsReadOnly(ctx context.Context) (dirty, failClosed bool, err error) {
	var hasDigests, findingsUnreadable bool
	err = s.pg.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM friction_digests),
		       to_regclass('friction_findings') IS NOT NULL
		         AND NOT COALESCE(has_table_privilege(to_regclass('friction_findings'), 'SELECT'), false)`,
	).Scan(&hasDigests, &findingsUnreadable)
	if err != nil {
		if isUndefinedTable(err) {
			return false, false, nil
		}
		if isInsufficientPrivilege(err) {
			return false, true, nil
		}
		return false, false, fmt.Errorf("checking friction digests for read-only patterns: %w", err)
	}
	if findingsUnreadable {
		return false, true, nil
	}
	if !hasDigests {
		return false, false, nil
	}
	err = s.pg.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM friction_digest_sessions ds
			LEFT JOIN sessions s ON s.id = ds.subject_id
			WHERE ds.subject_kind = 'session'
			  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)
		) OR EXISTS (
			SELECT 1 FROM friction_patterns p
			LEFT JOIN sessions s ON s.id = p.last_subject_id
			WHERE p.kind <> 'diagnostic' AND p.last_subject_id <> ''
			  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)
		) OR EXISTS (
			SELECT 1 FROM friction_digests
			WHERE snapshot_json <> '' AND snapshot_json <> '{}'
			  AND snapshot_json NOT LIKE '%"counted"%'
		)`).Scan(&dirty)
	if err != nil {
		if isUndefinedTable(err) {
			return false, false, nil
		}
		if isInsufficientPrivilege(err) {
			// Fall back to snapshot recomputation, which only needs
			// friction_patterns, friction_digests, and sessions.
			return true, false, nil
		}
		return false, false, fmt.Errorf("checking dirty friction patterns: %w", err)
	}
	if dirty {
		return true, false, nil
	}
	stale, err := stalePGDigestSignalSignatures(ctx, s.pg, nil)
	if err != nil {
		if IsReadOnlyError(err) || isInsufficientPrivilege(err) {
			return false, true, nil
		}
		return false, false, err
	}
	return len(stale) > 0, false, nil
}

func (s *Store) listFrictionPatternsReadOnly(
	ctx context.Context, f frictiondb.FrictionPatternFilter, offset, limit int,
) ([]frictiondb.FrictionPattern, string, error) {
	pb := &paramBuilder{}
	var preds []string
	if f.Kind != "" {
		preds = append(preds, "p.kind = "+pb.add(f.Kind))
	}
	issueColumns, issueJoin := s.frictionIssueSelect(ctx)
	if f.FilingState != "" {
		if !strings.Contains(issueJoin, "friction_filing_state") {
			return []frictiondb.FrictionPattern{}, "", nil
		}
		preds = append(preds, "f.state = "+pb.add(f.FilingState))
	}
	if f.Fingerprints != nil {
		if len(f.Fingerprints) == 0 {
			return []frictiondb.FrictionPattern{}, "", nil
		}
		preds = append(preds, "p.fingerprint = ANY("+pb.add(f.Fingerprints)+")")
	}
	where := ""
	if len(preds) > 0 {
		where = "WHERE " + strings.Join(preds, " AND ")
	}
	rows, err := s.pg.QueryContext(ctx, `
		SELECT p.fingerprint, p.kind, p.title, p.first_seen_date,
			p.last_seen_date, p.occurrence_count, p.session_count,
			p.last_subject_id, p.last_ordinal, `+issueColumns+`
		FROM friction_patterns p `+issueJoin+` `+where, pb.args...)
	if err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	defer rows.Close()
	var candidates []frictiondb.FrictionPattern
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
			return nil, "", fmt.Errorf("scanning friction pattern: %w", err)
		}
		p.LastOrdinal = pgNullIntPtr(ordinal)
		p.Issue = issue.link(p.Fingerprint)
		p.Filing = issue.filing(p.Fingerprint)
		candidates = append(candidates, p)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, "", fmt.Errorf("listing friction patterns: %w", err)
	}
	if len(candidates) == 0 {
		return []frictiondb.FrictionPattern{}, "", nil
	}

	snapRows, err := s.pg.QueryContext(ctx, `SELECT date, snapshot_json FROM friction_digests`)
	if err != nil {
		if isInsufficientPrivilege(err) {
			return []frictiondb.FrictionPattern{}, "", nil
		}
		return nil, "", fmt.Errorf("loading friction digests for read-only patterns: %w", err)
	}
	defer snapRows.Close()
	snapshots := map[string]friction.StoredSnapshot{}
	referenced := map[string]bool{}
	for snapRows.Next() {
		var date, raw string
		if err := snapRows.Scan(&date, &raw); err != nil {
			return nil, "", err
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "{}" {
			continue
		}
		snap, err := friction.DecodeStoredSnapshot([]byte(raw))
		if err != nil {
			return nil, "", fmt.Errorf("decoding friction digest %s: %w", date, err)
		}
		snapshots[date] = snap
		for _, sig := range snap.Signals {
			if cmp.Or(sig.SubjectKind, friction.SubjectSession) == friction.SubjectSession && sig.SubjectID != "" {
				referenced[sig.SubjectID] = true
			}
		}
	}
	if err := snapRows.Err(); err != nil {
		return nil, "", err
	}
	if err := snapRows.Close(); err != nil {
		return nil, "", err
	}

	liveSessions := map[string]bool{}
	if len(referenced) > 0 {
		ids, err := queryStrings(ctx, s.pg,
			`SELECT id FROM sessions WHERE deleted_at IS NULL AND id = ANY($1)`,
			slices.Sorted(maps.Keys(referenced)))
		if err != nil {
			if isInsufficientPrivilege(err) {
				return []frictiondb.FrictionPattern{}, "", nil
			}
			return nil, "", fmt.Errorf("checking live sessions for read-only patterns: %w", err)
		}
		for _, id := range ids {
			liveSessions[id] = true
		}
	}
	hasFindings, canReadFindings, err := pgFrictionFindingsReadAccess(ctx, s.pg)
	if err != nil {
		if isInsufficientPrivilege(err) {
			return []frictiondb.FrictionPattern{}, "", nil
		}
		return nil, "", err
	}
	if hasFindings && !canReadFindings {
		return []frictiondb.FrictionPattern{}, "", nil
	}
	if hasFindings && len(liveSessions) > 0 {
		digestSigs := map[string]map[friction.FindingSignature]int{}
		for _, snap := range snapshots {
			friction.AccumulateDigestSignalSignatures(digestSigs, snap, func(sid string) bool {
				return liveSessions[sid]
			})
		}
		if len(digestSigs) > 0 {
			currentSigs, err := loadPGFindingSignatures(ctx, s.pg, slices.Sorted(maps.Keys(digestSigs)))
			if err != nil {
				if isInsufficientPrivilege(err) {
					return []frictiondb.FrictionPattern{}, "", nil
				}
				return nil, "", err
			}
			if staleIDs := friction.StaleSignalSessionIDs(digestSigs, currentSigs); len(staleIDs) > 0 {
				staleAllowed := make(map[string]map[friction.FindingSignature]int, len(staleIDs))
				for _, staleID := range staleIDs {
					staleAllowed[staleID] = currentSigs[staleID]
				}
				for date, snap := range snapshots {
					rebuilt, dirty := friction.SanitizeSnapshotForReadOnly(
						snap, liveSessions, false,
						func(id string) bool { return liveSessions[id] },
						func(string) bool { return false },
						staleAllowed,
					)
					if dirty {
						snapshots[date] = rebuilt
					}
				}
			}
		}
	}
	paged, nextCursor := frictiondb.FilterRecomputedPatterns(candidates, snapshots, liveSessions, f, offset, limit)
	if err := s.attachPatternSources(ctx, paged); err != nil {
		if !isInsufficientPrivilege(err) {
			return nil, "", err
		}
	}
	return paged, nextCursor, nil
}

var _ frictiondb.FrictionReader = (*Store)(nil)

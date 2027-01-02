package postgres

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
)

// SetFrictionSeatPatterns configures the compiled [friction] seat_patterns
// applied when restoring trashed sessions into saved friction digests.
func (s *Store) SetFrictionSeatPatterns(patterns []friction.SeatPattern) {
	cp := slices.Clone(patterns)
	s.runtimeState().frictionSeatPatterns.Store(&cp)
}

func (s *Store) frictionSeatPatternsSlice() []friction.SeatPattern {
	if p := s.runtimeState().frictionSeatPatterns.Load(); p != nil {
		return *p
	}
	return nil
}

// FrictionAvailable reports whether startup proved this role can write the
// friction review tables. pg serve runs the friction-review job only then.
func (s *Store) FrictionAvailable() bool { return s.runtimeState().frictionAvailable.Load() }

// FrictionDiagnosticsAvailable reports whether startup proved this role can
// read diagnostic events. Session review remains available without this grant.
func (s *Store) FrictionDiagnosticsAvailable() bool {
	return s.runtimeState().frictionDiagnosticsAvailable.Load()
}

func (s *Store) probeFrictionDiagnosticRead(ctx context.Context) (available bool) {
	rows, err := s.pg.QueryContext(ctx, "SELECT id FROM diagnostic_events LIMIT 0")
	if err != nil {
		if isInsufficientPrivilege(err) {
			log.Printf(
				"friction diagnostics unavailable: GRANT SELECT ON diagnostic_events TO <serve role>: %v",
				err,
			)
		} else if !isUndefinedTable(err) {
			log.Printf("friction diagnostics read probe: %v", err)
		}
		return false
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("friction diagnostics read probe: %v", err)
			available = false
		}
	}()
	if err := rows.Err(); err != nil {
		log.Printf("friction diagnostics read probe: %v", err)
		return false
	}
	return true
}

// sessionVersionColumnPG selects the engine's committed row version.
// Both values change with session updates without relying on writer versions.
func sessionVersionColumnPG(ctx context.Context, pg hostedQuerier) (string, error) {
	var version string
	if err := pg.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
		return "", fmt.Errorf("reading database engine: %w", err)
	}
	if strings.HasPrefix(version, "CockroachDB") {
		return "crdb_internal_mvcc_timestamp", nil
	}
	return "xmin", nil
}

// DetectFrictionAvailability probes review writes and diagnostic reads
// separately. A missing review table or a read-only role disables the job;
// missing diagnostic access only disables diagnostic signals, so startup
// never fails on this optional feature (spec §20).
func (s *Store) DetectFrictionAvailability(ctx context.Context) {
	s.runtimeState().frictionDiagnosticsAvailable.Store(s.probeFrictionDiagnosticRead(ctx))
	s.runtimeState().frictionIssueLinksWritable.Store(s.probeFrictionIssueLinkWrite(ctx))
	for _, table := range []string{"friction_digests", "friction_digest_sessions", "friction_digest_skipped_sessions", "friction_patterns"} {
		if !pgHasTable(ctx, s.pg, table) {
			s.runtimeState().frictionAvailable.Store(false)
			return
		}
	}
	var canReadFindings bool
	if err := s.pg.QueryRowContext(ctx, `
		SELECT to_regclass('friction_findings') IS NULL
		    OR COALESCE(has_table_privilege(to_regclass('friction_findings'), 'SELECT'), false)`,
	).Scan(&canReadFindings); err != nil {
		log.Printf("friction: findings read probe: %v", err)
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	if !canReadFindings {
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	column, err := sessionVersionColumnPG(ctx, s.pg)
	if err == nil {
		_, err = s.pg.ExecContext(ctx, "SELECT "+column+" FROM sessions LIMIT 0")
	}
	if err != nil {
		log.Printf("friction: session version probe: %v", err)
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		log.Printf("friction: capability probe: %v", err)
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO friction_digests (date, timezone, rules_version, built_at,
			sessions_scanned, snapshot_json, summary_json, markdown,
			markdown_sha256, run_id)
		VALUES ('0000-00-00', 'UTC', '', NOW(), 0, '', '', '', '', '')
		ON CONFLICT (date) DO NOTHING`)
	if err == nil {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO friction_digest_sessions (subject_id, date, subject_kind)
			VALUES ('friction-capability-probe', '0000-00-00', 'diagnostic')
			ON CONFLICT (subject_id) DO NOTHING`)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO friction_digest_skipped_sessions (subject_id, date)
			VALUES ('friction-capability-probe', '0000-00-00')
			ON CONFLICT (subject_id, date) DO NOTHING`)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `
			DELETE FROM friction_digest_skipped_sessions
			WHERE subject_id = 'friction-capability-probe' AND date = '0000-00-00'`)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO friction_patterns (fingerprint, kind, title,
				first_seen_date, last_seen_date, occurrence_count, session_count,
				last_subject_id)
			VALUES ('friction-capability-probe', 'pattern', '',
				'0000-00-00', '0000-00-00', 0, 0, 'friction-capability-probe')
			ON CONFLICT (fingerprint) DO NOTHING`)
	}
	if err == nil {
		for _, query := range []string{
			"UPDATE friction_digests SET revision = revision WHERE date = '0000-00-00'",
			"UPDATE friction_patterns SET title = title WHERE fingerprint = 'friction-capability-probe'",
		} {
			if _, err = tx.ExecContext(ctx, query); err != nil {
				break
			}
		}
	}
	if err != nil {
		if !IsReadOnlyError(err) {
			log.Printf("friction: capability probe: %v", err)
		}
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	s.runtimeState().frictionAvailable.Store(true)
}

func (s *Store) FrictionPendingDates(ctx context.Context, first, last string, loc *time.Location) ([]string, error) {
	from, _, err := db.FrictionDayBounds(first, loc)
	if err != nil {
		return nil, err
	}
	_, to, err := db.FrictionDayBounds(last, loc)
	if err != nil {
		return nil, err
	}
	rows, err := s.pg.QueryContext(ctx, `
  SELECT COALESCE(s.ended_at, s.started_at)
  FROM sessions s
  LEFT JOIN friction_digest_sessions ds ON ds.subject_id = s.id
  WHERE s.deleted_at IS NULL AND ds.subject_id IS NULL
   AND s.friction_rules_version <> ''
   AND s.friction_rules_version NOT LIKE '%:skipped'
   AND COALESCE(s.ended_at, s.started_at) >= $1
   AND COALESCE(s.ended_at, s.started_at) < $2`, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("listing pending friction dates: %w", err)
	}
	defer rows.Close()
	dates := map[string]bool{}
	for rows.Next() {
		var ts time.Time
		if err := rows.Scan(&ts); err != nil {
			return nil, err
		}
		dates[ts.In(loc).Format("2006-01-02")] = true
	}
	return slices.Sorted(maps.Keys(dates)), rows.Err()
}

const frictionSubjectsSQL = `
 WITH candidates AS (
  SELECT s.id
  FROM sessions s
  WHERE s.deleted_at IS NULL
   AND COALESCE(s.ended_at, s.started_at) >= $1
   AND COALESCE(s.ended_at, s.started_at) < $2
   AND NOT EXISTS (SELECT 1 FROM friction_digest_sessions ds WHERE ds.subject_id = s.id)
  UNION ALL
  SELECT subject_id FROM friction_digest_sessions WHERE $3 AND date = $4
 )
 SELECT s.id, s.machine, COALESCE(s.file_path, ''), s.agent,
  (s.parent_session_id IS NOT NULL AND s.relationship_type = 'subagent'),
  COALESCE(s.ended_at, s.started_at), s.friction_rules_version,
  s.%s::text
 FROM candidates c JOIN sessions s ON s.id = c.id
 WHERE s.deleted_at IS NULL`

func (s *Store) FrictionSubjectsForDate(
	ctx context.Context, date string, loc *time.Location, includeDigested bool,
) ([]frictiondb.FrictionSubject, error) {
	from, to, err := db.FrictionDayBounds(date, loc)
	if err != nil {
		return nil, err
	}
	labels, err := s.GetMachineLabels(ctx)
	if err != nil {
		return nil, err
	}
	column, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return nil, err
	}
	rows, err := s.pg.QueryContext(ctx, fmt.Sprintf(frictionSubjectsSQL, column),
		from.UTC(), to.UTC(), includeDigested, date)
	if err != nil {
		return nil, fmt.Errorf("listing friction subjects: %w", err)
	}
	defer rows.Close()
	out := []frictiondb.FrictionSubject{}
	for rows.Next() {
		var (
			sub     frictiondb.FrictionSubject
			machine string
			last    sql.NullTime
		)
		if err := rows.Scan(&sub.SubjectID, &machine, &sub.FilePath, &sub.Agent,
			&sub.IsSubAgent, &last, &sub.RulesVersion, &sub.SessionVersion); err != nil {
			return nil, fmt.Errorf("scanning friction subject: %w", err)
		}
		if last.Valid {
			sub.LastActivity = last.Time.UTC()
		}
		sub.SubjectKind = friction.SubjectSession
		sub.Machine = machine
		if label := labels[machine]; label != "" {
			sub.Machine = label
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func (s *Store) FrictionFindingsForSubjects(
	ctx context.Context, subjectIDs []string,
) ([]db.FrictionFinding, error) {
	out := []db.FrictionFinding{}
	for start := 0; start < len(subjectIDs); start += 500 {
		chunk := subjectIDs[start:min(start+500, len(subjectIDs))]
		findings, err := s.frictionFindingsChunk(ctx, chunk)
		if err != nil {
			return nil, err
		}
		out = append(out, findings...)
	}
	// PG has no rowid tiebreak; seq is unique within a session's findings.
	// Sort in Go with byte order so collation never differs from SQLite.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].Seq < out[j].Seq
	})
	return out, nil
}

func (s *Store) frictionFindingsChunk(
	ctx context.Context, subjectIDs []string,
) ([]db.FrictionFinding, error) {
	pb := &paramBuilder{}
	in := pgInPlaceholders(subjectIDs, pb)
	rows, err := s.pg.QueryContext(ctx, `
		SELECT session_id, kind, detector, message_ordinal, call_index,
			tool_name, label, text, evidence, title, fingerprint,
			occurred_at, seq, rules_version
		FROM friction_findings
		WHERE session_id IN `+in, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("loading friction findings: %w", err)
	}
	defer rows.Close()
	out := []db.FrictionFinding{}
	for rows.Next() {
		var (
			f         db.FrictionFinding
			ord, call sql.NullInt64
			occurred  sql.NullTime
		)
		if err := rows.Scan(&f.SessionID, &f.Kind, &f.Detector, &ord, &call,
			&f.ToolName, &f.Label, &f.Text, &f.Evidence, &f.Title, &f.Fingerprint,
			&occurred, &f.Seq, &f.RulesVersion); err != nil {
			return nil, fmt.Errorf("scanning friction finding: %w", err)
		}
		if ord.Valid {
			f.MessageOrdinal = new(int(ord.Int64))
		}
		if call.Valid {
			f.CallIndex = new(int(call.Int64))
		}
		if occurred.Valid {
			f.OccurredAt = new(occurred.Time.UTC())
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) SaveFrictionDigest(
	ctx context.Context, d frictiondb.FrictionDigest,
	subjects []frictiondb.FrictionDigestSubject, patterns []frictiondb.FrictionPatternUpdate,
) error {
	column, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return err
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning friction digest tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var res sql.Result
	// Serialize friction digest builds with concurrent trash, restore, and
	// permanent deletion via a schema-scoped transaction advisory lock on
	// PostgreSQL so pattern recomputations and session checks never deadlock or
	// drop concurrent updates. CockroachDB runs SERIALIZABLE transactions.
	orderedSubjects := slices.Clone(subjects)
	sort.Slice(orderedSubjects, func(i, j int) bool {
		return orderedSubjects[i].SubjectID < orderedSubjects[j].SubjectID
	})
	if !s.cockroach && column != "crdb_internal_mvcc_timestamp" {
		if err := lockPGFrictionWriteTx(ctx, tx); err != nil {
			return err
		}
	}
	versionQuery := `SELECT ` + column + `::text FROM sessions WHERE id = $1 AND deleted_at IS NULL`
	checkedIDs := map[string]bool{}
	for _, sub := range orderedSubjects {
		if sub.SessionVersion == "" {
			continue
		}
		checkedIDs[sub.SubjectID] = true
		var version string
		err := tx.QueryRowContext(ctx, versionQuery, sub.SubjectID).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			return frictiondb.ErrFrictionSubjectsChanged
		}
		if err != nil {
			return fmt.Errorf("checking friction session version: %w", err)
		}
		if version != sub.SessionVersion {
			return frictiondb.ErrFrictionSubjectsChanged
		}
	}
	skippedIDs, err := friction.SkippedSessionIDs(d.SnapshotJSON)
	if err != nil {
		return fmt.Errorf("checking skipped friction sessions for %s: %w", d.Date, err)
	}
	for _, id := range skippedIDs {
		if checkedIDs[id] {
			continue
		}
		var ok int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = $1 AND deleted_at IS NULL`, id).Scan(&ok)
		if errors.Is(err, sql.ErrNoRows) {
			return frictiondb.ErrFrictionSubjectsChanged
		}
		if err != nil {
			return fmt.Errorf("checking skipped friction session liveness %s: %w", id, err)
		}
	}
	if d.Revision <= 1 {
		res, err = tx.ExecContext(ctx, `
			INSERT INTO friction_digests (date, timezone, rules_version, built_at,
				revision, sessions_scanned, snapshot_json, summary_json, markdown,
				markdown_sha256, run_id)
			VALUES ($1, $2, $3, $4, 1, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (date) DO NOTHING`,
			d.Date, d.Timezone, d.RulesVersion, d.BuiltAt.UTC(), d.SessionsScanned,
			string(d.SnapshotJSON), string(d.SummaryJSON), string(d.Markdown),
			d.MarkdownSHA256, d.RunID)
	} else {
		res, err = tx.ExecContext(ctx, `
			UPDATE friction_digests SET timezone = $1, rules_version = $2,
				built_at = $3, revision = $4, sessions_scanned = $5,
				snapshot_json = $6, summary_json = $7, markdown = $8,
				markdown_sha256 = $9, run_id = $10
			WHERE date = $11 AND revision = $12`,
			d.Timezone, d.RulesVersion, d.BuiltAt.UTC(), d.Revision, d.SessionsScanned,
			string(d.SnapshotJSON), string(d.SummaryJSON), string(d.Markdown),
			d.MarkdownSHA256, d.RunID, d.Date, d.Revision-1)
	}
	if err != nil {
		return fmt.Errorf("writing friction digest %s: %w", d.Date, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("writing friction digest %s: %w", d.Date, err)
	} else if n == 0 {
		return frictiondb.ErrFrictionDigestConflict
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM friction_digest_skipped_sessions
		WHERE date = $1
		  AND NOT EXISTS (
		      SELECT 1 FROM sessions s
		      WHERE s.id = friction_digest_skipped_sessions.subject_id
		        AND s.deleted_at IS NOT NULL
		  )`, d.Date,
	); err != nil {
		return fmt.Errorf("clearing skipped friction sessions for %s: %w", d.Date, err)
	}
	for _, sid := range skippedIDs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO friction_digest_skipped_sessions (subject_id, date)
			VALUES ($1, $2) ON CONFLICT (subject_id, date) DO NOTHING`,
			sid, d.Date); err != nil {
			return fmt.Errorf("recording skipped friction session %s: %w", sid, err)
		}
	}
	for _, sub := range subjects {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO friction_digest_sessions (subject_id, date, subject_kind)
			VALUES ($1, $2, $3) ON CONFLICT (subject_id) DO NOTHING`,
			sub.SubjectID, sub.Date, sub.SubjectKind)
		if err != nil {
			return fmt.Errorf("recording friction subject %s: %w", sub.SubjectID, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("recording friction subject %s: %w", sub.SubjectID, err)
		} else if n == 0 {
			var date string
			if err := tx.QueryRowContext(ctx, `SELECT date FROM friction_digest_sessions WHERE subject_id = $1`, sub.SubjectID).Scan(&date); err != nil {
				return fmt.Errorf("checking friction membership: %w", err)
			}
			if date != d.Date {
				return frictiondb.ErrFrictionMembershipConflict
			}
		}
	}
	orderedPatterns := slices.Clone(patterns)
	sort.SliceStable(orderedPatterns, func(i, j int) bool {
		return orderedPatterns[i].Fingerprint < orderedPatterns[j].Fingerprint
	})
	for _, p := range orderedPatterns {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO friction_patterns (fingerprint, kind, title,
				first_seen_date, last_seen_date, occurrence_count, session_count,
				last_subject_id, last_ordinal)
			VALUES ($1, $2, $3, $4, $4, $5, 1, $6, $7)
			ON CONFLICT (fingerprint) DO UPDATE SET
				kind = EXCLUDED.kind,
				title = EXCLUDED.title,
				occurrence_count = friction_patterns.occurrence_count + EXCLUDED.occurrence_count,
				session_count = friction_patterns.session_count + LEAST(EXCLUDED.occurrence_count, 1),
				first_seen_date = LEAST(friction_patterns.first_seen_date, EXCLUDED.first_seen_date),
				last_subject_id = CASE WHEN EXCLUDED.last_seen_date >= friction_patterns.last_seen_date
					THEN EXCLUDED.last_subject_id ELSE friction_patterns.last_subject_id END,
				last_ordinal = CASE WHEN EXCLUDED.last_seen_date >= friction_patterns.last_seen_date
					THEN EXCLUDED.last_ordinal ELSE friction_patterns.last_ordinal END,
				last_seen_date = GREATEST(friction_patterns.last_seen_date, EXCLUDED.last_seen_date)`,
			p.Fingerprint, p.Kind, p.Title, p.Date, p.Occurrences, p.SubjectID, p.Ordinal); err != nil {
			return fmt.Errorf("updating friction pattern %s: %w", p.Fingerprint, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing friction digest %s: %w", d.Date, err)
	}
	return nil
}

func (s *Store) GetFrictionDigest(ctx context.Context, date string) (*frictiondb.FrictionDigest, error) {
	var (
		d                     frictiondb.FrictionDigest
		snapshot, summary, md string
	)
	err := s.pg.QueryRowContext(ctx, `
		SELECT date, timezone, rules_version, built_at, revision,
			sessions_scanned, snapshot_json, summary_json, markdown,
			markdown_sha256, run_id
		FROM friction_digests WHERE date = $1`, date,
	).Scan(&d.Date, &d.Timezone, &d.RulesVersion, &d.BuiltAt, &d.Revision,
		&d.SessionsScanned, &snapshot, &summary, &md, &d.MarkdownSHA256, &d.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading friction digest %s: %w", date, err)
	}
	d.BuiltAt = d.BuiltAt.UTC()
	d.SnapshotJSON, d.SummaryJSON, d.Markdown = []byte(snapshot), []byte(summary), []byte(md)
	ok, err := s.sanitizeDigestForRead(ctx, &d)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return &d, nil
}

// sanitizeDigestForRead strips trashed, permanently deleted, or stale-signal
// sessions from a stored digest in memory. This protects both read-only
// mirrors (which cannot run startup scrub) and writable hubs after a
// restricted push role updates sessions or findings without privileges on
// friction review tables. It returns ok=false (fail closed) when
// friction_findings exists but this role lacks SELECT on it.
func (s *Store) sanitizeDigestForRead(ctx context.Context, d *frictiondb.FrictionDigest) (bool, error) {
	hasFindings, canReadFindings, err := pgFrictionFindingsReadAccess(ctx, s.pg)
	if err != nil {
		if isInsufficientPrivilege(err) {
			return false, nil
		}
		return false, err
	}
	if hasFindings && !canReadFindings {
		return false, nil
	}
	raw := strings.TrimSpace(string(d.SnapshotJSON))
	if raw == "" || raw == "{}" {
		return true, nil
	}
	snap, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
	if err != nil {
		return false, fmt.Errorf("decoding friction snapshot for %s: %w", d.Date, err)
	}
	rows, err := s.pg.QueryContext(ctx, `
		SELECT ds.subject_id,
		       (s.id IS NOT NULL AND s.deleted_at IS NULL) AS live,
		       COALESCE(s.parent_session_id IS NOT NULL AND s.relationship_type = 'subagent', false) AS is_subagent
		FROM friction_digest_sessions ds
		LEFT JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.date = $1 AND ds.subject_kind = 'session'`, d.Date)
	if err != nil {
		if isInsufficientPrivilege(err) {
			return false, nil
		}
		return false, fmt.Errorf("checking live friction digest members for %s: %w", d.Date, err)
	}
	defer rows.Close()
	liveMembers := map[string]bool{}
	subAgent := map[string]bool{}
	dirty := false
	for rows.Next() {
		var (
			id            string
			live, isSubAg bool
		)
		if err := rows.Scan(&id, &live, &isSubAg); err != nil {
			return false, err
		}
		if live {
			liveMembers[id] = true
			subAgent[id] = isSubAg
		} else {
			dirty = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}

	extraCheck := map[string]bool{}
	for _, sig := range snap.Signals {
		if cmp.Or(sig.SubjectKind, friction.SubjectSession) == friction.SubjectSession && sig.SubjectID != "" {
			if !liveMembers[sig.SubjectID] {
				extraCheck[sig.SubjectID] = true
			}
		}
	}
	for _, id := range snap.SessionsSkipped {
		if id != "" && !liveMembers[id] {
			extraCheck[id] = true
		}
	}
	extraLive := map[string]bool{}
	if len(extraCheck) > 0 {
		ids, err := queryStrings(ctx, s.pg,
			`SELECT id FROM sessions WHERE deleted_at IS NULL AND id = ANY($1)`,
			slices.Sorted(maps.Keys(extraCheck)))
		if err != nil {
			if isInsufficientPrivilege(err) {
				return false, nil
			}
			return false, fmt.Errorf("checking live friction sessions for %s: %w", d.Date, err)
		}
		for _, id := range ids {
			extraLive[id] = true
		}
	}
	var staleAllowed map[string]map[friction.FindingSignature]int
	if hasFindings {
		digestSigs := map[string]map[friction.FindingSignature]int{}
		friction.AccumulateDigestSignalSignatures(digestSigs, snap, func(sid string) bool {
			return liveMembers[sid] || extraLive[sid]
		})
		if len(digestSigs) > 0 {
			currentSigs, err := loadPGFindingSignatures(ctx, s.pg, slices.Sorted(maps.Keys(digestSigs)))
			if err != nil {
				if isInsufficientPrivilege(err) {
					return false, nil
				}
				return false, err
			}
			if staleIDs := friction.StaleSignalSessionIDs(digestSigs, currentSigs); len(staleIDs) > 0 {
				staleAllowed = make(map[string]map[friction.FindingSignature]int, len(staleIDs))
				for _, staleID := range staleIDs {
					staleAllowed[staleID] = currentSigs[staleID]
				}
			}
		}
	}
	rebuilt, rebuiltDirty := friction.SanitizeSnapshotForReadOnly(
		snap, liveMembers, dirty,
		func(id string) bool { return liveMembers[id] || extraLive[id] },
		func(id string) bool { return subAgent[id] },
		staleAllowed,
	)
	if !rebuiltDirty {
		return true, nil
	}
	snapJSON, err := friction.EncodeStoredSnapshot(rebuilt)
	if err != nil {
		return false, err
	}
	md := friction.RenderMarkdown(rebuilt.DigestSnapshot)
	summary := friction.RenderSummaryJSON(rebuilt.DigestSnapshot)
	sum := sha256.Sum256(md)
	d.SessionsScanned = rebuilt.SessionsScanned
	d.SnapshotJSON = snapJSON
	d.SummaryJSON = summary
	d.Markdown = md
	d.MarkdownSHA256 = hex.EncodeToString(sum[:])
	return true, nil
}

// isFrictionReviewInsightStale reports whether a cached friction_review
// insight belongs to a date whose stored digest still contains trashed,
// deleted, or replaced sessions (for example on a read-only mirror or after a
// restricted push role updates sessions without privileges on review tables).
// Insufficient-privilege errors fail closed (treating the insight as stale) so
// restricted readers cannot leak deleted session summaries.
func (s *Store) isFrictionReviewInsightStale(ctx context.Context, insight annotationdb.Insight) (bool, error) {
	if insight.Type != "llm_canned" || insight.Kind != "friction_review" ||
		insight.DateFrom == "" || insight.DateFrom != insight.DateTo {
		return false, nil
	}
	// Query friction_digests and friction_digest_sessions directly instead of
	// probing information_schema.tables: PostgreSQL hides tables from
	// information_schema when the role has no privileges on them, which would
	// mistake an inaccessible table for a missing one instead of failing closed.
	var (
		rawSnap         string
		rev             int
		sessionsScanned int
	)
	err := s.pg.QueryRowContext(ctx,
		`SELECT snapshot_json, revision, sessions_scanned FROM friction_digests WHERE date = $1`,
		insight.DateFrom,
	).Scan(&rawSnap, &rev, &sessionsScanned)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		if isUndefinedTable(err) {
			return false, nil
		}
		if isInsufficientPrivilege(err) {
			return true, nil
		}
		return false, fmt.Errorf("checking friction insight digest for %s: %w", insight.DateFrom, err)
	}
	wantRev, hasRev := annotationdb.FrictionDigestRevisionFromProvenance(insight.ProvenanceJSON)
	if hasRev && rev != wantRev {
		return true, nil
	}
	hasFindings, canReadFindings, err := pgFrictionFindingsReadAccess(ctx, s.pg)
	if err != nil {
		if isInsufficientPrivilege(err) {
			return true, nil
		}
		return false, err
	}
	if hasFindings && !canReadFindings {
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

	skippedIDs := snap.SessionsSkipped
	if skippedIDs == nil {
		skippedIDs = []string{}
	}
	var (
		deletedMembers int
		trashedMembers int
		liveScanned    int
	)
	if err := s.pg.QueryRowContext(ctx, `
		SELECT
			COALESCE(COUNT(*) FILTER (WHERE s.id IS NULL), 0),
			COALESCE(COUNT(*) FILTER (WHERE s.id IS NOT NULL AND s.deleted_at IS NOT NULL), 0),
			COALESCE(COUNT(*) FILTER (WHERE s.id IS NOT NULL AND s.deleted_at IS NULL AND NOT (ds.subject_id = ANY($2))), 0)
		FROM friction_digest_sessions ds
		LEFT JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.date = $1 AND ds.subject_kind = 'session'`, insight.DateFrom, skippedIDs).Scan(&deletedMembers, &trashedMembers, &liveScanned); err != nil {
		if isUndefinedTable(err) {
			return false, nil
		}
		if isInsufficientPrivilege(err) {
			return true, nil
		}
		return false, fmt.Errorf("checking friction insight member freshness for %s: %w", insight.DateFrom, err)
	}
	if deletedMembers > 0 {
		return true, nil
	}
	// Trashed sessions intentionally remain in friction_digest_sessions so
	// restore knows which date to rebuild. A revision-matched summary whose
	// digest already scrubbed the trashed session (sessions_scanned <= live)
	// stays visible; an unreconciled or legacy summary stays hidden.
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
	liveIDs, err := queryStrings(ctx, s.pg,
		`SELECT id FROM sessions WHERE deleted_at IS NULL AND id = ANY($1)`,
		slices.Sorted(maps.Keys(checkIDs)))
	if err != nil {
		if isInsufficientPrivilege(err) {
			return true, nil
		}
		return false, fmt.Errorf("checking live sessions for friction insight %s: %w", insight.DateFrom, err)
	}
	if len(liveIDs) < len(checkIDs) {
		return true, nil
	}
	if hasFindings {
		digestSigs := map[string]map[friction.FindingSignature]int{}
		friction.AccumulateDigestSignalSignatures(digestSigs, snap, nil)
		if len(digestSigs) > 0 {
			currentSigs, err := loadPGFindingSignatures(ctx, s.pg, slices.Sorted(maps.Keys(digestSigs)))
			if err != nil {
				if isInsufficientPrivilege(err) {
					return true, nil
				}
				return false, err
			}
			if len(friction.StaleSignalSessionIDs(digestSigs, currentSigs)) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Store) LatestFrictionDigestDate(ctx context.Context) (string, error) {
	var date string
	if err := s.pg.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(date), '') FROM friction_digests`,
	).Scan(&date); err != nil {
		return "", fmt.Errorf("reading latest friction digest date: %w", err)
	}
	return date, nil
}

func (s *Store) EarliestSessionDate(ctx context.Context, loc *time.Location) (string, error) {
	var earliest sql.NullTime
	if err := s.pg.QueryRowContext(ctx, `
		SELECT MIN(COALESCE(ended_at, started_at)) FROM sessions
		WHERE deleted_at IS NULL`,
	).Scan(&earliest); err != nil {
		return "", fmt.Errorf("reading earliest session date: %w", err)
	}
	if !earliest.Valid {
		return "", nil
	}
	return earliest.Time.In(loc).Format("2006-01-02"), nil
}

func (s *Store) UpdateFrictionDigestRender(
	ctx context.Context, date string, markdown, summaryJSON []byte, revision int,
) error {
	sum := sha256.Sum256(markdown)
	res, err := s.pg.ExecContext(ctx, `
		UPDATE friction_digests
		SET markdown = $1, summary_json = $2, markdown_sha256 = $3, revision = $4
		WHERE date = $5 AND revision = $6`,
		string(markdown), string(summaryJSON), hex.EncodeToString(sum[:]),
		revision, date, revision-1)
	if err != nil {
		return fmt.Errorf("re-rendering friction digest %s: %w", date, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("re-rendering friction digest %s: %w", date, err)
	} else if n == 0 {
		return frictiondb.ErrFrictionDigestConflict
	}
	return nil
}

// FrictionDigestDates lists stored dates without loading their snapshots.
func (s *Store) FrictionDigestDates(ctx context.Context, first, last string) ([]string, error) {
	rows, err := s.pg.QueryContext(ctx, `SELECT date FROM friction_digests WHERE date >= $1 AND date <= $2 ORDER BY date`, first, last)
	if err != nil {
		return nil, fmt.Errorf("listing friction digest dates: %w", err)
	}
	defer rows.Close()
	var dates []string
	for rows.Next() {
		var date string
		if err := rows.Scan(&date); err != nil {
			return nil, err
		}
		dates = append(dates, date)
	}
	return dates, rows.Err()
}

func lockPGFrictionWriteTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':friction:write', 0))`,
	); err != nil {
		return fmt.Errorf("locking friction writes: %w", err)
	}
	return nil
}

func lockPGFrictionInsightDateTx(ctx context.Context, tx *sql.Tx, date string) error {
	if date == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':friction:insight:' || $1, 0))`,
		date,
	); err != nil {
		return fmt.Errorf("locking friction insights for %s: %w", date, err)
	}
	return nil
}

func backfillFrictionDigestSkippedPG(ctx context.Context, db *sql.DB) error {
	var done bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sync_metadata
			WHERE key = $1
		)`, frictionDigestSkippedBackfillMetadataKey,
	).Scan(&done); err != nil {
		return fmt.Errorf("probing friction skipped backfill metadata: %w", err)
	}
	if done {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning friction skipped backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := backfillFrictionDigestSkippedTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_metadata (key, value)
		VALUES ($1, '1')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		frictionDigestSkippedBackfillMetadataKey,
	); err != nil {
		return fmt.Errorf("storing friction skipped backfill metadata: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing friction skipped backfill: %w", err)
	}
	return nil
}

func backfillFrictionDigestSkippedTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT date, snapshot_json
		FROM friction_digests
		WHERE strpos(snapshot_json, '"sessions_skipped"') > 0`)
	if err != nil {
		return fmt.Errorf("scanning friction digests for skipped sessions: %w", err)
	}
	defer rows.Close()
	type pair struct{ subjectID, date string }
	var pairs []pair
	for rows.Next() {
		var date, raw string
		if err := rows.Scan(&date, &raw); err != nil {
			return fmt.Errorf("scanning friction digest skipped row: %w", err)
		}
		skippedIDs, err := friction.SkippedSessionIDs([]byte(raw))
		if err != nil {
			continue
		}
		for _, sid := range skippedIDs {
			pairs = append(pairs, pair{subjectID: sid, date: date})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating friction digests for skipped sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing friction digests skipped cursor: %w", err)
	}
	for _, p := range pairs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO friction_digest_skipped_sessions (subject_id, date)
			VALUES ($1, $2) ON CONFLICT (subject_id, date) DO NOTHING`,
			p.subjectID, p.date,
		); err != nil {
			return fmt.Errorf("backfilling skipped friction session %s on %s: %w", p.subjectID, p.date, err)
		}
	}
	return nil
}

func checkPGFrictionReconcilePrivileges(ctx context.Context, q pgGenAIPricingQuerier, permanent, requireInsightsDelete bool) error {
	var canWrite bool
	if err := q.QueryRowContext(ctx, `
		SELECT COALESCE(
			has_table_privilege(to_regclass('friction_digests'), 'SELECT')
			AND has_table_privilege(to_regclass('friction_digests'), 'UPDATE')
			AND has_table_privilege(to_regclass('friction_digest_sessions'), 'SELECT')
			AND has_table_privilege(to_regclass('friction_digest_skipped_sessions'), 'SELECT')
			AND has_table_privilege(to_regclass('friction_digest_skipped_sessions'), 'INSERT')
			AND has_table_privilege(to_regclass('friction_digest_skipped_sessions'), 'DELETE')
			AND has_table_privilege(to_regclass('friction_patterns'), 'SELECT')
			AND has_table_privilege(to_regclass('friction_patterns'), 'INSERT')
			AND has_table_privilege(to_regclass('friction_patterns'), 'UPDATE')
			AND has_table_privilege(to_regclass('friction_patterns'), 'DELETE')
			AND (to_regclass('friction_filing_state') IS NULL OR (has_table_privilege(to_regclass('friction_filing_state'), 'SELECT') AND has_table_privilege(to_regclass('friction_filing_state'), 'DELETE')))
			AND (to_regclass('friction_findings') IS NULL OR NOT $2 OR has_table_privilege(to_regclass('friction_findings'), 'SELECT'))
			AND (to_regclass('insights') IS NULL OR (has_table_privilege(to_regclass('insights'), 'SELECT') AND (NOT $2 OR has_table_privilege(to_regclass('insights'), 'DELETE'))))
			AND (NOT $1 OR has_table_privilege(to_regclass('friction_digest_sessions'), 'DELETE')),
			false)`, permanent, requireInsightsDelete,
	).Scan(&canWrite); err != nil {
		return fmt.Errorf("checking friction reconcile write privileges: %w", err)
	}
	if !canWrite {
		return fmt.Errorf("reconciling friction tables: role lacks required SELECT/INSERT/UPDATE/DELETE privileges on friction_digests, friction_digest_sessions, friction_digest_skipped_sessions, friction_patterns, friction_findings, friction_filing_state, or insights: %w", errInsufficientFrictionPrivileges)
	}
	return nil
}

// ReconcileFriction scrubs orphan, trashed, and stale-signal sessions from
// saved friction digests before filing. If this role loses a required cleanup
// privilege, it downgrades FrictionAvailable so read-time filtering stays active.
func (s *Store) ReconcileFriction(ctx context.Context) error {
	if !s.FrictionAvailable() {
		return nil
	}
	if err := s.reconcilePGOrphanAndTrashedFrictionSessions(ctx); err != nil {
		if IsReadOnlyError(err) {
			s.runtimeState().frictionAvailable.Store(false)
			return nil
		}
		return err
	}
	return nil
}

// reconcilePGOrphanAndTrashedFrictionSessions scrubs pre-upgrade permanently
// deleted sessions (missing from sessions) and pre-upgrade trashed sessions
// from saved digests, patterns, and cached friction_review summaries on serve
// startup when this role can write friction tables.
func (s *Store) reconcilePGOrphanAndTrashedFrictionSessions(ctx context.Context) error {
	if !s.FrictionAvailable() {
		return nil
	}
	return reconcilePGFrictionOnDB(ctx, s.pg, s.beginTx, s.frictionSeatPatternsSlice(), true)
}

func reconcilePGFrictionOnDB(
	ctx context.Context,
	pg hostedQuerier,
	beginTx func(context.Context, *sql.TxOptions) (*sql.Tx, error),
	seatPatterns []friction.SeatPattern,
	requireUnconditionalGrants bool,
) error {
	return reconcilePGFrictionOnDBWithHook(ctx, pg, beginTx, seatPatterns, requireUnconditionalGrants, nil)
}

func reconcilePGFrictionOnDBWithHook(
	ctx context.Context,
	pg hostedQuerier,
	beginTx func(context.Context, *sql.TxOptions) (*sql.Tx, error),
	seatPatterns []friction.SeatPattern,
	requireUnconditionalGrants bool,
	afterPreScan func(),
) error {
	if requireUnconditionalGrants {
		// Verify full cleanup privileges unconditionally at startup — even when no
		// orphan or trashed sessions exist yet — so a role lacking filing-state or
		// insight delete grants downgrades FrictionAvailable and keeps read-time
		// filtering active if another writer later trashes or deletes a session.
		if err := checkPGFrictionReconcilePrivileges(ctx, pg, true, true); err != nil {
			return err
		}
	} else {
		var hasDigests bool
		if err := pg.QueryRowContext(ctx, `
			SELECT to_regclass('friction_digests') IS NOT NULL
			   AND to_regclass('friction_digest_sessions') IS NOT NULL
			   AND to_regclass('friction_digest_skipped_sessions') IS NOT NULL
			   AND to_regclass('friction_patterns') IS NOT NULL`).Scan(&hasDigests); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("checking friction review tables: %w", err)
		}
		if !hasDigests {
			return nil
		}
	}
	var hasInsights bool
	if err := pg.QueryRowContext(ctx, `SELECT to_regclass('insights') IS NOT NULL`).Scan(&hasInsights); err != nil {
		return fmt.Errorf("checking insights table for startup cleanup: %w", err)
	}
	orphans, trashed, staleFindingIDs, staleFindingSessions, staleSignals, staleInsightIDs, err := findPGFrictionReconcileWork(
		ctx, pg, hasInsights, requireUnconditionalGrants,
	)
	if err != nil {
		return err
	}
	if len(orphans) == 0 && len(trashed) == 0 && len(staleFindingIDs) == 0 && len(staleSignals) == 0 && len(staleInsightIDs) == 0 {
		toDelete, toUpsert, _, err := driftedPGFrictionPatterns(ctx, pg)
		if err != nil {
			return err
		}
		if len(toDelete) == 0 && len(toUpsert) == 0 {
			return nil
		}
	}
	if afterPreScan != nil {
		afterPreScan()
	}
	_, err = retryPGCuration(ctx, func() (struct{}, error) {
		pendingStaleSessions := staleFindingSessions
		for attempt := range 3 {
			// Scrub stale unverified friction_findings and update sessions
			// rows BEFORE taking the friction advisory lock so startup
			// reconciliation never acquires sessions row locks while holding
			// lockPGFrictionWriteTx (avoiding lock-order deadlocks with
			// concurrent softDeleteSessions / restoreSession).
			if len(pendingStaleSessions) > 0 {
				if err := scrubStalePGUnverifiedFindings(ctx, beginTx, pendingStaleSessions); err != nil {
					return struct{}{}, err
				}
			}
			recheckSessions, err := reconcilePGFrictionLockedPass(
				ctx, beginTx, hasInsights, requireUnconditionalGrants, seatPatterns,
			)
			if err != nil {
				return struct{}{}, err
			}
			if len(recheckSessions) == 0 {
				return struct{}{}, nil
			}
			if attempt == 2 {
				return struct{}{}, errors.New("reconciling friction startup: stale unverified findings persisted after 3 scrub passes")
			}
			pendingStaleSessions = recheckSessions
		}
		return struct{}{}, nil
	})
	return err
}

func scrubStalePGUnverifiedFindings(
	ctx context.Context,
	beginTx func(context.Context, *sql.TxOptions) (*sql.Tx, error),
	sessionIDs []string,
) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	sorted := slices.Clone(sessionIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	tx, err := beginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning stale friction scrub tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Lock sessions rows in deterministic ID order without holding the
	// friction advisory lock so concurrent Trash/Restore cannot deadlock.
	var locked []string
	if err := func() error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id FROM sessions
			WHERE id = ANY($1)
			ORDER BY id
			FOR UPDATE`, sorted)
		if err != nil {
			return fmt.Errorf("locking sessions for stale friction scrub: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			locked = append(locked, id)
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	if len(locked) == 0 {
		return tx.Commit()
	}
	staleIDs, staleSessions, err := staleUnverifiedPGFindingsForIDs(ctx, tx, locked)
	if err != nil {
		return err
	}
	if len(staleIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM friction_findings WHERE id = ANY($1)`, staleIDs); err != nil {
			return fmt.Errorf("deleting stale unverified friction findings: %w", err)
		}
		slices.Sort(staleSessions)
		for _, sid := range staleSessions {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET friction_hash = '',
				    friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = $1)
				WHERE id = $1`, sid,
			); err != nil {
				return fmt.Errorf("updating stale unverified friction count for %s: %w", sid, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing stale friction scrub tx: %w", err)
	}
	return nil
}

func reconcilePGFrictionLockedPass(
	ctx context.Context,
	beginTx func(context.Context, *sql.TxOptions) (*sql.Tx, error),
	hasInsights, requireUnconditionalGrants bool,
	seatPatterns []friction.SeatPattern,
) ([]string, error) {
	tx, err := beginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("beginning startup friction reconcile tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var isCockroach bool
	if err := tx.QueryRowContext(ctx, `SELECT version() LIKE 'CockroachDB%'`).Scan(&isCockroach); err != nil {
		return nil, fmt.Errorf("checking database engine for friction reconciliation: %w", err)
	}
	if !isCockroach {
		if err := lockPGFrictionWriteTx(ctx, tx); err != nil {
			return nil, err
		}
	}
	// Revalidate all targets under the friction write lock so a concurrent
	// digest rebuild committed after the pre-lock scan is never erased.
	orphans, trashed, staleFindingIDs, staleFindingSessions, staleSignals, staleInsightIDs, err := findPGFrictionReconcileWork(
		ctx, tx, hasInsights, requireUnconditionalGrants,
	)
	if err != nil {
		return nil, err
	}
	if len(staleFindingIDs) > 0 && len(staleFindingSessions) > 0 {
		// Release the advisory lock and scrub these newly observed sessions
		// outside lockPGFrictionWriteTx to preserve the global lock order.
		return staleFindingSessions, nil
	}
	if len(orphans) > 0 {
		if err := reconcilePGFrictionForSessionsWithSeatsTx(ctx, tx, orphans, true, seatPatterns); err != nil {
			return nil, err
		}
	}
	if len(trashed) > 0 {
		if err := reconcilePGFrictionForSessionsWithSeatsTx(ctx, tx, trashed, false, seatPatterns); err != nil {
			return nil, err
		}
	}
	if len(staleSignals) > 0 {
		if err := reconcilePGStaleDigestSignalsTx(ctx, tx, staleSignals, seatPatterns); err != nil {
			return nil, err
		}
	}
	if len(staleInsightIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM insights WHERE id = ANY($1)`, staleInsightIDs); err != nil {
			return nil, fmt.Errorf("deleting stale startup friction review insights: %w", err)
		}
	}
	toDelete, toUpsert, snapshots, err := driftedPGFrictionPatterns(ctx, tx)
	if err != nil {
		return nil, err
	}
	if len(toDelete) > 0 || len(toUpsert) > 0 {
		store := &pgFrictionReconcileStore{tx: tx, isCockroach: isCockroach}
		repairedFPs := make(map[string]bool, len(toDelete)+len(toUpsert))
		for _, fp := range toDelete {
			if err := store.DeleteEmptyPattern(ctx, fp); err != nil {
				return nil, err
			}
			repairedFPs[fp] = true
		}
		for _, fp := range slices.Sorted(maps.Keys(toUpsert)) {
			if err := store.UpsertRecomputedPattern(ctx, fp, toUpsert[fp]); err != nil {
				return nil, err
			}
			repairedFPs[fp] = true
		}
		if err := friction.PruneStaleCountedForFingerprints(ctx, store, snapshots, repairedFPs); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing startup friction reconcile tx: %w", err)
	}
	return nil, nil
}

func findPGFrictionReconcileWork(
	ctx context.Context, q pgSessionQueryer, hasInsights, requireUnconditionalGrants bool,
) (orphans, trashed []string, staleFindingIDs []int64, staleFindingSessions []string, staleSignals map[string]map[friction.FindingSignature]int, staleInsightIDs []int64, err error) {
	rows, err := q.QueryContext(ctx, `
		SELECT subject_id, BOOL_OR(is_orphan) AS is_orphan FROM (
			SELECT ds.subject_id AS subject_id, (s.id IS NULL) AS is_orphan
			FROM friction_digest_sessions ds
			LEFT JOIN sessions s ON s.id = ds.subject_id
			WHERE ds.subject_kind = 'session'
			  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)
			UNION ALL
			SELECT p.last_subject_id AS subject_id, (s.id IS NULL) AS is_orphan
			FROM friction_patterns p
			LEFT JOIN sessions s ON s.id = p.last_subject_id
			WHERE (s.id IS NULL OR s.deleted_at IS NOT NULL)
			  AND NOT EXISTS (
				SELECT 1 FROM friction_digest_sessions ds
				WHERE ds.subject_id = p.last_subject_id
				  AND ds.subject_kind = 'diagnostic'
			  )
			UNION ALL
			SELECT sk.subject_id AS subject_id, (s.id IS NULL) AS is_orphan
			FROM friction_digest_skipped_sessions sk
			LEFT JOIN sessions s ON s.id = sk.subject_id
			WHERE s.id IS NULL OR s.deleted_at IS NOT NULL
		) t
		GROUP BY subject_id
		ORDER BY subject_id`)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("finding orphan and trashed friction sessions: %w", err)
	}
	defer rows.Close()
	orphanSet := map[string]bool{}
	trashedSet := map[string]bool{}
	for rows.Next() {
		var (
			id       string
			isOrphan bool
		)
		if err := rows.Scan(&id, &isOrphan); err != nil {
			return nil, nil, nil, nil, nil, nil, fmt.Errorf("scanning orphan/trashed friction session: %w", err)
		}
		if isOrphan {
			orphanSet[id] = true
		} else {
			trashedSet[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("finding orphan and trashed friction sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("closing orphan/trashed friction sessions: %w", err)
	}

	if hasInsights {
		insRows, err := q.QueryContext(ctx, `
			SELECT i.id, COALESCE(i.provenance_json, ''), d.revision
			FROM insights i
			LEFT JOIN friction_digests d ON d.date = i.date_from
			WHERE i.type = 'llm_canned' AND i.kind = 'friction_review'
			  AND i.date_from <> '' AND i.date_from = i.date_to`)
		if err != nil {
			if requireUnconditionalGrants || !isInsufficientPrivilege(err) {
				return nil, nil, nil, nil, nil, nil, fmt.Errorf("finding stale friction review insights: %w", err)
			}
		} else {
			defer insRows.Close()
			for insRows.Next() {
				var (
					id   int64
					prov string
					dRev sql.NullInt64
				)
				if err := insRows.Scan(&id, &prov, &dRev); err != nil {
					return nil, nil, nil, nil, nil, nil, fmt.Errorf("scanning stale friction review insight: %w", err)
				}
				if !dRev.Valid {
					staleInsightIDs = append(staleInsightIDs, id)
					continue
				}
				if rev, ok := friction.DigestRevisionFromProvenance(prov); !ok || rev != int(dRev.Int64) {
					staleInsightIDs = append(staleInsightIDs, id)
				}
			}
			if err := insRows.Err(); err != nil {
				return nil, nil, nil, nil, nil, nil, fmt.Errorf("finding stale friction review insights: %w", err)
			}
			if err := insRows.Close(); err != nil {
				return nil, nil, nil, nil, nil, nil, fmt.Errorf("closing stale friction review insights: %w", err)
			}
		}
	}

	orphans = slices.Sorted(maps.Keys(orphanSet))
	trashed = slices.Sorted(maps.Keys(trashedSet))
	exclude := make(map[string]bool, len(orphans)+len(trashed))
	for _, id := range orphans {
		exclude[id] = true
	}
	for _, id := range trashed {
		exclude[id] = true
	}
	staleFindingIDs, staleFindingSessions, err = staleUnverifiedPGFindings(ctx, q, "")
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	staleSignals, err = stalePGDigestSignalSignatures(ctx, q, exclude)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	return orphans, trashed, staleFindingIDs, staleFindingSessions, staleSignals, staleInsightIDs, nil
}

func driftedPGFrictionPatterns(
	ctx context.Context, q pgSessionQueryer,
) ([]string, map[string]friction.RecomputedPattern, map[string]friction.StoredSnapshot, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT p.fingerprint, p.first_seen_date, p.last_seen_date,
		       p.occurrence_count, p.session_count, p.last_subject_id
		FROM friction_patterns p
		WHERE p.kind <> 'diagnostic'
		  AND NOT EXISTS (
			SELECT 1 FROM friction_digest_sessions ds
			WHERE ds.subject_id = p.last_subject_id
			  AND ds.subject_kind = 'diagnostic'
		  )`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading friction patterns for drift check: %w", err)
	}
	defer rows.Close()
	var (
		stored  []friction.StoredPatternSummary
		minDate string
		maxDate string
	)
	for rows.Next() {
		var p friction.StoredPatternSummary
		if err := rows.Scan(&p.Fingerprint, &p.FirstSeenDate, &p.LastSeenDate,
			&p.OccurrenceCount, &p.SessionCount, &p.LastSubjectID); err != nil {
			return nil, nil, nil, err
		}
		stored = append(stored, p)
		if p.FirstSeenDate != "" && (minDate == "" || p.FirstSeenDate < minDate) {
			minDate = p.FirstSeenDate
		}
		if p.LastSeenDate != "" && (maxDate == "" || p.LastSeenDate > maxDate) {
			maxDate = p.LastSeenDate
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	if len(stored) == 0 || minDate == "" || maxDate == "" {
		return nil, nil, nil, nil
	}

	dRows, err := q.QueryContext(ctx, `
		SELECT date, snapshot_json
		FROM friction_digests
		WHERE date >= $1 AND date <= $2`, minDate, maxDate)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading friction digests for drift check: %w", err)
	}
	defer dRows.Close()
	snapshots := map[string]friction.StoredSnapshot{}
	refIDs := map[string]bool{}
	for dRows.Next() {
		var date, raw string
		if err := dRows.Scan(&date, &raw); err != nil {
			return nil, nil, nil, err
		}
		if raw == "" || strings.TrimSpace(raw) == "{}" {
			continue
		}
		snap, err := friction.DecodeStoredSnapshot([]byte(raw))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("decoding friction digest %s for drift check: %w", date, err)
		}
		snapshots[date] = snap
		for _, sig := range snap.Signals {
			if cmp.Or(sig.SubjectKind, friction.SubjectSession) == friction.SubjectSession && sig.SubjectID != "" {
				refIDs[sig.SubjectID] = true
			}
		}
	}
	if err := dRows.Err(); err != nil {
		return nil, nil, nil, err
	}
	if len(snapshots) == 0 {
		return nil, nil, nil, nil
	}

	liveSessions := map[string]bool{}
	if len(refIDs) > 0 {
		sRows, err := q.QueryContext(ctx, `
			SELECT id FROM sessions
			WHERE deleted_at IS NULL AND id = ANY($1)`, slices.Sorted(maps.Keys(refIDs)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("checking live sessions for friction drift check: %w", err)
		}
		defer sRows.Close()
		for sRows.Next() {
			var id string
			if err := sRows.Scan(&id); err != nil {
				return nil, nil, nil, err
			}
			liveSessions[id] = true
		}
		if err := sRows.Err(); err != nil {
			return nil, nil, nil, err
		}
	}
	toDelete, toUpsert := friction.FindDriftedPatterns(stored, snapshots, liveSessions)
	return toDelete, toUpsert, snapshots, nil
}

func pgFrictionFindingsReadAccess(ctx context.Context, q pgSessionQueryer) (exists, canRead bool, err error) {
	rows, err := q.QueryContext(ctx, `
		SELECT to_regclass('friction_findings') IS NOT NULL,
		       COALESCE(has_table_privilege(to_regclass('friction_findings'), 'SELECT'), false)`)
	if err != nil {
		return false, false, fmt.Errorf("checking friction_findings for stale signal check: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&exists, &canRead); err != nil {
			return false, false, fmt.Errorf("scanning friction_findings privilege for stale signal check: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return false, false, fmt.Errorf("checking friction_findings for stale signal check: %w", err)
	}
	return exists, canRead, nil
}

func stalePGDigestSignalSignatures(
	ctx context.Context, q pgSessionQueryer, exclude map[string]bool,
) (map[string]map[friction.FindingSignature]int, error) {
	hasFindings, canReadFindings, err := pgFrictionFindingsReadAccess(ctx, q)
	if err != nil {
		return nil, err
	}
	if !hasFindings {
		return nil, nil
	}
	if !canReadFindings {
		return nil, fmt.Errorf("checking friction_findings for stale signal check: role lacks SELECT privilege on friction_findings: %w", errInsufficientFrictionPrivileges)
	}
	rows, err := q.QueryContext(ctx, `SELECT date, snapshot_json FROM friction_digests`)
	if err != nil {
		return nil, fmt.Errorf("reading friction digests for stale signal check: %w", err)
	}
	defer rows.Close()
	digestSigs := map[string]map[friction.FindingSignature]int{}
	for rows.Next() {
		var date, raw string
		if err := rows.Scan(&date, &raw); err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "{}" {
			continue
		}
		snap, err := friction.DecodeStoredSnapshot([]byte(raw))
		if err != nil {
			return nil, fmt.Errorf("decoding friction digest %s for stale signal check: %w", date, err)
		}
		friction.AccumulateDigestSignalSignatures(digestSigs, snap, func(sid string) bool {
			return !exclude[sid]
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(digestSigs) == 0 {
		return nil, nil
	}
	candidateIDs := slices.Sorted(maps.Keys(digestSigs))
	sRows, err := q.QueryContext(ctx, `
		SELECT id FROM sessions
		WHERE deleted_at IS NULL AND id = ANY($1)`, candidateIDs)
	if err != nil {
		return nil, fmt.Errorf("checking live sessions for stale signal check: %w", err)
	}
	defer sRows.Close()
	liveSet := map[string]bool{}
	for sRows.Next() {
		var id string
		if err := sRows.Scan(&id); err != nil {
			return nil, err
		}
		liveSet[id] = true
	}
	if err := sRows.Err(); err != nil {
		return nil, err
	}
	if err := sRows.Close(); err != nil {
		return nil, err
	}
	for id := range digestSigs {
		if !liveSet[id] {
			delete(digestSigs, id)
		}
	}
	if len(digestSigs) == 0 {
		return nil, nil
	}
	liveIDs := slices.Sorted(maps.Keys(digestSigs))
	currentSigs, err := loadPGFindingSignatures(ctx, q, liveIDs)
	if err != nil {
		return nil, err
	}
	staleIDs := friction.StaleSignalSessionIDs(digestSigs, currentSigs)
	if len(staleIDs) == 0 {
		return nil, nil
	}
	out := make(map[string]map[friction.FindingSignature]int, len(staleIDs))
	for _, id := range staleIDs {
		out[id] = currentSigs[id]
	}
	return out, nil
}

func frictionVerifyBudgetPG(
	ctx context.Context, q pgSessionQueryer, sessionID string,
) (bool, error) {
	remainingRows, remainingBytes := db.FrictionVerifyMaxRows(), 128<<20
	for _, table := range []struct{ name, length string }{
		{"messages", "COALESCE(octet_length(content), 0) + COALESCE(octet_length(thinking_text), 0)"},
		{"tool_calls", "COALESCE(octet_length(input_json), 0) + COALESCE(octet_length(result_content), 0)"},
		{"tool_result_events", "COALESCE(octet_length(content), 0)"},
	} {
		query := "SELECT count(*), COALESCE(sum(n), 0) FROM (SELECT " + table.length + " AS n FROM " + table.name + " WHERE session_id = $1 LIMIT $2) sub"
		var rows, nbytes int
		if err := func() error {
			r, err := q.QueryContext(ctx, query, sessionID, remainingRows+1)
			if err != nil {
				return fmt.Errorf("checking friction verify size for %s: %w", sessionID, err)
			}
			defer r.Close()
			if r.Next() {
				if err := r.Scan(&rows, &nbytes); err != nil {
					return fmt.Errorf("scanning friction verify size for %s: %w", sessionID, err)
				}
			}
			if err := r.Err(); err != nil {
				return fmt.Errorf("checking friction verify size for %s: %w", sessionID, err)
			}
			return nil
		}(); err != nil {
			return false, err
		}
		remainingRows -= rows
		remainingBytes -= nbytes
		if remainingRows < 0 || remainingBytes < 0 {
			return false, nil
		}
	}
	return true, nil
}

func staleUnverifiedPGFindings(
	ctx context.Context, q pgSessionQueryer, sessionID string,
) ([]int64, []string, error) {
	if sessionID != "" {
		return staleUnverifiedPGFindingsForIDs(ctx, q, []string{sessionID})
	}
	return staleUnverifiedPGFindingsForIDs(ctx, q, nil)
}

func staleUnverifiedPGFindingsForIDs(
	ctx context.Context, q pgSessionQueryer, ids []string,
) ([]int64, []string, error) {
	hasFindings, canReadFindings, err := pgFrictionFindingsReadAccess(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	if !hasFindings {
		return nil, nil, nil
	}
	if !canReadFindings {
		return nil, nil, fmt.Errorf("checking friction_findings for stale findings: role lacks SELECT privilege on friction_findings: %w", errInsufficientFrictionPrivileges)
	}
	var (
		query = `
		SELECT s.id, s.agent, s.machine, s.parent_session_id, s.relationship_type,
		       s.context_pressure_max, s.message_count
		FROM sessions s
		WHERE s.friction_rules_version = ''
		  AND EXISTS (SELECT 1 FROM friction_findings f WHERE f.session_id = s.id)`
		args []any
	)
	if len(ids) > 0 {
		query += ` AND s.id = ANY($1)`
		args = append(args, ids)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("finding unverified friction sessions: %w", err)
	}
	defer rows.Close()
	var sessions []db.Session
	for rows.Next() {
		var (
			s        db.Session
			parent   sql.NullString
			pressure sql.NullFloat64
		)
		if err := rows.Scan(&s.ID, &s.Agent, &s.Machine, &parent, &s.RelationshipType, &pressure, &s.MessageCount); err != nil {
			return nil, nil, err
		}
		if parent.Valid {
			s.ParentSessionID = &parent.String
		}
		if pressure.Valid {
			s.ContextPressureMax = &pressure.Float64
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if len(sessions) == 0 {
		return nil, nil, nil
	}
	var (
		staleIDs      []int64
		staleSessions []string
	)
	for _, s := range sessions {
		ok, err := frictionVerifyBudgetPG(ctx, q, s.ID)
		if err != nil {
			return nil, nil, err
		}
		var derived map[friction.FindingSignature]int
		if ok {
			msgs, err := loadPGMessagesWithQueryer(ctx, q, s.ID)
			if err != nil {
				return nil, nil, err
			}
			if len(msgs) == 0 && s.MessageCount > 0 {
				continue
			}
			derived = db.DeriveFindingSignaturesFromMessages(s, msgs, config.ArchiveContentFull)
		}
		rem := maps.Clone(derived)
		sessionDirty := false
		if err := func() error {
			fRows, err := q.QueryContext(ctx, `
				SELECT id, kind, detector, COALESCE(message_ordinal, -1), COALESCE(call_index, -1),
				       tool_name, label, text, evidence
				FROM friction_findings
				WHERE session_id = $1
				ORDER BY seq, id`, s.ID)
			if err != nil {
				return err
			}
			defer fRows.Close()
			for fRows.Next() {
				var (
					rowID int64
					sig   friction.FindingSignature
				)
				if err := fRows.Scan(&rowID, &sig.Kind, &sig.Detector, &sig.MessageOrdinal, &sig.CallIndex,
					&sig.ToolName, &sig.Label, &sig.Text, &sig.Evidence); err != nil {
					return err
				}
				sig = friction.NormalizeFindingSignature(sig)
				if rem[sig] > 0 {
					rem[sig]--
				} else {
					staleIDs = append(staleIDs, rowID)
					sessionDirty = true
				}
			}
			return fRows.Err()
		}(); err != nil {
			return nil, nil, err
		}
		if sessionDirty {
			staleSessions = append(staleSessions, s.ID)
		}
	}
	return staleIDs, staleSessions, nil
}

func loadPGFindingSignatures(
	ctx context.Context, q pgSessionQueryer, sessionIDs []string,
) (map[string]map[friction.FindingSignature]int, error) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	// Always probe friction_findings SELECT privilege even when every
	// candidate session currently has an empty friction_rules_version, so
	// restricted roles lacking findings SELECT still fail closed.
	fRows, err := q.QueryContext(ctx, `
		SELECT session_id, kind, detector, COALESCE(message_ordinal, -1), COALESCE(call_index, -1),
		       tool_name, label, text, evidence
		FROM friction_findings
		WHERE session_id = ANY($1)`, sessionIDs)
	if err != nil {
		return nil, fmt.Errorf("loading friction findings for stale signal check: %w", err)
	}
	defer fRows.Close()
	currentSigs := make(map[string]map[friction.FindingSignature]int, len(sessionIDs))
	for fRows.Next() {
		var (
			sid string
			sig friction.FindingSignature
		)
		if err := fRows.Scan(&sid, &sig.Kind, &sig.Detector, &sig.MessageOrdinal, &sig.CallIndex,
			&sig.ToolName, &sig.Label, &sig.Text, &sig.Evidence); err != nil {
			return nil, err
		}
		sig = friction.NormalizeFindingSignature(sig)
		if currentSigs[sid] == nil {
			currentSigs[sid] = map[friction.FindingSignature]int{}
		}
		currentSigs[sid][sig]++
	}
	if err := fRows.Err(); err != nil {
		return nil, err
	}
	if err := fRows.Close(); err != nil {
		return nil, err
	}

	// Verify sessions whose friction_rules_version is empty against their
	// current stored messages so pre-upgrade unbackfilled rewrites are never
	// trusted from stale friction_findings rows.
	sRows, err := q.QueryContext(ctx, `
		SELECT id, agent, machine, parent_session_id, relationship_type,
		       context_pressure_max, message_count
		FROM sessions
		WHERE id = ANY($1) AND friction_rules_version = ''`, sessionIDs)
	if err != nil {
		return nil, fmt.Errorf("checking session friction freshness: %w", err)
	}
	defer sRows.Close()
	var unverified []db.Session
	for sRows.Next() {
		var (
			s        db.Session
			parent   sql.NullString
			pressure sql.NullFloat64
		)
		if err := sRows.Scan(&s.ID, &s.Agent, &s.Machine, &parent, &s.RelationshipType, &pressure, &s.MessageCount); err != nil {
			return nil, err
		}
		if parent.Valid {
			s.ParentSessionID = &parent.String
		}
		if pressure.Valid {
			s.ContextPressureMax = &pressure.Float64
		}
		unverified = append(unverified, s)
	}
	if err := sRows.Err(); err != nil {
		return nil, err
	}
	if err := sRows.Close(); err != nil {
		return nil, err
	}
	for _, s := range unverified {
		ok, err := frictionVerifyBudgetPG(ctx, q, s.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			// Oversized unverified sessions fail closed (empty signature set)
			// rather than trusting unverified friction_findings rows.
			delete(currentSigs, s.ID)
			continue
		}
		msgs, err := loadPGMessagesWithQueryer(ctx, q, s.ID)
		if err != nil {
			return nil, err
		}
		if len(msgs) == 0 && s.MessageCount > 0 {
			continue
		}
		derived := db.DeriveFindingSignaturesFromMessages(s, msgs, config.ArchiveContentFull)
		if len(derived) > 0 {
			currentSigs[s.ID] = derived
		} else {
			delete(currentSigs, s.ID)
		}
	}
	return currentSigs, nil
}

// reconcilePGFrictionForSessionsTx mirrors SQLite's reconcileFrictionForSessionsTx
// via the shared friction.ReconcileSessions driver. Schemas without friction
// review tables skip cleanly. Write privileges are verified only after finding
// affected friction rows so restricted roles modifying sessions with no
// friction data succeed.
func reconcilePGFrictionForSessionsTx(ctx context.Context, tx *sql.Tx, ids []string, permanent bool) error {
	return reconcilePGFrictionForSessionsWithOptionsTx(ctx, tx, ids, permanent, false, nil)
}

func reconcilePGFrictionForSessionsWithSeatsTx(
	ctx context.Context, tx *sql.Tx, ids []string, permanent bool, seatPatterns []friction.SeatPattern,
) error {
	return reconcilePGFrictionForSessionsWithOptionsTx(ctx, tx, ids, permanent, false, seatPatterns)
}

func reconcilePGStaleDigestSignalsTx(
	ctx context.Context, tx *sql.Tx,
	allowedSignals map[string]map[friction.FindingSignature]int,
	seatPatterns []friction.SeatPattern,
) error {
	if len(allowedSignals) == 0 {
		return nil
	}
	return reconcilePGFrictionForSessionsInternalTx(ctx, tx, slices.Sorted(maps.Keys(allowedSignals)), false, false, allowedSignals, seatPatterns)
}

func reconcilePGFrictionForSessionsWithOptionsTx(
	ctx context.Context, tx *sql.Tx, ids []string, permanent, dropChanged bool, seatPatterns []friction.SeatPattern,
) error {
	return reconcilePGFrictionForSessionsInternalTx(ctx, tx, ids, permanent, dropChanged, nil, seatPatterns)
}

func reconcilePGFrictionForSessionsInternalTx(
	ctx context.Context, tx *sql.Tx, ids []string, permanent, dropChanged bool,
	allowedSignals map[string]map[friction.FindingSignature]int,
	seatPatterns []friction.SeatPattern,
) error {
	if len(ids) == 0 {
		return nil
	}
	var (
		hasTables   bool
		canInspect  bool
		isCockroach bool
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT
			to_regclass('friction_digests') IS NOT NULL
			AND to_regclass('friction_digest_sessions') IS NOT NULL
			AND to_regclass('friction_patterns') IS NOT NULL,
			COALESCE(
				has_table_privilege(to_regclass('friction_digests'), 'SELECT')
				AND has_table_privilege(to_regclass('friction_digest_sessions'), 'SELECT')
				AND has_table_privilege(to_regclass('friction_digest_skipped_sessions'), 'SELECT')
				AND has_table_privilege(to_regclass('friction_patterns'), 'SELECT'),
				false),
			version() LIKE 'CockroachDB%'`,
	).Scan(&hasTables, &canInspect, &isCockroach); err != nil {
		return fmt.Errorf("checking friction reconcile tables: %w", err)
	}
	if !hasTables {
		return nil
	}
	if !canInspect {
		return fmt.Errorf("checking friction tables for session changes: role lacks SELECT privilege on friction_digests, friction_digest_sessions, friction_digest_skipped_sessions, or friction_patterns: %w", errInsufficientFrictionPrivileges)
	}
	if !isCockroach {
		if err := lockPGFrictionWriteTx(ctx, tx); err != nil {
			return err
		}
	}
	store := &pgFrictionReconcileStore{tx: tx, isCockroach: isCockroach, seatPatterns: seatPatterns}
	if len(allowedSignals) > 0 {
		return friction.ReconcileStaleSignals(ctx, store, allowedSignals)
	}
	return friction.ReconcileSessionsWithOptions(ctx, store, ids, permanent, dropChanged)
}

type pgFrictionReconcileStore struct {
	tx           *sql.Tx
	isCockroach  bool
	seatPatterns []friction.SeatPattern
}

func (s *pgFrictionReconcileStore) CheckWriteAccess(ctx context.Context, permanent bool) error {
	// Per-session Trash/Restore/Delete checks SELECT on insights up front and
	// lets DeleteFrictionReviewInsights require DELETE only when a matching
	// friction_review summary row exists for an affected date.
	return checkPGFrictionReconcilePrivileges(ctx, s.tx, permanent, false)
}

func pgFrictionLocation(timezone string) *time.Location {
	if timezone != "" {
		if loc, err := time.LoadLocation(timezone); err == nil {
			return loc
		}
	}
	return time.UTC
}

func (s *pgFrictionReconcileStore) DigestDatesForSessions(ctx context.Context, ids []string) ([]string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT DISTINCT subject_id, date
		FROM friction_digest_sessions
		WHERE subject_kind = 'session' AND subject_id = ANY($1)
		ORDER BY date`, ids)
	if err != nil {
		return nil, fmt.Errorf("finding friction digest dates for sessions: %w", err)
	}
	defer rows.Close()
	dateSet := map[string]bool{}
	memberIDs := map[string]bool{}
	for rows.Next() {
		var sid, date string
		if err := rows.Scan(&sid, &date); err != nil {
			return nil, err
		}
		memberIDs[sid] = true
		dateSet[date] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// Look up digests where any of ids was recorded in sessions_skipped by
	// primary key so formerly skipped sessions that later became reviewable on
	// another date are scrubbed without scanning friction_digests.
	skipRows, err := s.tx.QueryContext(ctx, `
		SELECT DISTINCT date
		FROM friction_digest_skipped_sessions
		WHERE subject_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("finding skipped friction digest dates for sessions: %w", err)
	}
	defer skipRows.Close()
	for skipRows.Next() {
		var date string
		if err := skipRows.Scan(&date); err != nil {
			return nil, err
		}
		dateSet[date] = true
	}
	if err := skipRows.Err(); err != nil {
		return nil, err
	}
	if err := skipRows.Close(); err != nil {
		return nil, err
	}

	// When restoring a live over-budget skipped session not recorded in
	// friction_digest_sessions, locate its digest date by primary key using
	// its activity timestamp +/- 1 UTC day.
	candidateDates := map[string]bool{}
	liveSkippedTS := map[string]time.Time{}
	sessRows, err := s.tx.QueryContext(ctx, `
		SELECT id, COALESCE(ended_at, started_at)
		FROM sessions
		WHERE deleted_at IS NULL
		  AND id = ANY($1)
		  AND (friction_rules_version = $2 OR friction_rules_version LIKE '%:skipped')`,
		ids, friction.SkippedRulesVersion)
	if err != nil {
		return nil, fmt.Errorf("reading skipped session metadata for friction reconcile: %w", err)
	}
	defer sessRows.Close()
	for sessRows.Next() {
		var (
			id string
			ts sql.NullTime
		)
		if err := sessRows.Scan(&id, &ts); err != nil {
			return nil, err
		}
		if memberIDs[id] || !ts.Valid {
			continue
		}
		liveSkippedTS[id] = ts.Time
		utc := ts.Time.UTC()
		for delta := -1; delta <= 1; delta++ {
			candidateDates[utc.AddDate(0, 0, delta).Format("2006-01-02")] = true
		}
	}
	if err := sessRows.Err(); err != nil {
		return nil, err
	}
	if err := sessRows.Close(); err != nil {
		return nil, err
	}

	if len(candidateDates) > 0 {
		candRows, err := s.tx.QueryContext(ctx, `
			SELECT date, timezone
			FROM friction_digests
			WHERE date = ANY($1)`, slices.Sorted(maps.Keys(candidateDates)))
		if err != nil {
			return nil, fmt.Errorf("checking candidate friction digests: %w", err)
		}
		defer candRows.Close()
		for candRows.Next() {
			var date, tz string
			if err := candRows.Scan(&date, &tz); err != nil {
				return nil, err
			}
			if dateSet[date] {
				continue
			}
			loc := pgFrictionLocation(tz)
			for _, ts := range liveSkippedTS {
				if ts.In(loc).Format("2006-01-02") == date {
					dateSet[date] = true
					break
				}
			}
		}
		if err := candRows.Err(); err != nil {
			return nil, err
		}
	}

	return slices.Sorted(maps.Keys(dateSet)), nil
}

func (s *pgFrictionReconcileStore) PatternsByLastSubject(ctx context.Context, ids []string) (map[string]string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT fingerprint, last_seen_date
		FROM friction_patterns
		WHERE last_subject_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("finding friction patterns for sessions: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var fp, lastDate string
		if err := rows.Scan(&fp, &lastDate); err != nil {
			return nil, err
		}
		out[fp] = lastDate
	}
	return out, rows.Err()
}

func (s *pgFrictionReconcileStore) PatternsCoveringDates(ctx context.Context, dates []string) ([]string, error) {
	if len(dates) == 0 {
		return nil, nil
	}
	rows, err := s.tx.QueryContext(ctx, `
		SELECT DISTINCT p.fingerprint
		FROM friction_patterns p
		JOIN unnest($1::text[]) AS d(date)
		  ON p.first_seen_date <= d.date AND p.last_seen_date >= d.date
		WHERE p.kind <> 'diagnostic'
		  AND NOT EXISTS (
			SELECT 1 FROM friction_digest_sessions ds
			WHERE ds.subject_id = p.last_subject_id
			  AND ds.subject_kind = 'diagnostic'
		  )
		ORDER BY p.fingerprint`, dates)
	if err != nil {
		return nil, fmt.Errorf("finding friction patterns covering dates: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, err
		}
		out = append(out, fp)
	}
	return out, rows.Err()
}

func (s *pgFrictionReconcileStore) DeleteDigestMembers(ctx context.Context, ids []string) error {
	if _, err := s.tx.ExecContext(ctx, `
		DELETE FROM friction_digest_sessions
		WHERE subject_kind = 'session' AND subject_id = ANY($1)`, ids,
	); err != nil {
		return fmt.Errorf("deleting friction digest membership: %w", err)
	}
	if _, err := s.tx.ExecContext(ctx, `
		DELETE FROM friction_digest_skipped_sessions
		WHERE subject_id = ANY($1)`, ids,
	); err != nil {
		return fmt.Errorf("deleting skipped friction digest membership: %w", err)
	}
	return nil
}

func (s *pgFrictionReconcileStore) DeleteDigestMembersForDate(ctx context.Context, date string, ids []string) error {
	if _, err := s.tx.ExecContext(ctx, `
		DELETE FROM friction_digest_sessions
		WHERE date = $1 AND subject_kind = 'session' AND subject_id = ANY($2)`, date, ids,
	); err != nil {
		return fmt.Errorf("deleting friction digest membership for %s: %w", date, err)
	}
	return nil
}

func (s *pgFrictionReconcileStore) LoadDigestForReconcile(ctx context.Context, date string) (string, int, bool, error) {
	// Acquire the per-date insight lock BEFORE locking friction_digests so
	// InsertInsight (which takes the insight lock then reads friction_digests)
	// strictly serializes with reconcile and never sees a stale revision.
	if !s.isCockroach {
		if err := lockPGFrictionInsightDateTx(ctx, s.tx, date); err != nil {
			return "", 0, false, err
		}
	}
	var (
		snapshotJSON string
		revision     int
	)
	err := s.tx.QueryRowContext(ctx, `
		SELECT snapshot_json, revision
		FROM friction_digests
		WHERE date = $1
		FOR UPDATE`, date,
	).Scan(&snapshotJSON, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("reading friction digest %s for reconcile: %w", date, err)
	}
	return snapshotJSON, revision, true, nil
}

func (s *pgFrictionReconcileStore) machineLabelsTx(ctx context.Context) (map[string]string, error) {
	var canRead bool
	if err := s.tx.QueryRowContext(ctx, `
		SELECT COALESCE(
			to_regclass('sync_metadata') IS NOT NULL
			AND has_table_privilege(to_regclass('sync_metadata'), 'SELECT'),
			false)`).Scan(&canRead); err != nil {
		return nil, fmt.Errorf("checking sync_metadata privileges: %w", err)
	}
	if !canRead {
		return map[string]string{}, nil
	}
	rows, err := s.tx.QueryContext(ctx, `
		SELECT key, value FROM sync_metadata
		WHERE key LIKE $1 ESCAPE '\'`,
		strings.ReplaceAll(db.MachineLabelKeyPrefix, "_", "\\_")+"%",
	)
	if err != nil {
		return nil, fmt.Errorf("reading machine labels: %w", err)
	}
	defer rows.Close()
	labels := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		labels[strings.TrimPrefix(k, db.MachineLabelKeyPrefix)] = v
	}
	return labels, rows.Err()
}

func (s *pgFrictionReconcileStore) LiveDigestMembers(ctx context.Context, date string) (map[string]friction.DigestMember, error) {
	labels, err := s.machineLabelsTx(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.tx.QueryContext(ctx, `
		SELECT s.id, s.machine, COALESCE(s.file_path, ''), s.agent,
		       (s.parent_session_id IS NOT NULL AND s.relationship_type = 'subagent')
		FROM friction_digest_sessions ds
		JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.date = $1 AND ds.subject_kind = 'session' AND s.deleted_at IS NULL`, date)
	if err != nil {
		return nil, fmt.Errorf("loading live friction digest members for %s: %w", date, err)
	}
	defer rows.Close()
	out := map[string]friction.DigestMember{}
	for rows.Next() {
		var (
			m       friction.DigestMember
			machine string
		)
		if err := rows.Scan(&m.SubjectID, &machine, &m.FilePath, &m.Agent, &m.IsSubAgent); err != nil {
			return nil, err
		}
		m.Machine = machine
		if label := labels[machine]; label != "" {
			m.Machine = label
		}
		out[m.SubjectID] = m
	}
	return out, rows.Err()
}

func (s *pgFrictionReconcileStore) LiveSessionIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := s.tx.QueryContext(ctx, `SELECT id FROM sessions WHERE deleted_at IS NULL AND id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("checking live friction sessions: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *pgFrictionReconcileStore) LiveSkippedSessionIDsForDate(ctx context.Context, date, timezone string, ids []string) ([]string, error) {
	loc := pgFrictionLocation(timezone)
	rows, err := s.tx.QueryContext(ctx, `
		SELECT s.id, COALESCE(s.ended_at, s.started_at),
		       EXISTS (
		           SELECT 1 FROM friction_digest_skipped_sessions sk
		           WHERE sk.subject_id = s.id AND sk.date = $3
		       )
		FROM sessions s
		WHERE s.deleted_at IS NULL
		  AND s.id = ANY($1)
		  AND (
		      EXISTS (
		          SELECT 1 FROM friction_digest_skipped_sessions sk
		          WHERE sk.subject_id = s.id AND sk.date = $3
		      )
		      OR (
		          (s.friction_rules_version = $2 OR s.friction_rules_version LIKE '%:skipped')
		          AND NOT EXISTS (
		              SELECT 1 FROM friction_digest_sessions ds
		              WHERE ds.subject_id = s.id AND ds.subject_kind = 'session'
		          )
		      )
		  )`, ids, friction.SkippedRulesVersion, date)
	if err != nil {
		return nil, fmt.Errorf("loading live skipped friction sessions for %s: %w", date, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var (
			id            string
			ts            sql.NullTime
			hasMembership bool
		)
		if err := rows.Scan(&id, &ts, &hasMembership); err != nil {
			return nil, err
		}
		if hasMembership || (ts.Valid && ts.Time.In(loc).Format("2006-01-02") == date) {
			out = append(out, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

func (s *pgFrictionReconcileStore) LoadRestoredSignals(
	ctx context.Context, members map[string]friction.DigestMember, ids []string,
) ([]friction.Signal, error) {
	// Verify any restored sessions with empty friction_rules_version so
	// pre-upgrade rewrites performed while trashed cannot resurrect stale text.
	staleIDs, staleSessions, err := staleUnverifiedPGFindingsForIDs(ctx, s.tx, ids)
	if err != nil {
		return nil, err
	}
	var staleSet map[int64]bool
	if len(staleIDs) > 0 {
		staleSet = make(map[int64]bool, len(staleIDs))
		for _, id := range staleIDs {
			staleSet[id] = true
		}
		var canDeleteFindings bool
		if err := s.tx.QueryRowContext(ctx, `
			SELECT COALESCE(
				has_table_privilege(to_regclass('friction_findings'), 'DELETE')
				AND has_table_privilege(to_regclass('sessions'), 'UPDATE'),
				false)`).Scan(&canDeleteFindings); err != nil {
			return nil, fmt.Errorf("checking friction_findings delete privilege: %w", err)
		}
		if !canDeleteFindings {
			return nil, fmt.Errorf("scrubbing stale restored friction findings: role lacks DELETE privilege on friction_findings or UPDATE privilege on sessions: %w", errInsufficientFrictionPrivileges)
		}
		if _, err := s.tx.ExecContext(ctx, `DELETE FROM friction_findings WHERE id = ANY($1)`, staleIDs); err != nil {
			return nil, fmt.Errorf("deleting stale restored friction findings: %w", err)
		}
		for _, sid := range staleSessions {
			if _, err := s.tx.ExecContext(ctx, `
				UPDATE sessions
				SET friction_hash = '',
				    friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = $1)
				WHERE id = $1`, sid,
			); err != nil {
				return nil, fmt.Errorf("updating stale restored friction count for %s: %w", sid, err)
			}
		}
	}
	rows, err := s.tx.QueryContext(ctx, `
		SELECT id, session_id, kind, detector, message_ordinal, call_index,
		       tool_name, label, text, evidence, title, fingerprint, occurred_at, seq
		FROM friction_findings
		WHERE session_id = ANY($1)
		ORDER BY session_id, seq, id`, ids)
	if err != nil {
		return nil, fmt.Errorf("loading restored friction findings: %w", err)
	}
	defer rows.Close()
	out := []friction.Signal{}
	loadedSessions := make(map[string]bool, len(ids))
	for rows.Next() {
		var (
			rowID    int64
			f        db.FrictionFinding
			ord, cal sql.NullInt64
			occurred sql.NullTime
		)
		if err := rows.Scan(&rowID, &f.SessionID, &f.Kind, &f.Detector, &ord, &cal,
			&f.ToolName, &f.Label, &f.Text, &f.Evidence, &f.Title, &f.Fingerprint,
			&occurred, &f.Seq); err != nil {
			return nil, err
		}
		if staleSet[rowID] {
			continue
		}
		if ord.Valid {
			f.MessageOrdinal = new(int(ord.Int64))
		}
		if cal.Valid {
			f.CallIndex = new(int(cal.Int64))
		}
		if occurred.Valid {
			t := occurred.Time.UTC()
			f.OccurredAt = &t
		}
		m := members[f.SessionID]
		dims := friction.Dims{
			Seat:    friction.SeatFromPath(m.FilePath, s.seatPatterns),
			Agent:   m.Agent,
			Machine: m.Machine,
		}
		loadedSessions[f.SessionID] = true
		out = append(out, f.ToDigestSignal(dims, friction.SubjectSession))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var missingIDs []string
	for _, id := range ids {
		if !loadedSessions[id] {
			missingIDs = append(missingIDs, id)
		}
	}
	if len(missingIDs) > 0 {
		var unbackfilled []db.Session
		if err := func() error {
			sRows, err := s.tx.QueryContext(ctx, `
				SELECT id, agent, machine, parent_session_id, relationship_type,
				       context_pressure_max, message_count
				FROM sessions
				WHERE id = ANY($1) AND friction_rules_version = ''`, missingIDs)
			if err != nil {
				return fmt.Errorf("checking unbackfilled restored sessions: %w", err)
			}
			defer sRows.Close()
			for sRows.Next() {
				var (
					sess     db.Session
					parent   sql.NullString
					pressure sql.NullFloat64
				)
				if err := sRows.Scan(&sess.ID, &sess.Agent, &sess.Machine, &parent, &sess.RelationshipType, &pressure, &sess.MessageCount); err != nil {
					return err
				}
				if parent.Valid {
					sess.ParentSessionID = &parent.String
				}
				if pressure.Valid {
					sess.ContextPressureMax = &pressure.Float64
				}
				unbackfilled = append(unbackfilled, sess)
			}
			return sRows.Err()
		}(); err != nil {
			return nil, err
		}
		for _, sess := range unbackfilled {
			ok, err := frictionVerifyBudgetPG(ctx, s.tx, sess.ID)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			msgs, err := loadPGMessagesWithQueryer(ctx, s.tx, sess.ID)
			if err != nil {
				return nil, err
			}
			m := members[sess.ID]
			dims := friction.Dims{
				Seat:    friction.SeatFromPath(m.FilePath, s.seatPatterns),
				Agent:   cmp.Or(m.Agent, sess.Agent),
				Machine: cmp.Or(m.Machine, sess.Machine),
			}
			out = append(out, db.DeriveDigestSignalsFromMessages(sess, msgs, config.ArchiveContentFull, dims)...)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SubjectID != out[j].SubjectID {
			return out[i].SubjectID < out[j].SubjectID
		}
		return out[i].Seq < out[j].Seq
	})
	return out, nil
}

func (s *pgFrictionReconcileStore) SaveReconciledDigest(
	ctx context.Context, date string, sessionsScanned int,
	snapJSON, summaryJSON, markdown []byte, markdownSHA256 string, nextRevision int,
) error {
	if _, err := s.tx.ExecContext(ctx, `
		UPDATE friction_digests
		SET sessions_scanned = $1, snapshot_json = $2, summary_json = $3,
		    markdown = $4, markdown_sha256 = $5, revision = $6
		WHERE date = $7`,
		sessionsScanned, string(snapJSON), string(summaryJSON),
		string(markdown), markdownSHA256, nextRevision, date,
	); err != nil {
		return fmt.Errorf("updating reconciled friction digest %s: %w", date, err)
	}
	skippedIDs, err := friction.SkippedSessionIDs(snapJSON)
	if err != nil {
		return fmt.Errorf("decoding reconciled skipped sessions for %s: %w", date, err)
	}
	if _, err := s.tx.ExecContext(ctx, `
		DELETE FROM friction_digest_skipped_sessions
		WHERE date = $1
		  AND NOT EXISTS (
		      SELECT 1 FROM sessions s
		      WHERE s.id = friction_digest_skipped_sessions.subject_id
		        AND s.deleted_at IS NOT NULL
		  )`, date,
	); err != nil {
		return fmt.Errorf("clearing reconciled skipped sessions for %s: %w", date, err)
	}
	for _, sid := range skippedIDs {
		if _, err := s.tx.ExecContext(ctx, `
			INSERT INTO friction_digest_skipped_sessions (subject_id, date)
			VALUES ($1, $2) ON CONFLICT (subject_id, date) DO NOTHING`,
			sid, date,
		); err != nil {
			return fmt.Errorf("recording reconciled skipped session %s for %s: %w", sid, date, err)
		}
	}
	return nil
}

func (s *pgFrictionReconcileStore) DeleteFrictionReviewInsights(ctx context.Context, date string, keepRevision int) error {
	var (
		hasInsights bool
		canSelect   bool
		canDelete   bool
	)
	if err := s.tx.QueryRowContext(ctx, `
		SELECT
			to_regclass('insights') IS NOT NULL,
			COALESCE(has_table_privilege(to_regclass('insights'), 'SELECT'), false),
			COALESCE(has_table_privilege(to_regclass('insights'), 'DELETE'), false)`,
	).Scan(&hasInsights, &canSelect, &canDelete); err != nil {
		return fmt.Errorf("checking insights reconcile privileges: %w", err)
	}
	if !hasInsights {
		return nil
	}
	if keepRevision <= 0 {
		if canDelete {
			if _, err := s.tx.ExecContext(ctx, `
				DELETE FROM insights
				WHERE type = 'llm_canned' AND kind = 'friction_review'
				  AND date_from = $1 AND date_to = $1`, date,
			); err != nil {
				return fmt.Errorf("deleting friction review insights for %s: %w", date, err)
			}
			return nil
		}
		if !canSelect {
			return fmt.Errorf("purging saved friction_review summaries for %s: role lacks SELECT/DELETE privileges on insights", date)
		}
		var hasMatching bool
		if err := s.tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM insights
				WHERE type = 'llm_canned' AND kind = 'friction_review'
				  AND date_from = $1 AND date_to = $1
			)`, date,
		).Scan(&hasMatching); err != nil {
			return fmt.Errorf("checking saved friction_review summaries for %s: %w", date, err)
		}
		if hasMatching {
			return fmt.Errorf("purging saved friction_review summaries for %s: role lacks DELETE privilege on insights", date)
		}
		return nil
	}
	if !canSelect {
		return fmt.Errorf("purging saved friction_review summaries for %s: role lacks SELECT privilege on insights", date)
	}
	rows, err := s.tx.QueryContext(ctx, `
		SELECT id, COALESCE(provenance_json, '')
		FROM insights
		WHERE type = 'llm_canned' AND kind = 'friction_review'
		  AND date_from = $1 AND date_to = $1`, date)
	if err != nil {
		return fmt.Errorf("reading friction review insights for %s: %w", date, err)
	}
	defer rows.Close()
	var staleIDs []int64
	for rows.Next() {
		var (
			id   int64
			prov string
		)
		if err := rows.Scan(&id, &prov); err != nil {
			return fmt.Errorf("scanning friction review insight for %s: %w", date, err)
		}
		if rev, ok := friction.DigestRevisionFromProvenance(prov); !ok || rev != keepRevision {
			staleIDs = append(staleIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading friction review insights for %s: %w", date, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("reading friction review insights for %s: %w", date, err)
	}
	if len(staleIDs) == 0 {
		return nil
	}
	if !canDelete {
		return fmt.Errorf("purging saved friction_review summaries for %s: role lacks DELETE privilege on insights", date)
	}
	if _, err := s.tx.ExecContext(ctx,
		`DELETE FROM insights WHERE id = ANY($1)`, staleIDs,
	); err != nil {
		return fmt.Errorf("deleting stale friction review insights for %s: %w", date, err)
	}
	return nil
}

func (s *pgFrictionReconcileStore) LoadPatternRanges(ctx context.Context, fingerprints []string) (map[string]bool, string, string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT fingerprint, first_seen_date, last_seen_date
		FROM friction_patterns
		WHERE fingerprint = ANY($1)
		ORDER BY fingerprint
		FOR UPDATE`, fingerprints)
	if err != nil {
		return nil, "", "", fmt.Errorf("locking friction patterns for reconcile: %w", err)
	}
	defer rows.Close()
	existing := map[string]bool{}
	var minDate, maxDate string
	for rows.Next() {
		var fp, first, last string
		if err := rows.Scan(&fp, &first, &last); err != nil {
			return nil, "", "", err
		}
		existing[fp] = true
		if minDate == "" || (first != "" && first < minDate) {
			minDate = first
		}
		if maxDate == "" || last > maxDate {
			maxDate = last
		}
	}
	return existing, minDate, maxDate, rows.Err()
}

func (s *pgFrictionReconcileStore) LoadDigestSnapshotsInRange(ctx context.Context, minDate, maxDate string) (map[string]string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT date, snapshot_json FROM friction_digests
		WHERE date >= $1 AND date <= $2 ORDER BY date ASC`, minDate, maxDate)
	if err != nil {
		return nil, fmt.Errorf("loading friction digests for pattern recompute: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var date, raw string
		if err := rows.Scan(&date, &raw); err != nil {
			return nil, err
		}
		out[date] = raw
	}
	return out, rows.Err()
}

func (s *pgFrictionReconcileStore) UpsertRecomputedPattern(ctx context.Context, fp string, rec friction.RecomputedPattern) error {
	var ordArg any
	if rec.LastOrdinal != nil {
		ordArg = *rec.LastOrdinal
	}
	if _, err := s.tx.ExecContext(ctx, `
		INSERT INTO friction_patterns (
			fingerprint, kind, title, first_seen_date, last_seen_date,
			occurrence_count, session_count, last_subject_id, last_ordinal
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (fingerprint) DO UPDATE SET
			kind = EXCLUDED.kind,
			title = EXCLUDED.title,
			first_seen_date = EXCLUDED.first_seen_date,
			last_seen_date = EXCLUDED.last_seen_date,
			occurrence_count = EXCLUDED.occurrence_count,
			session_count = EXCLUDED.session_count,
			last_subject_id = EXCLUDED.last_subject_id,
			last_ordinal = EXCLUDED.last_ordinal`,
		fp, rec.Kind, rec.Title, rec.FirstSeenDate, rec.LastSeenDate,
		rec.OccurrenceCount, rec.SessionCount, rec.LastSubjectID, ordArg,
	); err != nil {
		return fmt.Errorf("upserting friction pattern %s after reconcile: %w", fp, err)
	}
	return nil
}

func (s *pgFrictionReconcileStore) DeleteEmptyPattern(ctx context.Context, fp string) error {
	if _, err := s.tx.ExecContext(ctx, `DELETE FROM friction_patterns WHERE fingerprint = $1`, fp); err != nil {
		return fmt.Errorf("deleting friction pattern %s: %w", fp, err)
	}
	var hasFilingState bool
	if err := s.tx.QueryRowContext(ctx, `SELECT to_regclass('friction_filing_state') IS NOT NULL`).Scan(&hasFilingState); err != nil {
		return fmt.Errorf("checking friction_filing_state table: %w", err)
	}
	if hasFilingState {
		if _, err := s.tx.ExecContext(ctx,
			`DELETE FROM friction_filing_state WHERE fingerprint = $1 AND state <> 'paused'`, fp,
		); err != nil {
			return fmt.Errorf("deleting friction filing state %s: %w", fp, err)
		}
	}
	return nil
}

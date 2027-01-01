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

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
)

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
	for _, table := range []string{"friction_digests", "friction_digest_sessions", "friction_patterns"} {
		if !pgHasTable(ctx, s.pg, table) {
			s.runtimeState().frictionAvailable.Store(false)
			return
		}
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
	// Push updates each session in the same transaction as its findings and
	// usage. On PostgreSQL, acquire transaction-scoped advisory locks in
	// sorted session-ID order so concurrent permanent deletions serialize with
	// saving this digest without requiring UPDATE privilege on sessions.
	// CockroachDB runs SERIALIZABLE transactions by default.
	orderedSubjects := slices.Clone(subjects)
	sort.Slice(orderedSubjects, func(i, j int) bool {
		return orderedSubjects[i].SubjectID < orderedSubjects[j].SubjectID
	})
	if !s.cockroach {
		sessionIDs := make([]string, 0, len(orderedSubjects))
		for _, sub := range orderedSubjects {
			if cmp.Or(sub.SubjectKind, friction.SubjectSession) == friction.SubjectSession && sub.SubjectID != "" {
				sessionIDs = append(sessionIDs, sub.SubjectID)
			}
		}
		if err := lockPGFrictionSessionsTx(ctx, tx, sessionIDs); err != nil {
			return err
		}
	}
	versionQuery := `SELECT ` + column + `::text FROM sessions WHERE id = $1 AND deleted_at IS NULL`
	for _, sub := range orderedSubjects {
		if sub.SessionVersion == "" {
			continue
		}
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
	for _, p := range patterns {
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
	return &d, nil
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

func lockPGFrictionSessionsTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return nil
	}
	slices.Sort(unique)
	_, err := tx.ExecContext(ctx, `
		WITH ordered AS MATERIALIZED (
			SELECT id FROM unnest($1::text[]) WITH ORDINALITY AS t(id, ord)
			ORDER BY ord
		)
		SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || ':friction:session:' || id, 0))
		FROM ordered`, unique)
	if err != nil {
		return fmt.Errorf("locking friction sessions: %w", err)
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

// purgePGDeletedSessionsFromFrictionTx mirrors SQLite's
// purgeDeletedSessionsFromFrictionTx via the shared friction.PurgeDeletedSessions
// driver. Schemas without friction review tables skip cleanly. Write privileges
// are verified only after finding affected friction rows so restricted roles
// deleting sessions with no friction data succeed.
func purgePGDeletedSessionsFromFrictionTx(ctx context.Context, tx *sql.Tx, ids []string) error {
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
				has_table_privilege(to_regclass('friction_digest_sessions'), 'SELECT')
				AND has_table_privilege(to_regclass('friction_patterns'), 'SELECT'),
				false),
			version() LIKE 'CockroachDB%'`,
	).Scan(&hasTables, &canInspect, &isCockroach); err != nil {
		return fmt.Errorf("checking friction purge tables: %w", err)
	}
	if !hasTables {
		return nil
	}
	if !canInspect {
		return errors.New("checking friction tables for deleted sessions: role lacks SELECT privilege on friction_digest_sessions or friction_patterns")
	}
	if !isCockroach {
		if err := lockPGFrictionSessionsTx(ctx, tx, ids); err != nil {
			return err
		}
	}
	return friction.PurgeDeletedSessions(ctx, &pgFrictionPurgeStore{tx: tx, isCockroach: isCockroach}, ids)
}

type pgFrictionPurgeStore struct {
	tx          *sql.Tx
	isCockroach bool
}

func (s *pgFrictionPurgeStore) CheckWriteAccess(ctx context.Context) error {
	var canWrite bool
	if err := s.tx.QueryRowContext(ctx, `
		SELECT COALESCE(
			has_table_privilege(to_regclass('friction_digests'), 'SELECT')
			AND has_table_privilege(to_regclass('friction_digests'), 'UPDATE')
			AND has_table_privilege(to_regclass('friction_digest_sessions'), 'DELETE')
			AND has_table_privilege(to_regclass('friction_patterns'), 'UPDATE')
			AND has_table_privilege(to_regclass('friction_patterns'), 'DELETE'),
			false)`,
	).Scan(&canWrite); err != nil {
		return fmt.Errorf("checking friction purge write privileges: %w", err)
	}
	if !canWrite {
		return errors.New("purging deleted sessions from friction tables: role lacks required UPDATE/DELETE privileges on friction_digests, friction_digest_sessions, or friction_patterns")
	}
	return nil
}

func (s *pgFrictionPurgeStore) DigestMembersByDate(ctx context.Context, ids []string) (map[string]int, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT date, COUNT(*)::int
		FROM friction_digest_sessions
		WHERE subject_kind = 'session' AND subject_id = ANY($1)
		GROUP BY date`, ids)
	if err != nil {
		return nil, fmt.Errorf("finding friction digest dates for deleted sessions: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var date string
		var count int
		if err := rows.Scan(&date, &count); err != nil {
			return nil, err
		}
		out[date] += count
	}
	return out, rows.Err()
}

func (s *pgFrictionPurgeStore) PatternsByLastSubject(ctx context.Context, ids []string) (map[string]string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT fingerprint, last_seen_date
		FROM friction_patterns
		WHERE last_subject_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("finding friction patterns for deleted sessions: %w", err)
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

func (s *pgFrictionPurgeStore) DeleteDigestMembers(ctx context.Context, ids []string) error {
	if _, err := s.tx.ExecContext(ctx, `
		DELETE FROM friction_digest_sessions
		WHERE subject_kind = 'session' AND subject_id = ANY($1)`, ids,
	); err != nil {
		return fmt.Errorf("deleting friction digest membership: %w", err)
	}
	return nil
}

func (s *pgFrictionPurgeStore) LoadDigestForPurge(ctx context.Context, date string) (string, int, bool, error) {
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
		return "", 0, false, fmt.Errorf("reading friction digest %s for purge: %w", date, err)
	}
	return snapshotJSON, revision, true, nil
}

func (s *pgFrictionPurgeStore) SavePurgedDigest(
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
		return fmt.Errorf("updating scrubbed friction digest %s: %w", date, err)
	}
	return nil
}

func (s *pgFrictionPurgeStore) DeleteFrictionReviewInsights(ctx context.Context, date string) error {
	if !s.isCockroach {
		if err := lockPGFrictionInsightDateTx(ctx, s.tx, date); err != nil {
			return err
		}
	}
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
		return fmt.Errorf("checking insights purge privileges: %w", err)
	}
	if !hasInsights {
		return nil
	}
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

func (s *pgFrictionPurgeStore) LoadPatternRanges(ctx context.Context, fingerprints []string) (map[string]bool, string, string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT fingerprint, first_seen_date, last_seen_date
		FROM friction_patterns
		WHERE fingerprint = ANY($1)
		ORDER BY fingerprint
		FOR UPDATE`, fingerprints)
	if err != nil {
		return nil, "", "", fmt.Errorf("locking friction patterns for purge: %w", err)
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

func (s *pgFrictionPurgeStore) LoadDigestSnapshotsInRange(ctx context.Context, minDate, maxDate string) (map[string]string, error) {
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

func (s *pgFrictionPurgeStore) ExistingSessionIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := s.tx.QueryContext(ctx, `SELECT id FROM sessions WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("checking surviving friction sessions: %w", err)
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

func (s *pgFrictionPurgeStore) UpdateRecomputedPattern(ctx context.Context, fp string, rec friction.RecomputedPattern) error {
	var ordArg any
	if rec.LastOrdinal != nil {
		ordArg = *rec.LastOrdinal
	}
	if _, err := s.tx.ExecContext(ctx, `
		UPDATE friction_patterns
		SET occurrence_count = $1, session_count = $2, first_seen_date = $3,
		    last_seen_date = $4, last_subject_id = $5, last_ordinal = $6
		WHERE fingerprint = $7`,
		rec.OccurrenceCount, rec.SessionCount, rec.FirstSeenDate,
		rec.LastSeenDate, rec.LastSubjectID, ordArg, fp,
	); err != nil {
		return fmt.Errorf("updating friction pattern %s after purge: %w", fp, err)
	}
	return nil
}

func (s *pgFrictionPurgeStore) DeleteEmptyPattern(ctx context.Context, fp string) error {
	if _, err := s.tx.ExecContext(ctx, `DELETE FROM friction_patterns WHERE fingerprint = $1`, fp); err != nil {
		return fmt.Errorf("deleting friction pattern %s: %w", fp, err)
	}
	var (
		hasState  bool
		canSelect bool
		canDelete bool
	)
	if err := s.tx.QueryRowContext(ctx, `
		SELECT
			to_regclass('friction_filing_state') IS NOT NULL,
			COALESCE(has_table_privilege(to_regclass('friction_filing_state'), 'SELECT'), false),
			COALESCE(has_table_privilege(to_regclass('friction_filing_state'), 'DELETE'), false)`,
	).Scan(&hasState, &canSelect, &canDelete); err != nil {
		return fmt.Errorf("checking friction_filing_state purge privilege: %w", err)
	}
	if !hasState {
		return nil
	}
	if canDelete {
		if _, err := s.tx.ExecContext(ctx,
			`DELETE FROM friction_filing_state WHERE fingerprint = $1 AND state <> 'paused'`, fp,
		); err != nil {
			return fmt.Errorf("deleting friction filing state %s: %w", fp, err)
		}
		return nil
	}
	if !canSelect {
		return fmt.Errorf("purging friction filing state %s: role lacks SELECT/DELETE privileges on friction_filing_state", fp)
	}
	var hasStale bool
	if err := s.tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM friction_filing_state
			WHERE fingerprint = $1 AND state <> 'paused'
		)`, fp,
	).Scan(&hasStale); err != nil {
		return fmt.Errorf("checking friction filing state %s: %w", fp, err)
	}
	if hasStale {
		return fmt.Errorf("purging friction filing state %s: role lacks DELETE privilege on friction_filing_state", fp)
	}
	return nil
}

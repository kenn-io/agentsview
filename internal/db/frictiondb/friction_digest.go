package frictiondb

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
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/friction"
)

// ErrFrictionDigestConflict reports that another builder wrote the digest
// row first (or the expected revision moved). The caller treats it as
// "already built", never as a failure to retry blindly.
var ErrFrictionDigestConflict = errors.New("friction digest was written concurrently")

// ErrFrictionMembershipConflict means another date claimed a selected subject.
// The complete save rolls back; a new build must select subjects again.
var ErrFrictionMembershipConflict = errors.New("friction subject belongs to another digest date")

// ErrFrictionSubjectsChanged requires reloading inputs after a concurrent push.
var ErrFrictionSubjectsChanged = errors.New("friction subjects changed during the build")

// FrictionSubject is one candidate subject for a digest date.
type FrictionSubject struct {
	SubjectID, SubjectKind, Machine, FilePath, Agent string
	IsSubAgent                                       bool
	LastActivity                                     time.Time
	RulesVersion                                     string
	// SessionVersion is the PostgreSQL row version captured before reading
	// findings and usage. SQLite builds use the caller's sync barrier instead.
	SessionVersion string
}

// FrictionDigest is one stored digest row.
type FrictionDigest struct {
	Date, Timezone, RulesVersion        string
	BuiltAt                             time.Time
	Revision, SessionsScanned           int
	SnapshotJSON, SummaryJSON, Markdown []byte
	MarkdownSHA256, RunID               string
}

// FrictionDigestSubject records that a subject was reviewed into a date.
type FrictionDigestSubject struct {
	SubjectID, Date, SubjectKind string
	SessionVersion               string
}

// FrictionPatternUpdate is one (fingerprint, subject) contribution to local
// recurrence counts for a digest date. SubjectID and Ordinal identify the
// day's latest example, which may come from another subject.
type FrictionPatternUpdate struct {
	Fingerprint, Kind, Title, Date, SubjectID string
	Ordinal                                   *int
	Occurrences                               int
}

const frictionPendingDatesSQL = `
  SELECT COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''))
  FROM sessions s
  LEFT JOIN friction_digest_sessions ds ON ds.subject_id = s.id
  WHERE s.deleted_at IS NULL AND ds.subject_id IS NULL
   AND s.friction_rules_version <> ?
   AND COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, '')) >= ?
   AND COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, '')) < ?`

// FrictionPendingDates finds unrecorded sessions across the backfill window,
// including dates whose digest already exists.
func (store *Friction) FrictionPendingDates(ctx context.Context, first, last string, loc *time.Location) ([]string, error) {
	from, _, err := db.FrictionDayBounds(first, loc)
	if err != nil {
		return nil, err
	}
	_, to, err := db.FrictionDayBounds(last, loc)
	if err != nil {
		return nil, err
	}
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := store.Reader().QueryContext(ctx, frictionPendingDatesSQL,
		friction.SkippedRulesVersion,
		from.Add(-24*time.Hour).UTC().Format(time.RFC3339),
		to.Add(24*time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("listing pending friction dates: %w", err)
	}
	defer rows.Close()
	dates := map[string]bool{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		ts, err := db.ParseTimestamp(raw)
		if err != nil {
			continue
		}
		date := ts.In(loc).Format("2006-01-02")
		if date >= first && date <= last {
			dates[date] = true
		}
	}
	return slices.Sorted(maps.Keys(dates)), rows.Err()
}

func frictionMarkdownSHA(md []byte) string {
	sum := sha256.Sum256(md)
	return hex.EncodeToString(sum[:])
}

const frictionSubjectsSQL = `
 WITH candidates AS (
  SELECT s.id, '' AS digest_date
  FROM sessions s
  WHERE s.deleted_at IS NULL
   AND COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, '')) >= ?1
   AND COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, '')) < ?2
   AND NOT EXISTS (SELECT 1 FROM friction_digest_sessions ds WHERE ds.subject_id = s.id)
  UNION ALL
  SELECT subject_id, date FROM friction_digest_sessions WHERE ?3 = 1 AND date = ?4
 )
 SELECT s.id, s.machine, COALESCE(s.file_path, ''), s.agent,
  CASE WHEN s.parent_session_id IS NOT NULL AND s.relationship_type = 'subagent' THEN 1 ELSE 0 END,
  COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), ''), s.friction_rules_version,
  c.digest_date
 FROM candidates c JOIN sessions s ON s.id = c.id
 WHERE s.deleted_at IS NULL`

// FrictionSubjectsForDate returns sessions whose last activity falls on the
// local date and that are not yet in any digest; with includeDigested it
// also returns the subjects already recorded for date (rebuild keeps
// membership, spec §8.5). Trashed sessions are never subjects. Sessions over
// budget are included so the runner can report them without recording membership.
func (store *Friction) FrictionSubjectsForDate(
	ctx context.Context, date string, loc *time.Location, includeDigested bool,
) ([]FrictionSubject, error) {
	from, to, err := db.FrictionDayBounds(date, loc)
	if err != nil {
		return nil, err
	}
	labels, err := store.GetMachineLabels(ctx)
	if err != nil {
		return nil, err
	}
	// Stored RFC3339 timestamps can retain their source offset. Widen the
	// text range by a day, then compare instants after parsing each row.
	lo := from.Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	hi := to.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	rows, err := store.Reader().QueryContext(ctx, frictionSubjectsSQL,
		lo, hi, usagedb.BoolInt(includeDigested), date,
	)
	if err != nil {
		return nil, fmt.Errorf("listing friction subjects: %w", err)
	}
	defer rows.Close()
	out := []FrictionSubject{}
	for rows.Next() {
		var (
			s             FrictionSubject
			machine, last string
			sub           int
			digestDate    string
		)
		if err := rows.Scan(&s.SubjectID, &machine, &s.FilePath, &s.Agent, &sub,
			&last, &s.RulesVersion, &digestDate); err != nil {
			return nil, fmt.Errorf("scanning friction subject: %w", err)
		}
		if last != "" {
			ts, err := db.ParseTimestamp(last)
			if err != nil {
				log.Printf("friction: session %s has unparseable activity time %q", s.SubjectID, last)
				continue
			}
			s.LastActivity = ts.UTC()
		}
		if digestDate == "" && (s.LastActivity.IsZero() ||
			s.LastActivity.Before(from) || !s.LastActivity.Before(to)) {
			continue
		}
		s.SubjectKind = friction.SubjectSession
		s.SessionVersion = "live"
		s.IsSubAgent = sub != 0
		s.Machine = machine
		if label := labels[machine]; label != "" {
			s.Machine = label
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// FrictionFindingsForSubjects returns stored findings for the subjects,
// ordered by (session_id, seq). Callers impose subject order.
func (store *Friction) FrictionFindingsForSubjects(
	ctx context.Context, subjectIDs []string,
) ([]db.FrictionFinding, error) {
	out := []db.FrictionFinding{}
	err := db.QueryChunked(subjectIDs, func(chunk []string) error {
		ph, args := db.InPlaceholders(chunk)
		rows, err := store.Reader().QueryContext(ctx, `
			SELECT session_id, kind, detector, message_ordinal, call_index,
				tool_name, label, text, evidence, title, fingerprint,
				occurred_at, seq, rules_version
			FROM friction_findings
			WHERE session_id IN `+ph+`
			ORDER BY session_id, seq, id`, args...)
		if err != nil {
			return fmt.Errorf("loading friction findings: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				f         db.FrictionFinding
				ord, call sql.NullInt64
				occurred  sql.NullString
			)
			if err := rows.Scan(&f.SessionID, &f.Kind, &f.Detector, &ord, &call,
				&f.ToolName, &f.Label, &f.Text, &f.Evidence, &f.Title, &f.Fingerprint,
				&occurred, &f.Seq, &f.RulesVersion); err != nil {
				return fmt.Errorf("scanning friction finding: %w", err)
			}
			if ord.Valid {
				f.MessageOrdinal = new(int(ord.Int64))
			}
			if call.Valid {
				f.CallIndex = new(int(call.Int64))
			}
			if occurred.Valid && occurred.String != "" {
				ts, err := db.ParseTimestamp(occurred.String)
				if err == nil {
					f.OccurredAt = new(ts.UTC())
				}
			}
			out = append(out, f)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SaveFrictionDigest writes a digest, its membership and pattern counts in
// one transaction (spec §8.3 step 9).
func (store *Friction) SaveFrictionDigest(
	ctx context.Context, d FrictionDigest,
	subjects []FrictionDigestSubject, patterns []FrictionPatternUpdate,
) error {
	if err := store.RequireDerivedTextStorage("friction digests"); err != nil {
		return err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning friction digest tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Verify session subjects loaded by FrictionSubjectsForDate (including
	// skipped sessions recorded in snapshot_json) are still live (neither
	// trashed nor deleted concurrently) before writing the digest.
	checkedIDs := map[string]bool{}
	for _, s := range subjects {
		if s.SubjectKind != friction.SubjectSession || s.SessionVersion == "" {
			continue
		}
		checkedIDs[s.SubjectID] = true
		var ok int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ? AND deleted_at IS NULL`, s.SubjectID).Scan(&ok)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFrictionSubjectsChanged
		}
		if err != nil {
			return fmt.Errorf("checking friction session liveness %s: %w", s.SubjectID, err)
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
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ? AND deleted_at IS NULL`, id).Scan(&ok)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFrictionSubjectsChanged
		}
		if err != nil {
			return fmt.Errorf("checking skipped friction session liveness %s: %w", id, err)
		}
	}

	builtAt := d.BuiltAt.UTC().Format(time.RFC3339Nano)
	var res sql.Result
	if d.Revision <= 1 {
		res, err = tx.ExecContext(ctx, `
			INSERT INTO friction_digests (date, timezone, rules_version, built_at,
				revision, sessions_scanned, snapshot_json, summary_json, markdown,
				markdown_sha256, run_id)
			VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(date) DO NOTHING`,
			d.Date, d.Timezone, d.RulesVersion, builtAt, d.SessionsScanned,
			string(d.SnapshotJSON), string(d.SummaryJSON), string(d.Markdown),
			d.MarkdownSHA256, d.RunID)
	} else {
		res, err = tx.ExecContext(ctx, `
			UPDATE friction_digests SET timezone = ?, rules_version = ?,
				built_at = ?, revision = ?, sessions_scanned = ?,
				snapshot_json = ?, summary_json = ?, markdown = ?,
				markdown_sha256 = ?, run_id = ?
			WHERE date = ? AND revision = ?`,
			d.Timezone, d.RulesVersion, builtAt, d.Revision, d.SessionsScanned,
			string(d.SnapshotJSON), string(d.SummaryJSON), string(d.Markdown),
			d.MarkdownSHA256, d.RunID, d.Date, d.Revision-1)
	}
	if err != nil {
		return fmt.Errorf("writing friction digest %s: %w", d.Date, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("writing friction digest %s: %w", d.Date, err)
	} else if n == 0 {
		return ErrFrictionDigestConflict
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM friction_digest_skipped_sessions
		WHERE date = ?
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
			INSERT OR IGNORE INTO friction_digest_skipped_sessions (subject_id, date)
			VALUES (?, ?)`, sid, d.Date); err != nil {
			return fmt.Errorf("recording skipped friction session %s: %w", sid, err)
		}
	}
	for _, s := range subjects {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO friction_digest_sessions (subject_id, date, subject_kind)
			VALUES (?, ?, ?) ON CONFLICT(subject_id) DO NOTHING`,
			s.SubjectID, s.Date, s.SubjectKind)
		if err != nil {
			return fmt.Errorf("recording friction subject %s: %w", s.SubjectID, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("recording friction subject %s: %w", s.SubjectID, err)
		} else if n == 0 {
			var date string
			if err := tx.QueryRowContext(ctx, `SELECT date FROM friction_digest_sessions WHERE subject_id = ?`, s.SubjectID).Scan(&date); err != nil {
				return fmt.Errorf("checking friction membership: %w", err)
			}
			if date != d.Date {
				return ErrFrictionMembershipConflict
			}
		}
	}
	for _, p := range patterns {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO friction_patterns (fingerprint, kind, title,
				first_seen_date, last_seen_date, occurrence_count, session_count,
				last_subject_id, last_ordinal)
			VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?)
			ON CONFLICT(fingerprint) DO UPDATE SET
				kind = excluded.kind,
				title = excluded.title,
				occurrence_count = friction_patterns.occurrence_count + excluded.occurrence_count,
				session_count = friction_patterns.session_count + MIN(excluded.occurrence_count, 1),
				first_seen_date = MIN(friction_patterns.first_seen_date, excluded.first_seen_date),
				last_subject_id = CASE WHEN excluded.last_seen_date >= friction_patterns.last_seen_date
					THEN excluded.last_subject_id ELSE friction_patterns.last_subject_id END,
				last_ordinal = CASE WHEN excluded.last_seen_date >= friction_patterns.last_seen_date
					THEN excluded.last_ordinal ELSE friction_patterns.last_ordinal END,
				last_seen_date = MAX(friction_patterns.last_seen_date, excluded.last_seen_date)`,
			p.Fingerprint, p.Kind, p.Title, p.Date, p.Date, p.Occurrences,
			p.SubjectID, p.Ordinal); err != nil {
			return fmt.Errorf("updating friction pattern %s: %w", p.Fingerprint, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing friction digest %s: %w", d.Date, err)
	}
	return nil
}

// GetFrictionDigest returns the digest for date, or nil when none exists.
func (store *Friction) GetFrictionDigest(ctx context.Context, date string) (*FrictionDigest, error) {
	var (
		d                     FrictionDigest
		builtAt               string
		snapshot, summary, md string
	)
	err := store.Reader().QueryRowContext(ctx, `
		SELECT date, timezone, rules_version, built_at, revision,
			sessions_scanned, snapshot_json, summary_json, markdown,
			markdown_sha256, run_id
		FROM friction_digests WHERE date = ?`, date,
	).Scan(&d.Date, &d.Timezone, &d.RulesVersion, &builtAt, &d.Revision,
		&d.SessionsScanned, &snapshot, &summary, &md, &d.MarkdownSHA256, &d.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading friction digest %s: %w", date, err)
	}
	ts, err := db.ParseTimestamp(builtAt)
	if err != nil {
		return nil, fmt.Errorf("parsing friction digest built_at %q: %w", builtAt, err)
	}
	d.BuiltAt = ts.UTC()
	d.SnapshotJSON, d.SummaryJSON, d.Markdown = []byte(snapshot), []byte(summary), []byte(md)
	if store.ReadOnly() {
		if err := store.sanitizeDigestForReadOnly(ctx, &d); err != nil {
			return nil, err
		}
	}
	return &d, nil
}

// sanitizeDigestForReadOnly strips pre-upgrade trashed or permanently deleted
// sessions from a stored digest in memory when SQLite was opened read-only and
// could not run startup reconciliation.
func (store *Friction) sanitizeDigestForReadOnly(ctx context.Context, d *FrictionDigest) error {
	raw := strings.TrimSpace(string(d.SnapshotJSON))
	if raw == "" || raw == "{}" {
		return nil
	}
	snap, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
	if err != nil {
		return fmt.Errorf("decoding friction snapshot for %s: %w", d.Date, err)
	}
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT ds.subject_id,
		       (s.id IS NOT NULL AND s.deleted_at IS NULL) AS live,
		       COALESCE(s.parent_session_id IS NOT NULL AND s.relationship_type = 'subagent', 0) AS is_subagent
		FROM friction_digest_sessions ds
		LEFT JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.date = ? AND ds.subject_kind = 'session'`, d.Date)
	if err != nil {
		return fmt.Errorf("checking live friction digest members for %s: %w", d.Date, err)
	}
	defer rows.Close()
	liveMembers := map[string]bool{}
	subAgent := map[string]bool{}
	hasDirtyMember := false
	for rows.Next() {
		var (
			id            string
			live, isSubAg bool
		)
		if err := rows.Scan(&id, &live, &isSubAg); err != nil {
			return err
		}
		if live {
			liveMembers[id] = true
			subAgent[id] = isSubAg
		} else {
			hasDirtyMember = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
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
	extraLive, err := store.liveSessionIDsReadOnly(ctx, slices.Sorted(maps.Keys(extraCheck)))
	if err != nil {
		return fmt.Errorf("checking live friction sessions for %s: %w", d.Date, err)
	}
	digestSigs := map[string]map[friction.FindingSignature]int{}
	friction.AccumulateDigestSignalSignatures(digestSigs, snap, func(id string) bool {
		return liveMembers[id] || extraLive[id]
	})
	var staleAllowed map[string]map[friction.FindingSignature]int
	if len(digestSigs) > 0 {
		currentSigs, err := db.LoadSQLiteFindingSignatures(ctx, store.Reader(), slices.Sorted(maps.Keys(digestSigs)), store.ArchiveContent())
		if err != nil {
			return fmt.Errorf("checking friction digest signal freshness for %s: %w", d.Date, err)
		}
		if staleIDs := friction.StaleSignalSessionIDs(digestSigs, currentSigs); len(staleIDs) > 0 {
			staleAllowed = make(map[string]map[friction.FindingSignature]int, len(staleIDs))
			for _, staleID := range staleIDs {
				staleAllowed[staleID] = currentSigs[staleID]
			}
		}
	}
	rebuilt, dirty := friction.SanitizeSnapshotForReadOnly(
		snap, liveMembers, hasDirtyMember,
		func(id string) bool { return liveMembers[id] || extraLive[id] },
		func(id string) bool { return subAgent[id] },
		staleAllowed,
	)
	if !dirty {
		return nil
	}
	snapJSON, err := friction.EncodeStoredSnapshot(rebuilt)
	if err != nil {
		return err
	}
	md := friction.RenderMarkdown(rebuilt.DigestSnapshot)
	summary := friction.RenderSummaryJSON(rebuilt.DigestSnapshot)
	sum := sha256.Sum256(md)
	d.SessionsScanned = rebuilt.SessionsScanned
	d.SnapshotJSON = snapJSON
	d.SummaryJSON = summary
	d.Markdown = md
	d.MarkdownSHA256 = hex.EncodeToString(sum[:])
	return nil
}

func (store *Friction) liveSessionIDsReadOnly(ctx context.Context, ids []string) (map[string]bool, error) {
	live := make(map[string]bool, len(ids))
	for chunk := range slices.Chunk(ids, db.MaxSQLVars) {
		if err := func() error {
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			rows, err := store.Reader().QueryContext(ctx,
				`SELECT id FROM sessions WHERE deleted_at IS NULL AND id IN (`+ph+`)`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				live[id] = true
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	return live, nil
}

// LatestFrictionDigestDate returns the newest digest date, or "".
func (store *Friction) LatestFrictionDigestDate(ctx context.Context) (string, error) {
	var date string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(date), '') FROM friction_digests`,
	).Scan(&date); err != nil {
		return "", fmt.Errorf("reading latest friction digest date: %w", err)
	}
	return date, nil
}

// EarliestSessionDate returns the local date of the earliest session
// activity (nonempty ended_at, else started_at). Unparseable times are ignored.
func (store *Friction) EarliestSessionDate(ctx context.Context, loc *time.Location) (string, error) {
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT COALESCE(NULLIF(ended_at, ''), NULLIF(started_at, ''))
		FROM sessions
		WHERE deleted_at IS NULL`)
	if err != nil {
		return "", fmt.Errorf("reading earliest session date: %w", err)
	}
	defer rows.Close()
	// Parse before comparing: source offsets defeat text ordering, and SQLite's
	// date functions accept some dates that the archive's RFC3339 parser rejects.
	var earliest time.Time
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return "", fmt.Errorf("reading session activity: %w", err)
		}
		if !raw.Valid {
			continue
		}
		ts, err := db.ParseTimestamp(raw.String)
		if err == nil && (earliest.IsZero() || ts.Before(earliest)) {
			earliest = ts
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("reading session activity: %w", err)
	}
	if earliest.IsZero() {
		return "", nil
	}
	return earliest.In(loc).Format("2006-01-02"), nil
}

// UpdateFrictionDigestRender replaces the rendered forms of a digest and
// bumps its revision (spec §8.6). revision is the new revision.
func (store *Friction) UpdateFrictionDigestRender(
	ctx context.Context, date string, markdown, summaryJSON []byte, revision int,
) error {
	if err := store.RequireDerivedTextStorage("friction digests"); err != nil {
		return err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	res, err := store.Writer().Exec(ctx, `
		UPDATE friction_digests
		SET markdown = ?, summary_json = ?, markdown_sha256 = ?, revision = ?
		WHERE date = ? AND revision = ?`,
		string(markdown), string(summaryJSON), frictionMarkdownSHA(markdown),
		revision, date, revision-1)
	if err != nil {
		return fmt.Errorf("re-rendering friction digest %s: %w", date, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("re-rendering friction digest %s: %w", date, err)
	} else if n == 0 {
		return ErrFrictionDigestConflict
	}
	return nil
}

// CopyFrictionStateFrom carries friction review state (digests, membership,
// recurrence, Kata issue links and filing state) across a full resync, like CopyInsightsFrom. Tables absent
// from an older source archive are skipped.
func (store *Friction) CopyFrictionStateFrom(ctx context.Context, sourcePath string) error {
	if err := store.RequireDerivedTextStorage("friction review state"); err != nil {
		return err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS old_db", sourcePath); err != nil {
		return fmt.Errorf("attaching source db: %w", err)
	}
	defer func() { _, _ = db.ExecWithoutCancel(ctx, conn, "DETACH DATABASE old_db") }()

	copies := []struct{ table, columns string }{
		{"diagnostic_events", "id, source, message, occurred_at, accepted_at"},
		{"friction_digests", "date, timezone, rules_version, built_at, revision, sessions_scanned, snapshot_json, summary_json, markdown, markdown_sha256, run_id"},
		{"friction_digest_sessions", "subject_id, date, subject_kind"},
		{"friction_digest_skipped_sessions", "subject_id, date"},
		{"friction_patterns", "fingerprint, kind, title, first_seen_date, last_seen_date, occurrence_count, session_count, last_subject_id, last_ordinal"},
		{"friction_issue_links", "fingerprint, kata_instance_uid, kata_project_uid, issue_uid, qualified_id, web_url, source, linked_at"},
		{"friction_filing_state", "fingerprint, state, attempts, first_failed_at, next_attempt_at, last_error, updated_at"},
	}
	copiedDigests := false
	copiedSkipped := false
	for _, c := range copies {
		var present int
		if err := conn.QueryRowContext(ctx,
			`SELECT count(*) FROM old_db.sqlite_master WHERE type = 'table' AND name = ?`,
			c.table).Scan(&present); err != nil {
			return fmt.Errorf("probing source %s: %w", c.table, err)
		}
		if present == 0 {
			continue
		}
		if _, err := conn.ExecContext(ctx,
			"INSERT OR IGNORE INTO "+c.table+" ("+c.columns+") SELECT "+c.columns+" FROM old_db."+c.table,
		); err != nil {
			return fmt.Errorf("copying %s: %w", c.table, err)
		}
		switch c.table {
		case "friction_digests":
			copiedDigests = true
		case "friction_digest_skipped_sessions":
			copiedSkipped = true
		}
	}
	if copiedDigests && !copiedSkipped {
		if err := db.BackfillFrictionDigestSkippedOnConn(ctx, conn); err != nil {
			return err
		}
	}
	if err := copyUnchangedFrictionFindingsOnConn(ctx, conn); err != nil {
		return err
	}
	return nil
}

// copyUnchangedFrictionFindingsOnConn preserves friction_findings and session
// friction summary columns across a full resync for sessions whose transcript
// did not change (matching transcript_revision established by
// CopySessionMetadataFrom). Sessions whose transcript changed on disk keep an
// empty rules version and zero findings so post-copy reconciliation scrubs any
// stale digest signals from the previous transcript.
func copyUnchangedFrictionFindingsOnConn(ctx context.Context, conn *sql.Conn) error {
	var hasFindings int
	if err := conn.QueryRowContext(ctx,
		`SELECT count(*) FROM old_db.sqlite_master WHERE type = 'table' AND name = 'friction_findings'`,
	).Scan(&hasFindings); err != nil {
		return fmt.Errorf("probing source friction_findings: %w", err)
	}
	if hasFindings == 0 {
		return nil
	}
	hasCol := func(table, col string) (bool, error) {
		var n int
		err := conn.QueryRowContext(ctx,
			`SELECT count(*) FROM old_db.pragma_table_info(?) WHERE name = ?`,
			table, col,
		).Scan(&n)
		return n > 0, err
	}
	for _, col := range []string{"transcript_revision", "friction_count", "friction_rules_version", "friction_hash"} {
		ok, err := hasCol("sessions", col)
		if err != nil {
			return fmt.Errorf("probing source sessions.%s: %w", col, err)
		}
		if !ok {
			return nil
		}
	}
	hasErrGroupKey, err := hasCol("friction_findings", "error_group_key")
	if err != nil {
		return fmt.Errorf("probing source friction_findings.error_group_key: %w", err)
	}
	errGroupExpr := "NULL"
	if hasErrGroupKey {
		errGroupExpr = "f.error_group_key"
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning friction findings copy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO main.friction_findings (
			session_id, kind, detector, message_ordinal, call_index,
			tool_name, label, text, evidence, title, fingerprint,
			error_group_key, occurred_at, seq, rules_version, created_at
		)
		SELECT f.session_id, f.kind, f.detector, f.message_ordinal, f.call_index,
			f.tool_name, f.label, f.text, f.evidence, f.title, f.fingerprint,
			`+errGroupExpr+`, f.occurred_at, f.seq, f.rules_version, f.created_at
		FROM old_db.friction_findings f
		JOIN old_db.sessions old_s ON old_s.id = f.session_id
		JOIN main.sessions cur_s ON cur_s.id = f.session_id
		WHERE cur_s.deleted_at IS NULL
		  AND old_s.deleted_at IS NULL
		  AND cur_s.friction_rules_version = ''
		  AND cur_s.transcript_revision = old_s.transcript_revision
		  AND cur_s.parent_session_id IS old_s.parent_session_id
		  AND cur_s.relationship_type = old_s.relationship_type
		  AND cur_s.agent = old_s.agent
		  AND cur_s.context_pressure_max IS old_s.context_pressure_max
		  AND NOT EXISTS (
			SELECT 1 FROM main.friction_findings existing
			WHERE existing.session_id = f.session_id
		  )`); err != nil {
		return fmt.Errorf("copying unchanged friction_findings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE main.sessions
		SET friction_count = (
				SELECT count(*) FROM main.friction_findings f
				WHERE f.session_id = main.sessions.id
			)
		WHERE main.sessions.deleted_at IS NULL
		  AND main.sessions.friction_rules_version = ''
		  AND main.sessions.friction_count = 0
		  AND EXISTS (
			SELECT 1 FROM main.friction_findings f
			WHERE f.session_id = main.sessions.id
		  )`); err != nil {
		return fmt.Errorf("updating copied unbackfilled friction counts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE main.sessions
		SET friction_count = (
				SELECT old_s.friction_count FROM old_db.sessions old_s
				WHERE old_s.id = main.sessions.id
			),
			friction_rules_version = (
				SELECT old_s.friction_rules_version FROM old_db.sessions old_s
				WHERE old_s.id = main.sessions.id
			),
			friction_hash = (
				SELECT old_s.friction_hash FROM old_db.sessions old_s
				WHERE old_s.id = main.sessions.id
			)
		WHERE main.sessions.deleted_at IS NULL
		  AND main.sessions.friction_rules_version = ''
		  AND EXISTS (
			SELECT 1 FROM old_db.sessions old_s
			WHERE old_s.id = main.sessions.id
			  AND old_s.deleted_at IS NULL
			  AND old_s.friction_rules_version <> ''
			  AND old_s.transcript_revision = main.sessions.transcript_revision
			  AND old_s.parent_session_id IS main.sessions.parent_session_id
			  AND old_s.relationship_type = main.sessions.relationship_type
			  AND old_s.agent = main.sessions.agent
			  AND old_s.context_pressure_max IS main.sessions.context_pressure_max
		  )`); err != nil {
		return fmt.Errorf("copying unchanged session friction metadata: %w", err)
	}
	return tx.Commit()
}

// FrictionDigestDates lists stored dates without loading their snapshots.
func (store *Friction) FrictionDigestDates(ctx context.Context, first, last string) ([]string, error) {
	rows, err := store.Reader().QueryContext(ctx, `SELECT date FROM friction_digests WHERE date >= ? AND date <= ? ORDER BY date`, first, last)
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

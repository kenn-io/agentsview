package db

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/timeutil"
)

// FrictionFinding is one persisted friction detection. Rows
// are derived from the session's stored messages and replaced per
// session; natural coordinates let them survive the resync orphan copy.
type FrictionFinding struct {
	SessionID      string
	Kind           string
	Detector       string
	MessageOrdinal *int
	CallIndex      *int
	ToolName       string
	Label          string
	Text           string
	Evidence       string
	Title          string
	Fingerprint    string
	ErrorGroupKey  *string
	OccurredAt     *time.Time
	Seq            int
	RulesVersion   string
	// Retry is resolved on the findings read path from archived tool results.
	Retry *FrictionRetry
}

// CanonicalTitle returns the canonical Signal.Title() built from f's current
// fields without masking.
func (f FrictionFinding) CanonicalTitle() string {
	return (friction.Signal{
		Kind:      friction.Kind(f.Kind),
		SubjectID: f.SessionID,
		ToolName:  f.ToolName,
		Label:     f.Label,
		Text:      f.Text,
	}).Title()
}

// MaskedCanonicalTitle builds the canonical Signal.Title() after masking the
// finding's full text and label, so a secret straddling the 80-rune title cut
// or a multiline private key is masked before truncation.
func (f FrictionFinding) MaskedCanonicalTitle() string {
	sig := friction.Signal{
		Kind:      friction.Kind(f.Kind),
		SubjectID: f.SessionID,
		ToolName:  f.ToolName,
		Label:     secrets.Redact(f.Label),
		Text:      friction.RedactText(friction.Kind(f.Kind), f.Text),
	}
	return friction.RedactTitle(sig.Title())
}

// Masked returns the finding with detected secrets in its text masked, for
// display. The stored text stays as it is, because fingerprints come from it.
// Masking runs before reconstructing a canonical title so a secret cut short
// at the 80-rune title limit or a multiline private key is masked first.
func (f FrictionFinding) Masked() FrictionFinding {
	canonicalTitle := f.Title == f.CanonicalTitle()
	f.Text = friction.RedactText(friction.Kind(f.Kind), f.Text)
	f.Evidence = friction.RedactText(friction.Kind(f.Kind), f.Evidence)
	f.Label = secrets.Redact(f.Label)
	if canonicalTitle {
		f.Title = f.MaskedCanonicalTitle()
	} else {
		f.Title = friction.RedactTitle(f.Title)
	}
	return f
}

// ToDigestSignal converts a stored finding into a masked digest signal while
// preserving its original unmasked fingerprint when masking changes the title.
func (f FrictionFinding) ToDigestSignal(dims friction.Dims, subjectKind string) friction.Signal {
	mf := f.Masked()
	kind := friction.Kind(f.Kind)
	sig := friction.Signal{
		Kind:        kind,
		SubjectID:   f.SessionID,
		SubjectKind: subjectKind,
		Dims:        dims,
		Detector:    f.Detector,
		Text:        mf.Text,
		ToolName:    f.ToolName,
		Label:       mf.Label,
		Evidence:    mf.Evidence,
		Truncated: (friction.TextTruncated(kind, f.Text) && !friction.TextTruncated(kind, mf.Text)) ||
			(friction.TextTruncated(kind, f.Evidence) && !friction.TextTruncated(kind, mf.Evidence)),
		Ordinal:   f.MessageOrdinal,
		CallIndex: f.CallIndex,
		Seq:       f.Seq,
	}
	fp := f.Fingerprint
	if fp == "" {
		fp = (friction.Signal{
			Kind:        kind,
			SubjectID:   f.SessionID,
			SubjectKind: subjectKind,
			ToolName:    f.ToolName,
			Label:       f.Label,
			Text:        f.Text,
		}).Fingerprint()
	}
	if fp != "" && fp != sig.Fingerprint() {
		sig.StoredFingerprint = fp
	}
	if f.OccurredAt != nil {
		sig.OccurredAt = *f.OccurredAt
	}
	return sig
}

// FrictionRetry is the first later, explicitly successful same-input call
// in the finding's session.
type FrictionRetry struct {
	MessageOrdinal int `json:"message_ordinal"`
	CallIndex      int `json:"call_index"`
}

// SessionFrictionUpdate is a session's complete friction output. It rides
// on SessionSignalUpdate so every signal write path persists it in the
// same transaction. A nil *SessionFrictionUpdate leaves stored friction
// untouched.
type SessionFrictionUpdate struct {
	Findings     []FrictionFinding
	RulesVersion string
	Hash         string
}

// FrictionHash is the canonical change fingerprint stored in
// sessions.friction_hash and folded into the PG push fingerprint.
// Findings must be in seq order. The field order is part of the storage
// contract, so changing it re-pushes every session.
func FrictionHash(
	findings []FrictionFinding, rulesVersion string,
) string {
	h := sha256.New()
	buf := make([]byte, 0, 256)
	write := func(f string) {
		buf = strconv.AppendInt(buf[:0], int64(len(f)), 10)
		buf = append(buf, ':')
		buf = append(buf, f...)
		h.Write(buf)
	}
	write("friction-hash-v1")
	write(rulesVersion)
	write(strconv.Itoa(len(findings)))
	for _, f := range findings {
		write(f.Kind)
		write(f.Detector)
		write(optFrictionInt(f.MessageOrdinal))
		write(optFrictionInt(f.CallIndex))
		write(f.ToolName)
		write(f.Label)
		write(f.Text)
		write(f.Evidence)
		write(f.Title)
		write(f.Fingerprint)
		write(formatFrictionTime(f.OccurredAt))
		write(strconv.Itoa(f.Seq))
	}
	// Keep legacy fingerprints for rows without a group key. The numbered
	// extension distinguishes a missing key from one on a neighboring finding.
	for i, f := range findings {
		if f.ErrorGroupKey != nil {
			write("error-group")
			write(strconv.Itoa(i))
			write(*f.ErrorGroupKey)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func optFrictionInt(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

// formatFrictionTime is the single text form used for occurred_at in
// SQLite and in FrictionHash, so a recompute from stored rows matches.
func formatFrictionTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func frictionTimeArg(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatFrictionTime(t)
}

// ReplaceSessionFrictionTx deletes a session's findings, inserts
// the new set, and stamps the sessions summary columns. Caller owns the
// lock and transaction lifecycle.
func ReplaceSessionFrictionTx(
	tx transactionQueries, sessionID string, u SessionFrictionUpdate,
) error {
	changed, err := replaceSessionFrictionRowsTx(tx, sessionID, u)
	if err != nil || !changed {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE sessions
		SET friction_count = ?,
		    friction_rules_version = ?,
		    friction_hash = ?,
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`,
		len(u.Findings), u.RulesVersion, u.Hash, sessionID,
	); err != nil {
		return fmt.Errorf("updating session friction columns %s: %w", sessionID, err)
	}
	return nil
}

// replaceSessionFrictionRowsTx replaces a session's finding rows and reports
// whether they changed; the caller stamps the sessions summary columns.
func replaceSessionFrictionRowsTx(
	tx transactionQueries, sessionID string, u SessionFrictionUpdate,
) (bool, error) {
	var storedCount int
	var storedVersion, storedHash string
	if err := tx.QueryRow(`
		SELECT friction_count, friction_rules_version, friction_hash
		FROM sessions WHERE id = ?`, sessionID,
	).Scan(&storedCount, &storedVersion, &storedHash); err != nil {
		return false, fmt.Errorf("checking session friction %s: %w", sessionID, err)
	}
	if storedCount == len(u.Findings) && storedVersion == u.RulesVersion && storedHash == u.Hash {
		return false, nil
	}
	// A session that stored no findings has no rows to delete, which saves
	// a statement per session on bulk imports.
	if storedCount > 0 {
		if _, err := tx.Exec(
			"DELETE FROM friction_findings WHERE session_id = ?", sessionID,
		); err != nil {
			return false, fmt.Errorf("deleting friction findings for %s: %w", sessionID, err)
		}
	}
	// Keep each statement below SQLite's historical 999-variable limit.
	const columns, rowsPerStmt = 15, 999 / 15
	sessionArg, rulesArg := any(sessionID), any(u.RulesVersion)
	for start := 0; start < len(u.Findings); start += rowsPerStmt {
		batch := u.Findings[start:min(start+rowsPerStmt, len(u.Findings))]
		args := make([]any, 0, len(batch)*columns)
		for i := range batch {
			f := &batch[i]
			args = append(args,
				sessionArg, f.Kind, f.Detector, f.MessageOrdinal, f.CallIndex,
				f.ToolName, f.Label, f.Text, f.Evidence, f.Title, f.Fingerprint,
				frictionTimeArg(f.OccurredAt), f.Seq, rulesArg, f.ErrorGroupKey,
			)
		}
		if _, err := tx.Exec(`
			INSERT INTO friction_findings (
				session_id, kind, detector, message_ordinal, call_index,
				tool_name, label, text, evidence, title, fingerprint,
				occurred_at, seq, rules_version, error_group_key
			) VALUES `+MultiRowPlaceholders(len(batch), columns), args...,
		); err != nil {
			return false, fmt.Errorf("inserting friction finding for %s: %w", sessionID, err)
		}
	}
	return true, nil
}

// SettledFriction is the terminal friction state for a usage-only archive,
// which stores no reviewable text: no rows, current version, so backfill
// does not revisit it.
func SettledFriction() SessionFrictionUpdate {
	return SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion,
		Hash:         FrictionHash(nil, friction.RulesVersion),
	}
}

// Both retention sweeps and replacement imports can strip a tool result.
// Remove cached copies of the output. An error with empty text records
// only the retained failure status and stays valid after stripping.
func removeStrippedToolErrorsTx(tx transactionQueries, sessionID string) error {
	res, err := tx.Exec(`DELETE FROM friction_findings AS f
		WHERE f.session_id = ? AND f.kind = ? AND f.text <> '' AND EXISTS (
			SELECT 1 FROM messages m JOIN tool_calls tc ON tc.message_id = m.id
			WHERE m.session_id = f.session_id AND m.ordinal = f.message_ordinal
			  AND tc.payload_stripped = 1
		)`, sessionID, friction.KindError)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		if _, err := tx.Exec(`UPDATE sessions SET friction_hash = '',
			friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = ?1)
			WHERE id = ?1`, sessionID); err != nil {
			return err
		}
	}
	var (
		ctx   context.Context
		rawTx *sql.Tx
	)
	switch t := tx.(type) {
	case ContextTransaction:
		ctx, rawTx = t.Ctx, t.Tx
	case *sql.Tx:
		rawTx = t
	}
	if rawTx == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if n > 0 {
		surviving, err := loadSessionFrictionFindingsTx(ctx, rawTx, sessionID)
		if err != nil {
			return err
		}
		return ReconcileStaleDigestSignalsForSessionTx(ctx, rawTx, sessionID, surviving)
	}
	// When retention strips tool payloads on an unbackfilled session whose
	// friction_findings table is empty (e.g. after full resync + restore),
	// saved digests can still carry the expired error text even though zero
	// friction_findings rows were deleted.
	var hasStripped bool
	if err := rawTx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tool_calls
			WHERE session_id = ? AND payload_stripped = 1
		)`, sessionID).Scan(&hasStripped); err != nil {
		return err
	}
	if !hasStripped {
		return nil
	}
	return reconcileUnbackfilledDigestSignalsForSessionTx(ctx, rawTx, sessionID, config.ArchiveContentFull)
}

// clearSessionFrictionTx drops a session's friction and marks it for
// recompute with an empty rules version after copied content is projected.
func clearSessionFrictionTx(tx transactionQueries, sessionID string) error {
	return ReplaceSessionFrictionTx(tx, sessionID, SessionFrictionUpdate{})
}

// clearSessionFrictionAndReconcileTx clears a session's stored friction
// findings and reconciles any saved digests, patterns, and cached summaries
// against the session's current transcript so removed findings are scrubbed
// immediately while unchanged historical findings survive.
func (db *DB) clearSessionFrictionAndReconcileTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if err := clearSessionFrictionTx(ContextTransaction{Ctx: ctx, Tx: tx}, sessionID); err != nil {
		return err
	}
	return reconcileUnbackfilledDigestSignalsForSessionTx(ctx, tx, sessionID, db.ArchiveContent())
}

// pruneSessionFrictionAndReconcileTx re-verifies stored friction findings
// against the session's current messages after a partial transcript rewrite or
// suffix truncation. Only findings no longer backed by the current transcript
// are deleted, so sibling findings on the same ordinal survive while findings
// whose cross-message window was invalidated (such as corrections anchored
// before a truncated suffix) are removed immediately.
func (db *DB) pruneSessionFrictionAndReconcileTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	mutatedOrdinals []int,
	replaceFrom *int,
	forceReconcile bool,
) error {
	if replaceFrom != nil && *replaceFrom <= 0 {
		return db.clearSessionFrictionAndReconcileTx(ctx, tx, sessionID)
	}
	if len(mutatedOrdinals) == 0 && replaceFrom == nil {
		if !forceReconcile {
			return nil
		}
		surviving, err := loadSessionFrictionFindingsTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if len(surviving) == 0 {
			return reconcileUnbackfilledDigestSignalsForSessionTx(ctx, tx, sessionID, db.ArchiveContent())
		}
		return ReconcileStaleDigestSignalsForSessionTx(ctx, tx, sessionID, surviving)
	}

	type existingFinding struct {
		id      int64
		finding FrictionFinding
		sig     friction.FindingSignature
	}
	var existing []existingFinding
	if err := func() error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, kind, detector, message_ordinal, call_index, tool_name, label, text, evidence
			FROM friction_findings
			WHERE session_id = ?
			ORDER BY seq, id`, sessionID)
		if err != nil {
			return fmt.Errorf("loading existing friction findings for %s: %w", sessionID, err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				row      existingFinding
				ord, cal sql.NullInt64
			)
			if err := rows.Scan(
				&row.id, &row.finding.Kind, &row.finding.Detector, &ord, &cal,
				&row.finding.ToolName, &row.finding.Label, &row.finding.Text, &row.finding.Evidence,
			); err != nil {
				return err
			}
			ordVal := -1
			if ord.Valid {
				v := int(ord.Int64)
				row.finding.MessageOrdinal = &v
				ordVal = v
			}
			callVal := -1
			if cal.Valid {
				v := int(cal.Int64)
				row.finding.CallIndex = &v
				callVal = v
			}
			row.sig = friction.NormalizeFindingSignature(friction.FindingSignature{
				Kind:           row.finding.Kind,
				Detector:       row.finding.Detector,
				MessageOrdinal: ordVal,
				CallIndex:      callVal,
				ToolName:       row.finding.ToolName,
				Label:          row.finding.Label,
				Text:           row.finding.Text,
				Evidence:       row.finding.Evidence,
			})
			existing = append(existing, row)
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	if len(existing) == 0 {
		return reconcileUnbackfilledDigestSignalsForSessionTx(ctx, tx, sessionID, db.ArchiveContent())
	}

	ok, err := frictionVerifyBudgetSQLite(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if !ok {
		return db.clearSessionFrictionAndReconcileTx(ctx, tx, sessionID)
	}

	var (
		sess     Session
		parent   sql.NullString
		pressure sql.NullFloat64
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT id, agent, machine, parent_session_id, relationship_type,
		       context_pressure_max, message_count
		FROM sessions
		WHERE id = ?`, sessionID,
	).Scan(&sess.ID, &sess.Agent, &sess.Machine, &parent, &sess.RelationshipType, &pressure, &sess.MessageCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.clearSessionFrictionAndReconcileTx(ctx, tx, sessionID)
		}
		return fmt.Errorf("loading session metadata for friction prune %s: %w", sessionID, err)
	}
	if parent.Valid {
		sess.ParentSessionID = &parent.String
	}
	if pressure.Valid {
		sess.ContextPressureMax = &pressure.Float64
	}
	msgs, err := AllMessagesWithQuerier(ctx, tx, sessionID, SelectTranscriptMessageCols)
	if err != nil {
		return err
	}
	derived := DeriveFindingSignaturesFromMessages(sess, msgs, db.ArchiveContent())
	rem := maps.Clone(derived)
	var (
		staleIDs  []int64
		surviving []FrictionFinding
	)
	for _, row := range existing {
		if rem[row.sig] > 0 {
			rem[row.sig]--
			surviving = append(surviving, row.finding)
		} else {
			staleIDs = append(staleIDs, row.id)
		}
	}
	if len(staleIDs) > 0 {
		for chunk := range slices.Chunk(staleIDs, MaxSQLVars) {
			args := make([]any, 0, len(chunk))
			for _, id := range chunk {
				args = append(args, id)
			}
			ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM friction_findings WHERE id IN (`+ph+`)`,
				args...,
			); err != nil {
				return fmt.Errorf("pruning invalidated friction findings for %s: %w", sessionID, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET friction_hash = '',
			    friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = ?1)
			WHERE id = ?1`, sessionID,
		); err != nil {
			return fmt.Errorf("updating pruned friction count for %s: %w", sessionID, err)
		}
	}
	if len(staleIDs) == 0 && !forceReconcile {
		return nil
	}
	return ReconcileStaleDigestSignalsForSessionTx(ctx, tx, sessionID, surviving)
}

func loadSessionFrictionFindingsTx(
	ctx context.Context, q MessageRowsQuerier, sessionID string,
) ([]FrictionFinding, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT kind, detector, message_ordinal, call_index, tool_name, label, text, evidence
		FROM friction_findings
		WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("loading surviving friction findings for %s: %w", sessionID, err)
	}
	defer rows.Close()
	var out []FrictionFinding
	for rows.Next() {
		var (
			f        FrictionFinding
			ord, cal sql.NullInt64
		)
		if err := rows.Scan(&f.Kind, &f.Detector, &ord, &cal, &f.ToolName, &f.Label, &f.Text, &f.Evidence); err != nil {
			return nil, err
		}
		if ord.Valid {
			v := int(ord.Int64)
			f.MessageOrdinal = &v
		}
		if cal.Valid {
			v := int(cal.Int64)
			f.CallIndex = &v
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// FrictionDayBounds returns the first instant of date and the following date.
// A skipped date has an empty interval; a repeated midnight uses its first occurrence.
func FrictionDayBounds(date string, loc *time.Location) (time.Time, time.Time, error) {
	start, end, err := timeutil.DateBounds(date, loc)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parsing friction date %q: %w", date, err)
	}
	return start, end, nil
}

const frictionDigestSkippedBackfillStatsKey = "friction_digest_skipped_backfill_v1"

// backfillFrictionDigestSkippedLocked populates friction_digest_skipped_sessions
// once from pre-upgrade friction_digests rows so Trash, Delete, and startup
// reconciliation never scan friction_digests.snapshot_json.
func backfillFrictionDigestSkippedLocked(ctx context.Context, w *WriteHandle) error {
	var done bool
	if err := w.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM stats WHERE key = ? AND value = 1)`,
		frictionDigestSkippedBackfillStatsKey,
	).Scan(&done); err != nil {
		return fmt.Errorf("checking friction skipped backfill state: %w", err)
	}
	if done {
		return nil
	}
	tx, err := w.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning friction skipped backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := backfillFrictionDigestSkippedTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO stats (key, value) VALUES (?, 1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		frictionDigestSkippedBackfillStatsKey,
	); err != nil {
		return fmt.Errorf("marking friction skipped backfill done: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing friction skipped backfill: %w", err)
	}
	return nil
}

// BackfillFrictionDigestSkippedOnConn backfills friction_digest_skipped_sessions
// from friction_digests on an already-locked SQLite connection (used when
// copying pre-upgrade friction review state).
func BackfillFrictionDigestSkippedOnConn(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning copied friction skipped backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := backfillFrictionDigestSkippedTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func backfillFrictionDigestSkippedTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT date, snapshot_json
		FROM friction_digests
		WHERE instr(snapshot_json, '"sessions_skipped"') > 0`)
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
			INSERT OR IGNORE INTO friction_digest_skipped_sessions (subject_id, date)
			VALUES (?, ?)`, p.subjectID, p.date,
		); err != nil {
			return fmt.Errorf("backfilling skipped friction session %s on %s: %w", p.subjectID, p.date, err)
		}
	}
	return nil
}

func orphanAndTrashedFrictionSessionIDs(ctx context.Context, q MessageRowsQuerier) (orphans, trashed []string, err error) {
	rows, err := q.QueryContext(ctx, `
		SELECT subject_id, MAX(is_orphan) AS is_orphan FROM (
			SELECT ds.subject_id AS subject_id,
			       CASE WHEN s.id IS NULL THEN 1 ELSE 0 END AS is_orphan
			FROM friction_digest_sessions ds
			LEFT JOIN sessions s ON s.id = ds.subject_id
			WHERE ds.subject_kind = 'session'
			  AND (s.id IS NULL OR s.deleted_at IS NOT NULL)
			UNION ALL
			SELECT p.last_subject_id AS subject_id,
			       CASE WHEN s.id IS NULL THEN 1 ELSE 0 END AS is_orphan
			FROM friction_patterns p
			LEFT JOIN sessions s ON s.id = p.last_subject_id
			WHERE (s.id IS NULL OR s.deleted_at IS NOT NULL)
			  AND NOT EXISTS (
				SELECT 1 FROM friction_digest_sessions ds
				WHERE ds.subject_id = p.last_subject_id
				  AND ds.subject_kind = 'diagnostic'
			  )
			UNION ALL
			SELECT sk.subject_id AS subject_id,
			       CASE WHEN s.id IS NULL THEN 1 ELSE 0 END AS is_orphan
			FROM friction_digest_skipped_sessions sk
			LEFT JOIN sessions s ON s.id = sk.subject_id
			WHERE s.id IS NULL OR s.deleted_at IS NOT NULL
		)
		GROUP BY subject_id
		ORDER BY subject_id`)
	if err != nil {
		return nil, nil, fmt.Errorf("finding orphan and trashed friction sessions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id       string
			isOrphan int
		)
		if err := rows.Scan(&id, &isOrphan); err != nil {
			return nil, nil, fmt.Errorf("scanning orphan/trashed friction session: %w", err)
		}
		if isOrphan != 0 {
			orphans = append(orphans, id)
		} else {
			trashed = append(trashed, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("finding orphan and trashed friction sessions: %w", err)
	}
	return orphans, trashed, nil
}

func staleFrictionReviewInsightIDs(ctx context.Context, q MessageRowsQuerier) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT i.id, COALESCE(i.provenance_json, ''), d.revision
		FROM insights i
		LEFT JOIN friction_digests d ON d.date = i.date_from
		WHERE i.type = 'llm_canned' AND i.kind = 'friction_review'
		  AND i.date_from <> '' AND i.date_from = i.date_to`)
	if err != nil {
		return nil, fmt.Errorf("finding stale friction review insights: %w", err)
	}
	defer rows.Close()
	var staleIDs []int64
	for rows.Next() {
		var (
			id   int64
			prov string
			dRev sql.NullInt64
		)
		if err := rows.Scan(&id, &prov, &dRev); err != nil {
			return nil, fmt.Errorf("scanning stale friction review insight: %w", err)
		}
		if !dRev.Valid {
			staleIDs = append(staleIDs, id)
			continue
		}
		if rev, ok := friction.DigestRevisionFromProvenance(prov); !ok || rev != int(dRev.Int64) {
			staleIDs = append(staleIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finding stale friction review insights: %w", err)
	}
	return staleIDs, nil
}

// ReconcileOrphanAndTrashedFrictionSessions scrubs permanently deleted sessions
// (no row in sessions), trashed sessions, live sessions whose saved digest
// signals no longer match current friction_findings, and stale-revision
// friction_review summaries from saved friction digests, patterns, and
// insights.
func (db *DB) ReconcileOrphanAndTrashedFrictionSessions(ctx context.Context) error {
	return db.reconcileOrphanAndTrashedFrictionSessions(ctx)
}

// reconcileOrphanAndTrashedFrictionSessions scrubs pre-upgrade permanently
// deleted sessions (no row in sessions), pre-upgrade trashed sessions, live
// sessions whose saved digest signals no longer match current friction_findings,
// and stale-revision friction_review summaries from saved friction digests,
// patterns, and insights. Already-scrubbed archives produce no writes on later
// starts.
func (db *DB) reconcileOrphanAndTrashedFrictionSessions(ctx context.Context) error {
	if db.ReadOnly() {
		return nil
	}
	orphans, trashed, err := orphanAndTrashedFrictionSessionIDs(ctx, db.Reader())
	if err != nil {
		return err
	}
	exclude := make(map[string]bool, len(orphans)+len(trashed))
	for _, id := range orphans {
		exclude[id] = true
	}
	for _, id := range trashed {
		exclude[id] = true
	}
	archiveContent := db.ArchiveContent()
	staleFindingIDs, staleFindingSessions, err := StaleUnverifiedSQLiteFindings(ctx, db.Reader(), archiveContent, "")
	if err != nil {
		return err
	}
	staleSignals, err := StaleSQLiteDigestSignalSignatures(ctx, db.Reader(), exclude, archiveContent)
	if err != nil {
		return err
	}
	staleInsightIDs, err := staleFrictionReviewInsightIDs(ctx, db.Reader())
	if err != nil {
		return err
	}
	if len(orphans) == 0 && len(trashed) == 0 && len(staleFindingIDs) == 0 && len(staleSignals) == 0 && len(staleInsightIDs) == 0 {
		toDelete, toUpsert, _, err := driftedSQLiteFrictionPatterns(ctx, db.Reader())
		if err != nil {
			return err
		}
		if len(toDelete) == 0 && len(toUpsert) == 0 {
			return nil
		}
	}
	_ = staleFindingSessions
	return db.Update(ctx, func(tx *sql.Tx) error {
		// Revalidate all reconciliation targets inside the write transaction so
		// a concurrent digest rebuild completed after the pre-lock scan is
		// never erased.
		txOrphans, txTrashed, err := orphanAndTrashedFrictionSessionIDs(ctx, tx)
		if err != nil {
			return err
		}
		txExclude := make(map[string]bool, len(txOrphans)+len(txTrashed))
		for _, id := range txOrphans {
			txExclude[id] = true
		}
		for _, id := range txTrashed {
			txExclude[id] = true
		}
		txStaleFindingIDs, txStaleFindingSessions, err := StaleUnverifiedSQLiteFindings(ctx, tx, archiveContent, "")
		if err != nil {
			return err
		}
		for chunk := range slices.Chunk(txStaleFindingIDs, MaxSQLVars) {
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM friction_findings WHERE id IN (`+ph+`)`, args...,
			); err != nil {
				return fmt.Errorf("deleting stale unverified friction findings: %w", err)
			}
		}
		for _, sid := range txStaleFindingSessions {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET friction_hash = '',
				    friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = ?1)
				WHERE id = ?1`, sid,
			); err != nil {
				return fmt.Errorf("updating stale unverified friction count for %s: %w", sid, err)
			}
		}
		txStaleSignals, err := StaleSQLiteDigestSignalSignatures(ctx, tx, txExclude, archiveContent)
		if err != nil {
			return err
		}
		txStaleInsightIDs, err := staleFrictionReviewInsightIDs(ctx, tx)
		if err != nil {
			return err
		}
		if len(txOrphans) > 0 {
			if err := reconcileFrictionForSessionsTx(ctx, tx, txOrphans, true); err != nil {
				return err
			}
		}
		if len(txTrashed) > 0 {
			if err := reconcileFrictionForSessionsTx(ctx, tx, txTrashed, false); err != nil {
				return err
			}
		}
		if len(txStaleSignals) > 0 {
			if err := reconcileStaleDigestSignalsTx(ctx, tx, txStaleSignals); err != nil {
				return err
			}
		}
		for chunk := range slices.Chunk(txStaleInsightIDs, MaxSQLVars) {
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM insights WHERE id IN (`+ph+`)`, args...,
			); err != nil {
				return fmt.Errorf("deleting stale startup friction review insights: %w", err)
			}
		}
		toDelete, toUpsert, snapshots, err := driftedSQLiteFrictionPatterns(ctx, tx)
		if err != nil {
			return err
		}
		if len(toDelete) > 0 || len(toUpsert) > 0 {
			store := &sqliteFrictionReconcileStore{tx: tx}
			repairedFPs := make(map[string]bool, len(toDelete)+len(toUpsert))
			for _, fp := range toDelete {
				if err := store.DeleteEmptyPattern(ctx, fp); err != nil {
					return err
				}
				repairedFPs[fp] = true
			}
			for _, fp := range slices.Sorted(maps.Keys(toUpsert)) {
				if err := store.UpsertRecomputedPattern(ctx, fp, toUpsert[fp]); err != nil {
					return err
				}
				repairedFPs[fp] = true
			}
			if err := friction.PruneStaleCountedForFingerprints(ctx, store, snapshots, repairedFPs); err != nil {
				return err
			}
		}
		return nil
	})
}

func driftedSQLiteFrictionPatterns(
	ctx context.Context, q MessageRowsQuerier,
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
		WHERE date >= ? AND date <= ?`, minDate, maxDate)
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
		if err := QueryChunked(slices.Sorted(maps.Keys(refIDs)), func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			sRows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE deleted_at IS NULL AND id IN `+ph, args...)
			if err != nil {
				return fmt.Errorf("checking live sessions for friction drift check: %w", err)
			}
			defer sRows.Close()
			for sRows.Next() {
				var id string
				if err := sRows.Scan(&id); err != nil {
					return err
				}
				liveSessions[id] = true
			}
			return sRows.Err()
		}); err != nil {
			return nil, nil, nil, err
		}
	}
	toDelete, toUpsert := friction.FindDriftedPatterns(stored, snapshots, liveSessions)
	return toDelete, toUpsert, snapshots, nil
}

// StaleSQLiteDigestSignalSignatures returns live session IDs (not in exclude)
// whose signals recorded in saved friction_digests no longer match current
// friction_findings rows (or, when friction_rules_version is empty pending
// backfill, the session's current stored messages), mapped to each stale
// session's current verified finding signature multiset.
func StaleSQLiteDigestSignalSignatures(
	ctx context.Context, q MessageRowsQuerier, exclude map[string]bool,
	archiveContent config.ArchiveContent,
) (map[string]map[friction.FindingSignature]int, error) {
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
	liveSet := map[string]bool{}
	if err := QueryChunked(candidateIDs, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		sRows, err := q.QueryContext(ctx, `
			SELECT id FROM sessions
			WHERE deleted_at IS NULL AND id IN `+ph, args...)
		if err != nil {
			return err
		}
		defer sRows.Close()
		for sRows.Next() {
			var id string
			if err := sRows.Scan(&id); err != nil {
				return err
			}
			liveSet[id] = true
		}
		return sRows.Err()
	}); err != nil {
		return nil, fmt.Errorf("checking live sessions for stale signal check: %w", err)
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
	currentSigs, err := LoadSQLiteFindingSignatures(ctx, q, liveIDs, archiveContent)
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

const (
	defaultFrictionVerifyMaxRows  = 100_000
	defaultFrictionVerifyMaxBytes = 128 << 20
)

var frictionVerifyMaxRowsOverride atomic.Int64

// FrictionVerifyMaxRows returns the row budget for verifying unbackfilled
// sessions against stored messages.
func FrictionVerifyMaxRows() int {
	if n := frictionVerifyMaxRowsOverride.Load(); n > 0 {
		return int(n)
	}
	return defaultFrictionVerifyMaxRows
}

// SetFrictionVerifyMaxRowsForTest overrides the unbackfilled verification row
// budget for the duration of a test and returns a restore callback.
func SetFrictionVerifyMaxRowsForTest(n int) func() {
	prev := frictionVerifyMaxRowsOverride.Swap(int64(n))
	return func() { frictionVerifyMaxRowsOverride.Store(prev) }
}

// DeriveDigestSignalsFromMessages runs the deterministic friction detectors
// over a session's stored messages and returns masked digest signals with
// preserved unmasked fingerprints, matching what backfill would store.
func DeriveDigestSignalsFromMessages(
	s Session, msgs []Message, archiveContent config.ArchiveContent, dims friction.Dims,
) (out []friction.Signal) {
	if archiveContent.UsageOnly() {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			out = nil
		}
	}()
	raw := make([]friction.RawMessage, 0, len(msgs))
	var calls []friction.RawToolCall
	for _, m := range msgs {
		ts, _ := time.Parse(time.RFC3339Nano, m.Timestamp)
		raw = append(raw, friction.RawMessage{
			Ordinal:           m.Ordinal,
			Role:              m.Role,
			Content:           m.Content,
			ThinkingText:      m.ThinkingText,
			IsSystem:          m.IsSystem,
			IsCompactBoundary: m.IsCompactBoundary,
			SourceSubtype:     m.SourceSubtype,
			Timestamp:         ts,
			ContextTokens:     m.ContextTokens,
			HasContextTokens:  m.HasContextTokens,
		})
		if m.SourceSubtype == parser.SourceSubtypeWithdrawn {
			continue
		}
		for ci, tc := range m.ToolCalls {
			c := friction.RawToolCall{
				MessageOrdinal: m.Ordinal,
				CallIndex:      ResolvedToolCallIndex(ci, tc),
				ToolName:       tc.ToolName,
				ToolUseID:      tc.ToolUseID,
				Category:       tc.Category,
				InputJSON:      tc.InputJSON,
				FilePath:       tc.FilePath,
				ResultContent:  tc.ResultContent,
				Timestamp:      ts,
			}
			if last := OutcomeToolResultEvent(tc.ResultEvents); last != nil {
				c.LastEventContent = last.Content
				c.LastEventSource = last.Source
				c.EventStatus = last.Status
			}
			calls = append(calls, c)
		}
	}
	isSubAgent := s.ParentSessionID != nil && *s.ParentSessionID != "" &&
		s.RelationshipType == string(parser.RelSubagent)
	if dims.Agent == "" {
		dims.Agent = s.Agent
	}
	if dims.Machine == "" {
		dims.Machine = s.Machine
	}
	in := friction.BuildSessionInput(
		s.ID,
		dims,
		isSubAgent,
		raw, calls,
		friction.BuildOptions{
			RedactedToolRenderings: archiveContent == config.ArchiveContentTranscripts,
			PressureMax:            s.ContextPressureMax,
		},
	)
	sigs := friction.Review(in)
	if len(sigs) == 0 {
		return nil
	}
	out = make([]friction.Signal, 0, len(sigs))
	for _, sig := range sigs {
		fingerprint := sig.Fingerprint()
		if sig.Kind == friction.KindError {
			sig.Text = friction.TruncateWithMarker(
				secrets.Redact(sig.Text), friction.MaxErrorMessageLength,
			)
		} else if sig.Text != "" {
			sig.Text = secrets.Redact(sig.Text)
		}
		if sig.Label != "" {
			sig.Label = secrets.Redact(sig.Label)
		}
		if sig.Evidence != "" {
			sig.Evidence = friction.RedactText(sig.Kind, sig.Evidence)
		}
		title := friction.RedactTitle(sig.Title())
		f := FrictionFinding{
			SessionID:      s.ID,
			Kind:           string(sig.Kind),
			Detector:       sig.Detector,
			MessageOrdinal: sig.Ordinal,
			CallIndex:      sig.CallIndex,
			ToolName:       sig.ToolName,
			Label:          sig.Label,
			Text:           sig.Text,
			Evidence:       sig.Evidence,
			Title:          title,
			Fingerprint:    fingerprint,
			Seq:            sig.Seq,
		}
		if !sig.OccurredAt.IsZero() {
			ts := sig.OccurredAt.UTC()
			f.OccurredAt = &ts
		}
		out = append(out, f.ToDigestSignal(dims, friction.SubjectSession))
	}
	return out
}

// DeriveFindingSignaturesFromMessages runs the deterministic friction
// detectors over a session's stored messages and returns the normalized
// finding signature multiset matching ComputeSessionFriction.
func DeriveFindingSignaturesFromMessages(
	s Session, msgs []Message, archiveContent config.ArchiveContent,
) map[friction.FindingSignature]int {
	sigs := DeriveDigestSignalsFromMessages(
		s, msgs, archiveContent, friction.Dims{Agent: s.Agent, Machine: s.Machine},
	)
	if len(sigs) == 0 {
		return nil
	}
	out := make(map[friction.FindingSignature]int, len(sigs))
	for _, sig := range sigs {
		out[friction.FindingSignatureFromSignal(sig)]++
	}
	return out
}

func frictionVerifyBudgetSQLite(
	ctx context.Context, q MessageRowsQuerier, sessionID string,
) (bool, error) {
	remainingRows, remainingBytes := FrictionVerifyMaxRows(), defaultFrictionVerifyMaxBytes
	for _, table := range []struct{ name, length string }{
		{"messages", "octet_length(content) + octet_length(thinking_text)"},
		{"tool_calls", "COALESCE(octet_length(input_json), 0) + COALESCE(octet_length(result_content), 0)"},
		{"tool_result_events", "octet_length(content)"},
	} {
		query := "SELECT count(*), COALESCE(sum(n), 0) FROM (SELECT " + table.length + " AS n FROM " + table.name + " WHERE session_id = ? LIMIT ?)"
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

// StaleUnverifiedSQLiteFindings finds stored friction_findings rows on
// sessions (live or trashed) with empty friction_rules_version (pending
// recompute after an unbackfilled pre-upgrade rewrite) that are no longer
// produced by the session's current messages. Oversized unverified sessions
// fail closed so removed text cannot survive verification. When sessionID is
// non-empty, only that session is checked.
func StaleUnverifiedSQLiteFindings(
	ctx context.Context, q MessageRowsQuerier, archiveContent config.ArchiveContent, sessionID string,
) ([]int64, []string, error) {
	if sessionID != "" {
		return staleUnverifiedSQLiteFindingsForIDs(ctx, q, archiveContent, []string{sessionID})
	}
	return staleUnverifiedSQLiteFindingsForIDs(ctx, q, archiveContent, nil)
}

func staleUnverifiedSQLiteFindingsForIDs(
	ctx context.Context, q MessageRowsQuerier, archiveContent config.ArchiveContent, ids []string,
) ([]int64, []string, error) {
	var sessions []Session
	scanRows := func(query string, args ...any) error {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("finding unverified friction sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				s        Session
				parent   sql.NullString
				pressure sql.NullFloat64
			)
			if err := rows.Scan(&s.ID, &s.Agent, &s.Machine, &parent, &s.RelationshipType, &pressure, &s.MessageCount); err != nil {
				return err
			}
			if parent.Valid {
				s.ParentSessionID = &parent.String
			}
			if pressure.Valid {
				s.ContextPressureMax = &pressure.Float64
			}
			sessions = append(sessions, s)
		}
		return rows.Err()
	}
	const baseQuery = `
		SELECT s.id, s.agent, s.machine, s.parent_session_id, s.relationship_type,
		       s.context_pressure_max, s.message_count
		FROM sessions s
		WHERE s.friction_rules_version = ''
		  AND EXISTS (SELECT 1 FROM friction_findings f WHERE f.session_id = s.id)`
	if len(ids) == 0 {
		if err := scanRows(baseQuery); err != nil {
			return nil, nil, err
		}
	} else {
		if err := QueryChunked(ids, func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			return scanRows(baseQuery+` AND s.id IN `+ph, args...)
		}); err != nil {
			return nil, nil, err
		}
	}
	if len(sessions) == 0 {
		return nil, nil, nil
	}
	var (
		staleIDs      []int64
		staleSessions []string
	)
	for _, s := range sessions {
		ok, err := frictionVerifyBudgetSQLite(ctx, q, s.ID)
		if err != nil {
			return nil, nil, err
		}
		var derived map[friction.FindingSignature]int
		if ok {
			msgs, err := AllMessagesWithQuerier(ctx, q, s.ID, SelectTranscriptMessageCols)
			if err != nil {
				return nil, nil, err
			}
			if len(msgs) == 0 && s.MessageCount > 0 {
				continue
			}
			derived = DeriveFindingSignaturesFromMessages(s, msgs, archiveContent)
		}
		rem := maps.Clone(derived)
		sessionDirty := false
		if err := func() error {
			fRows, err := q.QueryContext(ctx, `
				SELECT id, kind, detector, COALESCE(message_ordinal, -1), COALESCE(call_index, -1),
				       tool_name, label, text, evidence
				FROM friction_findings
				WHERE session_id = ?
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

// LoadSQLiteFindingSignatures loads normalized finding signature multisets for
// the given session IDs. Sessions with a stamped friction_rules_version read
// directly from friction_findings; sessions with an empty rules version
// (pending recompute after an append, resync, or pre-upgrade rewrite) derive
// signatures from their current stored messages when message rows are present.
func LoadSQLiteFindingSignatures(
	ctx context.Context, q MessageRowsQuerier, sessionIDs []string,
	archiveContent config.ArchiveContent,
) (map[string]map[friction.FindingSignature]int, error) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	var (
		fromFindingsIDs []string
		unverified      []Session
	)
	seen := make(map[string]bool, len(sessionIDs))
	if err := QueryChunked(sessionIDs, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		sRows, err := q.QueryContext(ctx, `
			SELECT id, agent, machine, parent_session_id, relationship_type,
			       context_pressure_max, message_count, friction_rules_version
			FROM sessions
			WHERE id IN `+ph, args...)
		if err != nil {
			return err
		}
		defer sRows.Close()
		for sRows.Next() {
			var (
				s        Session
				parent   sql.NullString
				pressure sql.NullFloat64
				rulesVer string
			)
			if err := sRows.Scan(&s.ID, &s.Agent, &s.Machine, &parent, &s.RelationshipType, &pressure, &s.MessageCount, &rulesVer); err != nil {
				return err
			}
			if parent.Valid {
				s.ParentSessionID = &parent.String
			}
			if pressure.Valid {
				s.ContextPressureMax = &pressure.Float64
			}
			seen[s.ID] = true
			if rulesVer == "" {
				unverified = append(unverified, s)
			} else {
				fromFindingsIDs = append(fromFindingsIDs, s.ID)
			}
		}
		return sRows.Err()
	}); err != nil {
		return nil, fmt.Errorf("checking session friction freshness: %w", err)
	}
	for _, id := range sessionIDs {
		if !seen[id] {
			fromFindingsIDs = append(fromFindingsIDs, id)
		}
	}

	currentSigs := make(map[string]map[friction.FindingSignature]int, len(sessionIDs))
	for _, s := range unverified {
		ok, err := frictionVerifyBudgetSQLite(ctx, q, s.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			// Oversized unverified sessions fail closed (empty signature set)
			// rather than trusting unverified friction_findings rows.
			continue
		}
		msgs, err := AllMessagesWithQuerier(ctx, q, s.ID, SelectTranscriptMessageCols)
		if err != nil {
			return nil, err
		}
		if len(msgs) == 0 && s.MessageCount > 0 {
			fromFindingsIDs = append(fromFindingsIDs, s.ID)
			continue
		}
		if derived := DeriveFindingSignaturesFromMessages(s, msgs, archiveContent); len(derived) > 0 {
			currentSigs[s.ID] = derived
		}
	}

	if len(fromFindingsIDs) > 0 {
		if err := QueryChunked(fromFindingsIDs, func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			fRows, err := q.QueryContext(ctx, `
				SELECT session_id, kind, detector, COALESCE(message_ordinal, -1), COALESCE(call_index, -1),
				       tool_name, label, text, evidence
				FROM friction_findings
				WHERE session_id IN `+ph, args...)
			if err != nil {
				return err
			}
			defer fRows.Close()
			for fRows.Next() {
				var (
					sid string
					sig friction.FindingSignature
				)
				if err := fRows.Scan(&sid, &sig.Kind, &sig.Detector, &sig.MessageOrdinal, &sig.CallIndex,
					&sig.ToolName, &sig.Label, &sig.Text, &sig.Evidence); err != nil {
					return err
				}
				sig = friction.NormalizeFindingSignature(sig)
				if currentSigs[sid] == nil {
					currentSigs[sid] = map[friction.FindingSignature]int{}
				}
				currentSigs[sid][sig]++
			}
			return fRows.Err()
		}); err != nil {
			return nil, fmt.Errorf("loading friction findings for stale signal check: %w", err)
		}
	}
	return currentSigs, nil
}

// SetFrictionSeatPatterns configures the compiled [friction] seat_patterns
// applied when restoring trashed sessions into saved friction digests.
func (db *DB) SetFrictionSeatPatterns(patterns []friction.SeatPattern) {
	cp := slices.Clone(patterns)
	db.frictionSeatPatterns.Store(&cp)
}

// FrictionSeatPatterns returns the configured [friction] seat_patterns.
func (db *DB) FrictionSeatPatterns() []friction.SeatPattern {
	return db.frictionSeatPatternsSlice()
}

func (db *DB) frictionSeatPatternsSlice() []friction.SeatPattern {
	if p := db.frictionSeatPatterns.Load(); p != nil {
		return *p
	}
	return nil
}

func reconcileFrictionForSessionsTx(ctx context.Context, tx *sql.Tx, ids []string, permanent bool) error {
	return reconcileFrictionForSessionsWithSeatsTx(ctx, tx, ids, permanent, nil, config.ArchiveContentFull)
}

func reconcileReplacedFrictionForSessionsTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	return friction.ReconcileSessionsWithOptions(ctx, &sqliteFrictionReconcileStore{tx: tx}, ids, true, true)
}

func reconcileStaleDigestSignalsTx(
	ctx context.Context, tx *sql.Tx, allowedSignals map[string]map[friction.FindingSignature]int,
) error {
	return friction.ReconcileStaleSignals(ctx, &sqliteFrictionReconcileStore{tx: tx}, allowedSignals)
}

// ReconcileStaleDigestSignalsForSessionTx scrubs saved friction digests and
// patterns for sessionID when its newly computed findings no longer satisfy
// signals previously recorded for it. Sessions not present in any saved digest
// return immediately.
func ReconcileStaleDigestSignalsForSessionTx(
	ctx context.Context, tx *sql.Tx, sessionID string, findings []FrictionFinding,
) error {
	digestSigs, err := loadSessionDigestSignalSignaturesTx(ctx, tx, sessionID)
	if err != nil || len(digestSigs) == 0 {
		return err
	}
	currentSigs := map[string]map[friction.FindingSignature]int{
		sessionID: make(map[friction.FindingSignature]int, len(findings)),
	}
	for _, f := range findings {
		ord := -1
		if f.MessageOrdinal != nil {
			ord = *f.MessageOrdinal
		}
		callIdx := -1
		if f.CallIndex != nil {
			callIdx = *f.CallIndex
		}
		sig := friction.NormalizeFindingSignature(friction.FindingSignature{
			Kind:           f.Kind,
			Detector:       f.Detector,
			MessageOrdinal: ord,
			CallIndex:      callIdx,
			ToolName:       f.ToolName,
			Label:          f.Label,
			Text:           f.Text,
			Evidence:       f.Evidence,
		})
		currentSigs[sessionID][sig]++
	}
	if len(friction.StaleSignalSessionIDs(digestSigs, currentSigs)) == 0 {
		return nil
	}
	return reconcileStaleDigestSignalsTx(ctx, tx, currentSigs)
}

func reconcileUnbackfilledDigestSignalsForSessionTx(
	ctx context.Context, tx *sql.Tx, sessionID string, archiveContent config.ArchiveContent,
) error {
	digestSigs, err := loadSessionDigestSignalSignaturesTx(ctx, tx, sessionID)
	if err != nil || len(digestSigs) == 0 {
		return err
	}
	loaded, err := LoadSQLiteFindingSignatures(ctx, tx, []string{sessionID}, archiveContent)
	if err != nil {
		return err
	}
	currentSigs := map[string]map[friction.FindingSignature]int{
		sessionID: loaded[sessionID],
	}
	if len(friction.StaleSignalSessionIDs(digestSigs, currentSigs)) == 0 {
		return nil
	}
	return reconcileStaleDigestSignalsTx(ctx, tx, currentSigs)
}

func loadSessionDigestSignalSignaturesTx(
	ctx context.Context, tx *sql.Tx, sessionID string,
) (map[string]map[friction.FindingSignature]int, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT d.date, d.snapshot_json
		FROM friction_digest_sessions ds
		JOIN friction_digests d ON d.date = ds.date
		WHERE ds.subject_kind = 'session' AND ds.subject_id = ?`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("checking saved friction digests for %s: %w", sessionID, err)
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
			return nil, fmt.Errorf("decoding friction digest %s for %s: %w", date, sessionID, err)
		}
		friction.AccumulateDigestSignalSignatures(digestSigs, snap, func(sid string) bool {
			return sid == sessionID
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return digestSigs, nil
}

func reconcileFrictionForSessionsWithSeatsTx(
	ctx context.Context, tx *sql.Tx, ids []string, permanent bool,
	seatPatterns []friction.SeatPattern, archiveContent config.ArchiveContent,
) error {
	return friction.ReconcileSessions(
		ctx,
		&sqliteFrictionReconcileStore{tx: tx, seatPatterns: seatPatterns, archiveContent: archiveContent},
		ids, permanent,
	)
}

type sqliteFrictionReconcileStore struct {
	tx             *sql.Tx
	seatPatterns   []friction.SeatPattern
	archiveContent config.ArchiveContent
}

func (s *sqliteFrictionReconcileStore) CheckWriteAccess(context.Context, bool) error { return nil }

func frictionLocation(timezone string) *time.Location {
	if timezone != "" {
		if loc, err := time.LoadLocation(timezone); err == nil {
			return loc
		}
	}
	return time.UTC
}

func (s *sqliteFrictionReconcileStore) DigestDatesForSessions(ctx context.Context, ids []string) ([]string, error) {
	dateSet := map[string]bool{}
	memberIDs := map[string]bool{}
	if err := QueryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := s.tx.QueryContext(ctx, `
			SELECT DISTINCT subject_id, date
			FROM friction_digest_sessions
			WHERE subject_kind = 'session' AND subject_id IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("finding friction digest dates for sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var sid, date string
			if err := rows.Scan(&sid, &date); err != nil {
				return err
			}
			memberIDs[sid] = true
			dateSet[date] = true
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}

	// Look up digests where any of ids was recorded in sessions_skipped by
	// primary key so formerly skipped sessions that later became reviewable on
	// another date are scrubbed without scanning friction_digests.
	if err := QueryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := s.tx.QueryContext(ctx, `
			SELECT DISTINCT date
			FROM friction_digest_skipped_sessions
			WHERE subject_id IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("finding skipped friction digest dates for sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var date string
			if err := rows.Scan(&date); err != nil {
				return err
			}
			dateSet[date] = true
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}

	// When restoring a live over-budget skipped session not recorded in
	// friction_digest_sessions, locate its digest date by primary key using
	// its activity timestamp +/- 1 UTC day.
	candidateDates := map[string]bool{}
	liveSkippedTS := map[string]time.Time{}
	if err := QueryChunkedSize(ids, MaxSQLVars-1, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		args = append(args, friction.SkippedRulesVersion)
		rows, err := s.tx.QueryContext(ctx, `
			SELECT id, COALESCE(NULLIF(ended_at, ''), NULLIF(started_at, ''), '')
			FROM sessions
			WHERE deleted_at IS NULL
			  AND id IN `+ph+`
			  AND (friction_rules_version = ? OR friction_rules_version LIKE '%:skipped')`, args...)
		if err != nil {
			return fmt.Errorf("reading skipped session metadata for friction reconcile: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, rawTS string
			if err := rows.Scan(&id, &rawTS); err != nil {
				return err
			}
			if memberIDs[id] || rawTS == "" {
				continue
			}
			ts, err := ParseTimestamp(rawTS)
			if err != nil {
				continue
			}
			liveSkippedTS[id] = ts
			utc := ts.UTC()
			for delta := -1; delta <= 1; delta++ {
				candidateDates[utc.AddDate(0, 0, delta).Format("2006-01-02")] = true
			}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}

	if len(candidateDates) > 0 {
		candList := slices.Sorted(maps.Keys(candidateDates))
		if err := QueryChunked(candList, func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			rows, err := s.tx.QueryContext(ctx, `
				SELECT date, timezone
				FROM friction_digests
				WHERE date IN `+ph, args...)
			if err != nil {
				return fmt.Errorf("checking candidate friction digests: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var date, tz string
				if err := rows.Scan(&date, &tz); err != nil {
					return err
				}
				if dateSet[date] {
					continue
				}
				loc := frictionLocation(tz)
				for _, ts := range liveSkippedTS {
					if ts.In(loc).Format("2006-01-02") == date {
						dateSet[date] = true
						break
					}
				}
			}
			return rows.Err()
		}); err != nil {
			return nil, err
		}
	}

	return slices.Sorted(maps.Keys(dateSet)), nil
}

func (s *sqliteFrictionReconcileStore) PatternsByLastSubject(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	err := QueryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := s.tx.QueryContext(ctx, `
			SELECT fingerprint, last_seen_date
			FROM friction_patterns
			WHERE last_subject_id IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("finding friction patterns for sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var fp, lastDate string
			if err := rows.Scan(&fp, &lastDate); err != nil {
				return err
			}
			out[fp] = lastDate
		}
		return rows.Err()
	})
	return out, err
}

func (s *sqliteFrictionReconcileStore) PatternsCoveringDates(ctx context.Context, dates []string) ([]string, error) {
	if len(dates) == 0 {
		return nil, nil
	}
	fpSet := map[string]bool{}
	err := QueryChunkedSize(dates, MaxSQLVars/2, func(chunk []string) error {
		conds := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)*2)
		for i, date := range chunk {
			conds[i] = "(p.first_seen_date <= ? AND p.last_seen_date >= ?)"
			args = append(args, date, date)
		}
		rows, err := s.tx.QueryContext(ctx, `
			SELECT p.fingerprint
			FROM friction_patterns p
			WHERE p.kind <> 'diagnostic'
			  AND (`+strings.Join(conds, " OR ")+`)
			  AND NOT EXISTS (
				SELECT 1 FROM friction_digest_sessions ds
				WHERE ds.subject_id = p.last_subject_id
				  AND ds.subject_kind = 'diagnostic'
			  )`, args...)
		if err != nil {
			return fmt.Errorf("finding friction patterns covering dates: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var fp string
			if err := rows.Scan(&fp); err != nil {
				return err
			}
			fpSet[fp] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(fpSet)), nil
}

func (s *sqliteFrictionReconcileStore) DeleteDigestMembers(ctx context.Context, ids []string) error {
	return QueryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		if _, err := s.tx.ExecContext(ctx, `
			DELETE FROM friction_digest_sessions
			WHERE subject_kind = 'session' AND subject_id IN `+ph, args...,
		); err != nil {
			return fmt.Errorf("deleting friction digest membership: %w", err)
		}
		if _, err := s.tx.ExecContext(ctx, `
			DELETE FROM friction_digest_skipped_sessions
			WHERE subject_id IN `+ph, args...,
		); err != nil {
			return fmt.Errorf("deleting skipped friction digest membership: %w", err)
		}
		return nil
	})
}

func (s *sqliteFrictionReconcileStore) DeleteDigestMembersForDate(ctx context.Context, date string, ids []string) error {
	return QueryChunked(ids, func(chunk []string) error {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, date)
		for _, id := range chunk {
			args = append(args, id)
		}
		ph := "(" + strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",") + ")"
		if _, err := s.tx.ExecContext(ctx, `
			DELETE FROM friction_digest_sessions
			WHERE date = ? AND subject_kind = 'session' AND subject_id IN `+ph, args...,
		); err != nil {
			return fmt.Errorf("deleting friction digest membership for %s: %w", date, err)
		}
		return nil
	})
}

func (s *sqliteFrictionReconcileStore) LoadDigestForReconcile(ctx context.Context, date string) (string, int, bool, error) {
	var (
		snapshotJSON string
		revision     int
	)
	err := s.tx.QueryRowContext(ctx, `
		SELECT snapshot_json, revision FROM friction_digests WHERE date = ?`, date,
	).Scan(&snapshotJSON, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("reading friction digest %s for reconcile: %w", date, err)
	}
	return snapshotJSON, revision, true, nil
}

func (s *sqliteFrictionReconcileStore) machineLabelsTx(ctx context.Context) (map[string]string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT key, value FROM pg_sync_state
		WHERE key LIKE ? ESCAPE '\'`,
		strings.ReplaceAll(MachineLabelKeyPrefix, "_", "\\_")+"%",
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
		labels[strings.TrimPrefix(k, MachineLabelKeyPrefix)] = v
	}
	return labels, rows.Err()
}

func (s *sqliteFrictionReconcileStore) LiveDigestMembers(ctx context.Context, date string) (map[string]friction.DigestMember, error) {
	labels, err := s.machineLabelsTx(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.tx.QueryContext(ctx, `
		SELECT s.id, s.machine, COALESCE(s.file_path, ''), s.agent,
		       CASE WHEN s.parent_session_id IS NOT NULL AND s.relationship_type = 'subagent' THEN 1 ELSE 0 END
		FROM friction_digest_sessions ds
		JOIN sessions s ON s.id = ds.subject_id
		WHERE ds.date = ? AND ds.subject_kind = 'session' AND s.deleted_at IS NULL`, date)
	if err != nil {
		return nil, fmt.Errorf("loading live friction digest members for %s: %w", date, err)
	}
	defer rows.Close()
	out := map[string]friction.DigestMember{}
	for rows.Next() {
		var (
			m       friction.DigestMember
			machine string
			sub     int
		)
		if err := rows.Scan(&m.SubjectID, &machine, &m.FilePath, &m.Agent, &sub); err != nil {
			return nil, err
		}
		m.IsSubAgent = sub != 0
		m.Machine = machine
		if label := labels[machine]; label != "" {
			m.Machine = label
		}
		out[m.SubjectID] = m
	}
	return out, rows.Err()
}

func (s *sqliteFrictionReconcileStore) LiveSessionIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	err := QueryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := s.tx.QueryContext(ctx, `SELECT id FROM sessions WHERE deleted_at IS NULL AND id IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("checking live friction sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out[id] = true
		}
		return rows.Err()
	})
	return out, err
}

func (s *sqliteFrictionReconcileStore) LiveSkippedSessionIDsForDate(ctx context.Context, date, timezone string, ids []string) ([]string, error) {
	loc := frictionLocation(timezone)
	var out []string
	err := QueryChunkedSize(ids, MaxSQLVars-3, func(chunk []string) error {
		ph, phArgs := InPlaceholders(chunk)
		args := make([]any, 0, len(phArgs)+3)
		args = append(args, date)
		args = append(args, phArgs...)
		args = append(args, date, friction.SkippedRulesVersion)
		rows, err := s.tx.QueryContext(ctx, `
			SELECT s.id, COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), ''),
			       EXISTS (
			           SELECT 1 FROM friction_digest_skipped_sessions sk
			           WHERE sk.subject_id = s.id AND sk.date = ?
			       )
			FROM sessions s
			WHERE s.deleted_at IS NULL
			  AND s.id IN `+ph+`
			  AND (
			      EXISTS (
			          SELECT 1 FROM friction_digest_skipped_sessions sk
			          WHERE sk.subject_id = s.id AND sk.date = ?
			      )
			      OR (
			          (s.friction_rules_version = ? OR s.friction_rules_version LIKE '%:skipped')
			          AND NOT EXISTS (
			              SELECT 1 FROM friction_digest_sessions ds
			              WHERE ds.subject_id = s.id AND ds.subject_kind = 'session'
			          )
			      )
			  )`, args...)
		if err != nil {
			return fmt.Errorf("loading live skipped friction sessions for %s: %w", date, err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				id            string
				rawTS         string
				hasMembership bool
			)
			if err := rows.Scan(&id, &rawTS, &hasMembership); err != nil {
				return err
			}
			if hasMembership {
				out = append(out, id)
				continue
			}
			if rawTS == "" {
				continue
			}
			ts, err := ParseTimestamp(rawTS)
			if err != nil {
				continue
			}
			if ts.In(loc).Format("2006-01-02") == date {
				out = append(out, id)
			}
		}
		return rows.Err()
	})
	slices.Sort(out)
	return out, err
}

func (s *sqliteFrictionReconcileStore) LoadRestoredSignals(
	ctx context.Context, members map[string]friction.DigestMember, ids []string,
) ([]friction.Signal, error) {
	// Scrub any unverified stale findings (e.g. from a pre-upgrade rewrite while
	// trashed) before re-inserting restored signals into saved digests.
	staleIDs, staleSessions, err := staleUnverifiedSQLiteFindingsForIDs(ctx, s.tx, s.archiveContent, ids)
	if err != nil {
		return nil, err
	}
	for chunk := range slices.Chunk(staleIDs, MaxSQLVars) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		if _, err := s.tx.ExecContext(ctx,
			`DELETE FROM friction_findings WHERE id IN (`+ph+`)`, args...,
		); err != nil {
			return nil, fmt.Errorf("deleting stale restored friction findings: %w", err)
		}
	}
	for _, sid := range staleSessions {
		if _, err := s.tx.ExecContext(ctx, `
			UPDATE sessions
			SET friction_hash = '',
			    friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = ?1)
			WHERE id = ?1`, sid,
		); err != nil {
			return nil, fmt.Errorf("updating stale restored friction count for %s: %w", sid, err)
		}
	}
	out := []friction.Signal{}
	loadedSessions := make(map[string]bool, len(ids))
	err = QueryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := s.tx.QueryContext(ctx, `
			SELECT session_id, kind, detector, message_ordinal, call_index,
			       tool_name, label, text, evidence, title, fingerprint, occurred_at, seq
			FROM friction_findings
			WHERE session_id IN `+ph+`
			ORDER BY session_id, seq, id`, args...)
		if err != nil {
			return fmt.Errorf("loading restored friction findings: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				f        FrictionFinding
				ord, cal sql.NullInt64
				occurred sql.NullString
			)
			if err := rows.Scan(&f.SessionID, &f.Kind, &f.Detector, &ord, &cal,
				&f.ToolName, &f.Label, &f.Text, &f.Evidence, &f.Title, &f.Fingerprint,
				&occurred, &f.Seq); err != nil {
				return err
			}
			if ord.Valid {
				f.MessageOrdinal = new(int(ord.Int64))
			}
			if cal.Valid {
				f.CallIndex = new(int(cal.Int64))
			}
			if occurred.Valid && occurred.String != "" {
				if ts, err := ParseTimestamp(occurred.String); err == nil {
					t := ts.UTC()
					f.OccurredAt = &t
				}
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
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	// If a restored session has no stored findings yet because friction
	// backfill has not run (e.g. after a resync), derive its current live
	// signals directly from messages so historical digests keep valid patterns.
	var missingIDs []string
	for _, id := range ids {
		if !loadedSessions[id] {
			missingIDs = append(missingIDs, id)
		}
	}
	if len(missingIDs) > 0 {
		var unbackfilled []Session
		if err := QueryChunked(missingIDs, func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			rows, err := s.tx.QueryContext(ctx, `
				SELECT id, agent, machine, parent_session_id, relationship_type,
				       context_pressure_max, message_count
				FROM sessions
				WHERE id IN `+ph+` AND friction_rules_version = ''`, args...)
			if err != nil {
				return fmt.Errorf("checking unbackfilled restored sessions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var (
					sess     Session
					parent   sql.NullString
					pressure sql.NullFloat64
				)
				if err := rows.Scan(&sess.ID, &sess.Agent, &sess.Machine, &parent, &sess.RelationshipType, &pressure, &sess.MessageCount); err != nil {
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
			return rows.Err()
		}); err != nil {
			return nil, err
		}
		for _, sess := range unbackfilled {
			ok, err := frictionVerifyBudgetSQLite(ctx, s.tx, sess.ID)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			msgs, err := AllMessagesWithQuerier(ctx, s.tx, sess.ID, SelectTranscriptMessageCols)
			if err != nil {
				return nil, err
			}
			m := members[sess.ID]
			dims := friction.Dims{
				Seat:    friction.SeatFromPath(m.FilePath, s.seatPatterns),
				Agent:   cmp.Or(m.Agent, sess.Agent),
				Machine: cmp.Or(m.Machine, sess.Machine),
			}
			out = append(out, DeriveDigestSignalsFromMessages(sess, msgs, s.archiveContent, dims)...)
		}
	}
	slices.SortStableFunc(out, func(a, b friction.Signal) int {
		if c := strings.Compare(a.SubjectID, b.SubjectID); c != 0 {
			return c
		}
		return cmp.Compare(a.Seq, b.Seq)
	})
	return out, nil
}

func (s *sqliteFrictionReconcileStore) SaveReconciledDigest(
	ctx context.Context, date string, sessionsScanned int,
	snapJSON, summaryJSON, markdown []byte, markdownSHA256 string, nextRevision int,
) error {
	if _, err := s.tx.ExecContext(ctx, `
		UPDATE friction_digests
		SET sessions_scanned = ?, snapshot_json = ?, summary_json = ?,
		    markdown = ?, markdown_sha256 = ?, revision = ?
		WHERE date = ?`,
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
		WHERE date = ?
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
			INSERT OR IGNORE INTO friction_digest_skipped_sessions (subject_id, date)
			VALUES (?, ?)`, sid, date,
		); err != nil {
			return fmt.Errorf("recording reconciled skipped session %s for %s: %w", sid, date, err)
		}
	}
	return nil
}

func (s *sqliteFrictionReconcileStore) DeleteFrictionReviewInsights(ctx context.Context, date string, keepRevision int) error {
	if keepRevision <= 0 {
		if _, err := s.tx.ExecContext(ctx, `
			DELETE FROM insights
			WHERE type = 'llm_canned' AND kind = 'friction_review'
			  AND date_from = ? AND date_to = ?`, date, date,
		); err != nil {
			return fmt.Errorf("deleting friction review insights for %s: %w", date, err)
		}
		return nil
	}
	rows, err := s.tx.QueryContext(ctx, `
		SELECT id, COALESCE(provenance_json, '')
		FROM insights
		WHERE type = 'llm_canned' AND kind = 'friction_review'
		  AND date_from = ? AND date_to = ?`, date, date)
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
	for chunk := range slices.Chunk(staleIDs, MaxSQLVars) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		if _, err := s.tx.ExecContext(ctx,
			`DELETE FROM insights WHERE id IN (`+ph+`)`, args...,
		); err != nil {
			return fmt.Errorf("deleting stale friction review insights for %s: %w", date, err)
		}
	}
	return nil
}

func (s *sqliteFrictionReconcileStore) LoadPatternRanges(ctx context.Context, fingerprints []string) (map[string]bool, string, string, error) {
	existing := map[string]bool{}
	var minDate, maxDate string
	err := QueryChunked(fingerprints, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := s.tx.QueryContext(ctx, `
			SELECT fingerprint, first_seen_date, last_seen_date
			FROM friction_patterns
			WHERE fingerprint IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("reading friction patterns for reconcile: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var fp, first, last string
			if err := rows.Scan(&fp, &first, &last); err != nil {
				return err
			}
			existing[fp] = true
			if minDate == "" || (first != "" && first < minDate) {
				minDate = first
			}
			if maxDate == "" || last > maxDate {
				maxDate = last
			}
		}
		return rows.Err()
	})
	return existing, minDate, maxDate, err
}

func (s *sqliteFrictionReconcileStore) LoadDigestSnapshotsInRange(ctx context.Context, minDate, maxDate string) (map[string]string, error) {
	rows, err := s.tx.QueryContext(ctx, `
		SELECT date, snapshot_json FROM friction_digests
		WHERE date >= ? AND date <= ? ORDER BY date ASC`, minDate, maxDate)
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

func (s *sqliteFrictionReconcileStore) UpsertRecomputedPattern(ctx context.Context, fp string, rec friction.RecomputedPattern) error {
	var ordArg any
	if rec.LastOrdinal != nil {
		ordArg = *rec.LastOrdinal
	}
	if _, err := s.tx.ExecContext(ctx, `
		INSERT INTO friction_patterns (
			fingerprint, kind, title, first_seen_date, last_seen_date,
			occurrence_count, session_count, last_subject_id, last_ordinal
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
			kind = excluded.kind,
			title = excluded.title,
			first_seen_date = excluded.first_seen_date,
			last_seen_date = excluded.last_seen_date,
			occurrence_count = excluded.occurrence_count,
			session_count = excluded.session_count,
			last_subject_id = excluded.last_subject_id,
			last_ordinal = excluded.last_ordinal`,
		fp, rec.Kind, rec.Title, rec.FirstSeenDate, rec.LastSeenDate,
		rec.OccurrenceCount, rec.SessionCount, rec.LastSubjectID, ordArg,
	); err != nil {
		return fmt.Errorf("upserting friction pattern %s after reconcile: %w", fp, err)
	}
	return nil
}

func (s *sqliteFrictionReconcileStore) DeleteEmptyPattern(ctx context.Context, fp string) error {
	if _, err := s.tx.ExecContext(ctx, `DELETE FROM friction_patterns WHERE fingerprint = ?`, fp); err != nil {
		return fmt.Errorf("deleting friction pattern %s: %w", fp, err)
	}
	// Preserve explicit user pause preferences ("paused" carries no session text)
	// while removing retry / needs_person error state.
	if _, err := s.tx.ExecContext(ctx,
		`DELETE FROM friction_filing_state WHERE fingerprint = ? AND state <> 'paused'`, fp,
	); err != nil {
		return fmt.Errorf("deleting friction filing state %s: %w", fp, err)
	}
	return nil
}

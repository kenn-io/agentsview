package db

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"go.kenn.io/agentsview/internal/friction"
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
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = tx.Exec(`UPDATE sessions SET friction_hash = '',
		friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = ?1)
		WHERE id = ?1`, sessionID)
	return err
}

// clearSessionFrictionTx drops a session's friction and marks it for
// recompute with an empty rules version after copied content is projected.
func clearSessionFrictionTx(tx transactionQueries, sessionID string) error {
	return ReplaceSessionFrictionTx(tx, sessionID, SessionFrictionUpdate{})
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

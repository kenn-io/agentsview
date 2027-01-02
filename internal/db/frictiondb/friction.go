package frictiondb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/kit/textcut"
)

// SkippedFriction records a session over the review budget so backfill stops
// revisiting it while readers can still tell it was never reviewed.
func SkippedFriction() db.SessionFrictionUpdate {
	return db.SessionFrictionUpdate{
		RulesVersion: friction.SkippedRulesVersion,
		Hash:         db.FrictionHash(nil, friction.SkippedRulesVersion),
	}
}

// ReplaceSessionFrictionAtRevision publishes a friction snapshot only when
// the stored transcript, hierarchy, detector, and pressure
// inputs still match the session snapshot used to compute it. It reports
// whether the write applied. Recompute paths that load stored rows outside
// the content transaction use it so concurrent input changes cannot stamp
// stale findings as current.
// A rejected snapshot leaves findings untouched and clears the rules-version
// marker so a later friction backfill retries the session.
func (store *Friction) ReplaceSessionFrictionAtRevision(
	ctx context.Context, expected db.Session,
	u db.SessionFrictionUpdate,
) (bool, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning friction tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var (
		currentRevision, currentParent    sql.NullString
		currentRelationship, currentAgent string
		currentPressure                   sql.NullFloat64
	)
	err = tx.QueryRowContext(ctx,
		`SELECT transcript_revision, parent_session_id, relationship_type,
		        agent, context_pressure_max
		 FROM sessions WHERE id = ?`, expected.ID,
	).Scan(&currentRevision, &currentParent, &currentRelationship,
		&currentAgent, &currentPressure)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading friction inputs %s: %w", expected.ID, err)
	}
	expectedRevision := ""
	if expected.TranscriptRevision != nil {
		expectedRevision = *expected.TranscriptRevision
	}
	parentMatches := !currentParent.Valid && expected.ParentSessionID == nil
	if expected.ParentSessionID != nil {
		parentMatches = currentParent.Valid && currentParent.String == *expected.ParentSessionID
	}
	pressureMatches := !currentPressure.Valid && expected.ContextPressureMax == nil
	if expected.ContextPressureMax != nil {
		pressureMatches = currentPressure.Valid &&
			currentPressure.Float64 == *expected.ContextPressureMax
	}
	if currentRevision.String != expectedRevision || !parentMatches ||
		currentRelationship != expected.RelationshipType ||
		currentAgent != expected.Agent || !pressureMatches {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET friction_rules_version = '',
			    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE id = ? AND friction_rules_version <> ''`, expected.ID,
		); err != nil {
			return false, fmt.Errorf(
				"marking stale friction snapshot %s: %w", expected.ID, err,
			)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf(
				"committing stale friction marker %s: %w", expected.ID, err,
			)
		}
		return false, nil
	}
	if err := db.ReplaceSessionFrictionTx(tx, expected.ID, u); err != nil {
		return false, err
	}
	if err := db.ReconcileStaleDigestSignalsForSessionTx(ctx, tx, expected.ID, u.Findings); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SessionFrictionFindings returns a session's findings in seq order. It is
// the PG push source.
func (store *Friction) SessionFrictionFindings(
	ctx context.Context, sessionID string,
) ([]db.FrictionFinding, error) {
	var staleSet map[int64]bool
	if store.ReadOnly() {
		staleIDs, _, staleErr := db.StaleUnverifiedSQLiteFindings(ctx, store.Reader(), store.ArchiveContent(), sessionID)
		if staleErr != nil {
			return nil, staleErr
		}
		if len(staleIDs) > 0 {
			staleSet = make(map[int64]bool, len(staleIDs))
			for _, id := range staleIDs {
				staleSet[id] = true
			}
		}
	}
	out := make([]db.FrictionFinding, 0)
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT id, session_id, kind, detector, message_ordinal, call_index,
		       tool_name, label, text, evidence, title, fingerprint,
		       occurred_at, seq, rules_version, error_group_key
		FROM friction_findings
		WHERE session_id = ?
		ORDER BY seq, id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("querying friction findings for %s: %w", sessionID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			rowID    int64
			f        db.FrictionFinding
			occurred sql.NullString
		)
		if err := rows.Scan(
			&rowID, &f.SessionID, &f.Kind, &f.Detector, &f.MessageOrdinal,
			&f.CallIndex, &f.ToolName, &f.Label, &f.Text, &f.Evidence,
			&f.Title, &f.Fingerprint, &occurred, &f.Seq, &f.RulesVersion, &f.ErrorGroupKey,
		); err != nil {
			return nil, fmt.Errorf("scanning friction finding: %w", err)
		}
		if staleSet[rowID] {
			continue
		}
		if occurred.Valid && occurred.String != "" {
			t, err := time.Parse(time.RFC3339Nano, occurred.String)
			if err != nil {
				return nil, fmt.Errorf("parsing friction occurred_at %q: %w", occurred.String, err)
			}
			f.OccurredAt = &t
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// StaleFrictionSessions returns up to limit sessions whose findings predate
// the current rules. A session reviewed or skipped under these or newer rules
// counts as current, so an older build never overwrites a newer one's
// findings.
func (store *Friction) StaleFrictionSessions(ctx context.Context, limit int) ([]string, error) {
	rows, err := store.Reader().QueryContext(ctx, staleFrictionSessionsSQL,
		friction.RulesVersion, friction.SkippedRulesVersion, limit)
	if err != nil {
		return nil, fmt.Errorf("querying stale friction sessions: %w", err)
	}
	return db.ScanStrings(rows)
}

// Separate version ranges let SQLite seek the version index past current
// sessions instead of scanning the archive. Versions compare as text, so
// friction-v10 sorts below friction-v3; the last clause compares their numbers,
// as friction.RulesVersionCurrent does. CAST stops at a :skipped tag.
const staleFrictionSessionsWhere = `(friction_rules_version < ?1
	   OR (friction_rules_version > ?1 AND friction_rules_version < ?2)
	   OR friction_rules_version > ?2)
	   AND CAST(substr(friction_rules_version, 11) AS INTEGER) < CAST(substr(?1, 11) AS INTEGER)`

const staleFrictionSessionsSQL = `SELECT id FROM sessions
	WHERE ` + staleFrictionSessionsWhere + `
	LIMIT ?3`

const countStaleFrictionSessionsSQL = `SELECT COUNT(*) FROM sessions
	WHERE ` + staleFrictionSessionsWhere

// CountStaleFrictionSessions counts sessions that need the current rules.
func (store *Friction) CountStaleFrictionSessions(ctx context.Context) (int, error) {
	var count int
	if err := store.Reader().QueryRow(ctx, countStaleFrictionSessionsSQL,
		friction.RulesVersion, friction.SkippedRulesVersion,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting stale friction sessions: %w", err)
	}
	return count, nil
}

// FrictionBackfillName identifies the resumable migration record.
const FrictionBackfillName = "friction_backfill_v1"

// MarkFrictionBackfill records the current backfill pass and progress.
func (store *Friction) MarkFrictionBackfill(
	ctx context.Context, state string, total, completed int, lastErr string,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	lastErr = textcut.PrefixBytes(lastErr, 1024)
	_, err := store.Writer().Exec(ctx, `
		INSERT INTO background_migrations (
			name, state, total_items, completed_items, last_error,
			started_at, completed_at
		) VALUES (?, ?, ?, ?, ?,
			strftime('%Y-%m-%dT%H:%M:%fZ','now'),
			CASE WHEN ? = 'completed'
				THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') END)
		ON CONFLICT(name) DO UPDATE SET
			state = excluded.state,
			total_items = excluded.total_items,
			completed_items = excluded.completed_items,
			last_error = excluded.last_error,
			started_at = CASE WHEN background_migrations.state = 'running'
				THEN background_migrations.started_at
				ELSE excluded.started_at END,
			completed_at = excluded.completed_at,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		FrictionBackfillName, state, total, completed, lastErr, state,
	)
	if err != nil {
		return fmt.Errorf("recording friction backfill state: %w", err)
	}
	return nil
}

// FrictionBackfillState returns the recorded state, or empty when none exists.
func (store *Friction) FrictionBackfillState(ctx context.Context) (string, error) {
	var state string
	err := store.Reader().QueryRow(ctx,
		`SELECT state FROM background_migrations WHERE name = ?`,
		FrictionBackfillName,
	).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading friction backfill state: %w", err)
	}
	return state, nil
}

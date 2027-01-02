package usagedb

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ReplaceSessionPlanUsage replaces one session's plan usage row. A nil p
// removes the row.
func (store *Usage) ReplaceSessionPlanUsage(
	ctx context.Context, sessionID string, p *db.SessionPlanUsage,
) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning plan usage tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.CheckSessionPushReservationTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if err := db.ReplaceSessionPlanUsageTx(tx, sessionID, p, true); err != nil {
		return err
	}
	reconciled, err := store.ReconcileReplacedFamiliesTx(ctx, tx, []string{sessionID})
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(reconciled) > 0 {
		store.NotifyUsageSessions(reconciled)
	}
	return nil
}

// GetSessionPlanUsage returns one session's plan usage row, or nil when
// the session has none.
func (store *Usage) GetSessionPlanUsage(
	ctx context.Context, sessionID string,
) (*db.SessionPlanUsage, error) {
	return db.SessionPlanUsageWithQuerier(ctx, store.Reader(), sessionID)
}

// PlanUsageFingerprints returns each session's plan usage row as one
// exact string, "" for a session with no row. Push targets compare it to
// detect plan usage changes, as they do usage event fingerprints.
func (store *Usage) PlanUsageFingerprints(
	ctx context.Context, sessionIDs []string,
) (map[string]string, error) {
	out := make(map[string]string, len(sessionIDs))
	for _, id := range sessionIDs {
		out[id] = ""
	}
	const batchSize = 900
	for start := 0; start < len(sessionIDs); start += batchSize {
		batch := sessionIDs[start:min(start+batchSize, len(sessionIDs))]
		if err := appendPlanUsageFingerprints(ctx, store.Reader(), out, batch); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func appendPlanUsageFingerprints(
	ctx context.Context, q db.MessageRowsQuerier, out map[string]string, sessionIDs []string,
) error {
	args := make([]any, len(sessionIDs))
	for i, id := range sessionIDs {
		args[i] = id
	}
	rows, err := q.QueryContext(ctx,
		`SELECT session_id, `+db.SessionPlanUsageColumns+` FROM session_plan_usage
		WHERE session_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`)`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("querying plan usage fingerprints: %w", err)
	}
	defer rows.Close()
	text := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	for rows.Next() {
		var sessionID, dataStatus, usageSource, groupsJSON string
		var outcomeKind, countedUnder string
		var hasPlanUsage, final, hasCoverage bool
		var uncaptured int
		var dataAsOf, outcomeAt, lastCaptureAt, credits sql.NullString
		var weekly, fiveHour sql.NullFloat64
		if err := rows.Scan(
			&sessionID, &hasPlanUsage, &dataAsOf, &dataStatus, &usageSource,
			&weekly, &fiveHour, &credits, &groupsJSON, &final,
			&outcomeKind, &outcomeAt, &countedUnder, &hasCoverage,
			&lastCaptureAt, &uncaptured,
		); err != nil {
			return fmt.Errorf("scanning plan usage fingerprint: %w", err)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%t|%t|%t|%d|", hasPlanUsage, final, hasCoverage, uncaptured)
		for _, s := range []sql.NullString{
			dataAsOf, text(dataStatus), text(usageSource), credits,
			text(groupsJSON), text(outcomeKind), outcomeAt,
			text(countedUnder), lastCaptureAt,
		} {
			fmt.Fprintf(&b, "%t:%d:%s|", s.Valid, len(s.String), s.String)
		}
		for _, f := range []sql.NullFloat64{weekly, fiveHour} {
			fmt.Fprintf(&b, "%t:%s|", f.Valid, strconv.FormatFloat(f.Float64, 'g', -1, 64))
		}
		out[sessionID] = b.String()
	}
	return rows.Err()
}

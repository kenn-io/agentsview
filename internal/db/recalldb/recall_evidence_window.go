package recalldb

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

const recallEvidenceRevocationEvidenceDroppedDuringResync db.RecallEvidenceRevocationReason = "evidence_dropped_during_resync"

// BuildRecallEvidenceWindow loads an exact, gap-free transcript range and
// fingerprints the representation the host may supply to an extractor.
func (store *Recall) BuildRecallEvidenceWindow(
	ctx context.Context,
	sessionID string,
	messageStartOrdinal int,
	messageEndOrdinal int,
) (db.RecallEvidenceWindow, error) {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RecallEvidenceWindow{}, fmt.Errorf(
			"beginning recall evidence snapshot: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()
	window, err := db.BuildRecallEvidenceWindow(
		ctx,
		tx,
		sessionID,
		messageStartOrdinal,
		messageEndOrdinal,
	)
	if err != nil {
		return db.RecallEvidenceWindow{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.RecallEvidenceWindow{}, fmt.Errorf(
			"committing recall evidence snapshot: %w", err,
		)
	}
	return window, nil
}

func reconcileAllRecallEvidenceTx(
	ctx context.Context,
	tx *sql.Tx,
	pending *db.RecallEvidenceRevocationEvents,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT e.session_id
		FROM recall_evidence e
		JOIN recall_entries r ON r.id = e.entry_id
		WHERE r.provenance_ok = 1
		ORDER BY e.session_id ASC`)
	if err != nil {
		return fmt.Errorf("querying recall evidence sessions: %w", err)
	}
	defer rows.Close()
	var sessionIDs []string
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			rows.Close()
			return fmt.Errorf("scanning recall evidence session: %w", err)
		}
		sessionIDs = append(sessionIDs, sessionID)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing recall evidence sessions: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading recall evidence sessions: %w", err)
	}
	for _, sessionID := range sessionIDs {
		if err := db.ReconcileRecallEvidenceForSessionTx(
			ctx,
			tx,
			sessionID,
			pending,
		); err != nil {
			return err
		}
	}
	return nil
}

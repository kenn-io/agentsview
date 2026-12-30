package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const artifactLocalInstallationStateKey = "artifact_local_installation_id"

// LockArtifactPublicationTx obtains SQLite's writer reservation before claim
// validation, closing the check-to-mutate race with other database handles.
func LockArtifactPublicationTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE artifact_export_queue SET generation = generation WHERE 0`); err != nil {
		return fmt.Errorf("locking artifact publication transaction: %w", err)
	}
	return nil
}

const enqueueArtifactExportSQL = `
		INSERT INTO artifact_export_queue(session_id)
		SELECT id FROM sessions WHERE id = ? AND (
			machine = 'local' OR machine IN (
				SELECT value FROM pg_sync_state
				WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
			)
		)
			AND EXISTS (SELECT 1 FROM pg_sync_state
				WHERE key = 'artifact_origin_id')
		ON CONFLICT(session_id) DO UPDATE SET
			enqueued_at = CASE WHEN pending = 0
				THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE enqueued_at END,
			generation = generation + 1,
			pending = 1,
			rejected_generation = NULL,
			last_error = '',
			rejected_at = NULL`

// enqueueArtifactExportTx advances one locally-owned session exactly once for
// a production transaction whose child-row mutation does not also change an
// export-relevant sessions column. The write is gated on the presence of an
// artifact origin (pg_sync_state key artifact_origin_id) so that archives
// which have never created or adopted an artifact origin never populate the
// export queue.
func enqueueArtifactExportTx(tx transactionQueries, sessionID string) error {
	_, err := tx.Exec(enqueueArtifactExportSQL, sessionID)
	if err != nil {
		return fmt.Errorf("enqueueing artifact export for %s: %w", sessionID, err)
	}
	return nil
}

func ConfigureArtifactLocalMachineTx(ctx context.Context, tx *sql.Tx, machine string) error {
	var existing string
	err := tx.QueryRowContext(ctx, `
		SELECT value FROM pg_sync_state WHERE key = ?`,
		artifactLocalInstallationStateKey,
	).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading artifact local installation identity: %w", err)
	}
	if err == nil && existing == machine {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pg_sync_state(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		artifactLocalInstallationStateKey, machine,
	); err != nil {
		return fmt.Errorf("persisting artifact local installation identity: %w", err)
	}
	var origin string
	err = tx.QueryRowContext(ctx, `
		SELECT value FROM pg_sync_state WHERE key = 'artifact_origin_id'`,
	).Scan(&origin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading artifact origin: %w", err)
	}
	if origin == "" {
		return nil
	}
	return PopulateArtifactOriginQueueTx(ctx, tx, origin, true)
}

func ArtifactExportGenerationTx(
	tx transactionQueries, sessionID string,
) (int64, bool, error) {
	var generation int64
	err := tx.QueryRow(`
		SELECT generation FROM artifact_export_queue WHERE session_id = ?`, sessionID,
	).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("reading artifact export generation for %s: %w", sessionID, err)
	}
	return generation, true, nil
}

func EnqueueArtifactExportIfGenerationUnchangedTx(
	tx transactionQueries,
	sessionID string,
	generationBefore int64,
	existedBefore bool,
) error {
	generationAfter, existsAfter, err := ArtifactExportGenerationTx(tx, sessionID)
	if err != nil {
		return err
	}
	if existedBefore == existsAfter && generationBefore == generationAfter {
		return enqueueArtifactExportTx(tx, sessionID)
	}
	return nil
}

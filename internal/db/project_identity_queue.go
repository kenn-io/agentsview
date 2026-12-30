package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const ProjectIdentityBackfillName = "session_project_identity_snapshots_v1"

const ProjectIdentityBackfillVerifiedKey = "session_project_identity_snapshots_v1_verified"

func ensureProjectIdentityBackfillQueuedTx(
	ctx context.Context, tx *sql.Tx,
) error {
	var state string
	err := tx.QueryRowContext(ctx, `
		SELECT state FROM background_migrations WHERE name = ?`,
		ProjectIdentityBackfillName,
	).Scan(&state)
	// Only daemon startup may retry a recorded failure.
	if state == "failed" {
		return nil
	}
	if err == nil && state == "completed" {
		var verified string
		verifyErr := tx.QueryRowContext(ctx,
			`SELECT value FROM stats WHERE key = ?`,
			ProjectIdentityBackfillVerifiedKey,
		).Scan(&verified)
		if verifyErr == nil && verified == "1" {
			return nil
		}
		if verifyErr != nil && !errors.Is(verifyErr, sql.ErrNoRows) {
			return fmt.Errorf("checking project identity backfill verification: %w", verifyErr)
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("checking project identity backfill marker: %w", err)
	}
	var missing bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM sessions s
			WHERE NOT EXISTS (
				SELECT 1 FROM session_project_identity_snapshots p
				WHERE p.session_id = s.id
			)
		)`).Scan(&missing); err != nil {
		return fmt.Errorf("checking project identity backfill candidates: %w", err)
	}
	if !missing {
		if state == "completed" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO stats (key, value) VALUES (?, '1')
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
				ProjectIdentityBackfillVerifiedKey,
			); err != nil {
				return fmt.Errorf("verifying project identity backfill: %w", err)
			}
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = ?`,
		ProjectIdentityBackfillVerifiedKey); err != nil {
		return fmt.Errorf("invalidating project identity backfill verification: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO background_migrations (
			name, state, total_items, completed_items
		)
		VALUES (?, 'pending', 0, 0)
		ON CONFLICT(name) DO UPDATE SET
			state = 'pending',
			last_error = '',
			completed_at = NULL,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		ProjectIdentityBackfillName,
	)
	if err != nil {
		return fmt.Errorf("queueing project identity backfill: %w", err)
	}
	return nil
}

// EnsureProjectIdentityBackfillQueued records a resumable job when sessions
// predate immutable project-identity snapshots. It performs database-only work;
// filesystem and Git discovery are deferred to the background worker.
func (db *DB) EnsureProjectIdentityBackfillQueued(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := db.RequireWritable(); err != nil {
		return err
	}
	db.Mu.Lock()
	defer db.Mu.Unlock()
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning project identity backfill queue: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureProjectIdentityBackfillQueuedTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing project identity backfill queue: %w", err)
	}
	return nil
}

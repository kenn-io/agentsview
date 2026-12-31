package db

import (
	"context"
	"fmt"
	"slices"

	"go.kenn.io/agentsview/internal/pricing"
)

const ClaudeFastStatsKey = "claude_fast_pricing_v1"

func (db *DB) prepareClaudeFastPricingLocked(ctx context.Context, w *WriteHandle, deferWork bool) error {
	version, _, err := ReadUserVersion(ctx, db.Reader())
	if err != nil {
		return err
	}
	// Open can advance user_version before the background pass finishes.
	if version < 277 {
		if _, err := w.Exec(ctx, `INSERT OR IGNORE INTO stats(key, value)
			SELECT ?, 0 WHERE EXISTS (SELECT 1 FROM sessions)`, ClaudeFastStatsKey); err != nil {
			return err
		}
	}
	if deferWork {
		return nil
	}
	return db.restoreClaudeFastPricing(ctx, w)
}

const ClaudeFastAgentsSQL = `('claude','cowork','qoder','icodemate','openclaude')`
const claudeFastSessions = `SELECT id FROM sessions WHERE agent IN ` + ClaudeFastAgentsSQL

// Source files may have expired, so recover speed directly from archived usage.
const claudeFastFilter = `provider_id = '' AND token_usage != ''
 AND CASE WHEN json_valid(token_usage) THEN json_extract(token_usage, '$.speed') END = 'fast'`

// Ordinary opens hold the writer throughout. The daemon yields it between batches.
func (db *DB) restoreClaudeFastPricing(ctx context.Context, locked *WriteHandle) error {
	var pending bool
	if err := db.Reader().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM stats WHERE key = ? AND value = 0)`, ClaudeFastStatsKey).Scan(&pending); err != nil || !pending {
		return err
	}
	write := func(fn func(*WriteHandle) error) error {
		if locked != nil {
			return fn(locked)
		}
		return db.runDeferredWriterStep(ctx, fn)
	}
	ids, err := readClaudeFastColumn[string](ctx, db, locked, claudeFastSessions+` ORDER BY id`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		matches, err := readClaudeFastColumn[any](ctx, db, locked, `SELECT ordinal FROM messages WHERE session_id = ? AND `+claudeFastFilter, id)
		if err != nil {
			return err
		}
		for ordinals := range slices.Chunk(matches, MaxSQLVars-2) {
			if err := write(func(w *WriteHandle) error {
				return db.restoreClaudeFastBatch(ctx, w, id, ordinals)
			}); err != nil {
				return err
			}
		}
	}
	return write(func(w *WriteHandle) error {
		_, err := w.Exec(ctx, `UPDATE stats SET value = 1 WHERE key = ?`, ClaudeFastStatsKey)
		return err
	})
}

func (db *DB) restoreClaudeFastBatch(ctx context.Context, w *WriteHandle, id string, ordinals []any) error {
	tx, err := w.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	args := append([]any{pricing.AnthropicFastProviderID, id}, ordinals...)
	result, err := tx.ExecContext(ctx, `UPDATE messages SET provider_id = ?
		WHERE session_id IN (`+claudeFastSessions+` AND id = ?) AND ordinal IN (`+MultiRowPlaceholders(len(ordinals), 1)+`) AND `+claudeFastFilter, args...)
	if err != nil {
		return fmt.Errorf("restoring Claude fast pricing: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	// Provider changes invalidate costs but leave commit links intact.
	if err := bumpTranscriptRevision(tx, id, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.NotifyUsageSessions([]string{id})
	return nil
}

// Release the bulk read slot before waiting for the writer or an archive swap.
func readClaudeFastColumn[T any](ctx context.Context, db *DB, locked *WriteHandle, query string, args ...any) ([]T, error) {
	var q MessageRowsQuerier = locked
	if locked == nil {
		release, err := db.AcquireBulkRead(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		q = db.Reader()
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []T
	for rows.Next() {
		var value T
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

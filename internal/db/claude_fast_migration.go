package db

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/pricing"
)

const claudeFastStatsKey = "claude_fast_pricing_v1"

// Persist pending work because sync can advance user_version before maintenance.
func (db *DB) scheduleClaudeFastPricingLocked(ctx context.Context, w *writerHandle, deferWork bool) error {
	var raw int
	if err := w.QueryRow(ctx, "PRAGMA user_version").Scan(&raw); err != nil {
		return err
	}
	if version, _ := DecodeUserVersion(raw); version < 241 {
		if _, err := w.Exec(ctx, `INSERT OR IGNORE INTO stats(key, value)
			SELECT ?, 0 WHERE EXISTS (SELECT 1 FROM sessions)`, claudeFastStatsKey); err != nil {
			return err
		}
	}
	var pending bool
	if err := w.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM stats WHERE key = ? AND value = 0)`, claudeFastStatsKey).Scan(&pending); err != nil {
		return err
	}
	if pending && !deferWork {
		return restoreClaudeFastPricingLocked(ctx, w)
	}
	db.claudeFastPending.Store(pending)
	return nil
}

func (db *DB) ensureClaudeFastPricing(ctx context.Context) error {
	if db.readOnly {
		var pending bool
		if err := db.getReader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats WHERE key = ? AND value = 0)`, claudeFastStatsKey).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return fmt.Errorf("Claude fast pricing upgrade pending: %w", ErrReadOnly)
		}
		return nil
	}
	if !db.claudeFastPending.Load() {
		return nil
	}
	return db.runDeferredWriterStep(ctx, func(w *writerHandle) error {
		if !db.claudeFastPending.Load() {
			return nil
		}
		if err := restoreClaudeFastPricingLocked(ctx, w); err != nil {
			return err
		}
		db.claudeFastPending.Store(false)
		return nil
	})
}

// Source files may have expired, so recover speed directly from archived usage.
func restoreClaudeFastPricingLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE stats SET value = 1 WHERE key = ? AND value = 0`, claudeFastStatsKey)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	rows, err := tx.QueryContext(ctx, `UPDATE messages SET provider_id = ?
 WHERE provider_id = '' AND session_id IN (
 SELECT id FROM sessions WHERE agent IN ('claude','cowork','qoder','icodemate','openclaude'))
 AND CASE WHEN json_valid(token_usage) THEN json_extract(token_usage, '$.speed') END = 'fast'
 RETURNING session_id`, pricing.AnthropicFastProviderID)
	if err != nil {
		return fmt.Errorf("restoring Claude fast pricing: %w", err)
	}
	ids, err := scanStrings(rows)
	if err != nil {
		return err
	}
	changed := make(map[string]bool)
	for _, id := range ids {
		if changed[id] {
			continue
		}
		if err := bumpTranscriptRevisionTx(tx, id); err != nil {
			return err
		}
		changed[id] = true
	}
	return tx.Commit()
}

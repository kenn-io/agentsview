package db

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/pricing"
)

const claudeFastStatsKey = "claude_fast_pricing_v1"

// Source files may have expired, so recover speed directly from archived usage.
func restoreClaudeFastPricingLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	version, _, err := readUserVersion(ctx, tx)
	if err != nil || version >= 241 {
		return err
	}
	// Sync can leave user_version below 241, so record completion separately.
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO stats(key, value)
		SELECT ?, 1 WHERE EXISTS (SELECT 1 FROM sessions)`, claudeFastStatsKey)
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

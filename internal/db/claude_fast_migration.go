package db

import (
	"context"
	"fmt"
	"slices"
	"strings"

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

var claudeFastAgents = []string{"claude", "cowork", "qoder", "icodemate", "openclaude"}

func IsClaudeFastAgent(agent string) bool {
	return slices.Contains(claudeFastAgents, agent)
}

var (
	ClaudeFastAgentsSQL = "('" + strings.Join(claudeFastAgents, "','") + "')"
	claudeFastSessions  = `SELECT id FROM sessions WHERE agent IN ` + ClaudeFastAgentsSQL
)

// Source files may have expired, so recover speed directly from archived usage.
const ClaudeFastFilter = `provider_id = '' AND token_usage != ''
 AND CASE WHEN json_valid(token_usage) THEN json_extract(token_usage, '$.speed') END = 'fast'`

// RestoreClaudeFastPricing finishes pending repairs before a replica copies raw provider IDs.
func (db *DB) RestoreClaudeFastPricing(ctx context.Context) error {
	return db.restoreClaudeFastPricing(ctx, nil)
}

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
		return db.runDeferredWriterStep(ctx, "restore_claude_fast_pricing", fn)
	}
	ids, err := readClaudeFastColumn(ctx, db, locked, claudeFastSessions)
	if err != nil {
		return err
	}
	for _, id := range ids {
		matches, err := readClaudeFastColumn(ctx, db, locked, `SELECT ordinal FROM messages WHERE session_id = ? AND `+ClaudeFastFilter, id)
		if err != nil {
			return err
		}
		if err := QueryChunkedSize(matches, MaxSQLVars-2, func(ordinals []string) error {
			return write(func(w *WriteHandle) error {
				return db.restoreClaudeFastBatch(ctx, w, id, ordinals)
			})
		}); err != nil {
			return err
		}
	}
	return write(func(w *WriteHandle) error {
		_, err := w.Exec(ctx, `UPDATE stats SET value = 1 WHERE key = ?`, ClaudeFastStatsKey)
		return err
	})
}

func (db *DB) restoreClaudeFastBatch(ctx context.Context, w *WriteHandle, id string, ordinals []string) error {
	tx, err := w.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	in, args := InPlaceholders(ordinals)
	args = append([]any{pricing.AnthropicFastProviderID, id}, args...)
	result, err := tx.ExecContext(ctx, `UPDATE messages SET provider_id = ?
		WHERE session_id IN (`+claudeFastSessions+` AND id = ?) AND ordinal IN `+in+` AND `+ClaudeFastFilter, args...)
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
func readClaudeFastColumn(ctx context.Context, db *DB, locked *WriteHandle, query string, args ...any) ([]string, error) {
	var q MessageRowsQuerier
	if locked != nil {
		q = locked
	} else {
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
	return ScanStrings(rows)
}

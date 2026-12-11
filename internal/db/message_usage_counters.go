package db

import (
	"context"
	"database/sql"
	"fmt"
	"log"

	"go.kenn.io/agentsview/internal/usagefacts"
)

// storedMessageUsageCounters returns the two counters usage reads take from a
// message's token JSON: its clamped output tokens and the web searches it
// billed. Writes store them in messages.usage_output_tokens and
// messages.usage_web_search_requests.
// The SQL functions agentsview_usage_output_tokens and
// agentsview_usage_web_search_requests compute the same values for copies
// made in SQL.
func storedMessageUsageCounters(tokenUsage string) (outputTokens, webSearchRequests int64) {
	parsed := usagefacts.ParseTokenUsage(tokenUsage)
	return parsed.OutputTokens, parsed.WebSearchRequests
}

// addMessageUsageCounters adds the counters and records the range needing a fill.
func addMessageUsageCounters(ctx context.Context, w *writerHandle, progress OpenProgressFunc) error {
	var present bool
	if err := w.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('messages')
		WHERE name = 'usage_web_search_requests')`).Scan(&present); err != nil {
		return fmt.Errorf("probing messages.usage_web_search_requests: %w", err)
	}
	if present {
		return nil
	}
	progress.report("Storing message usage counters")
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting message usage counter migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		"ALTER TABLE messages ADD COLUMN usage_output_tokens INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE messages ADD COLUMN usage_web_search_requests INTEGER NOT NULL DEFAULT 0",
		`INSERT INTO stats(key, value) SELECT 'usage_counter_fill_cursor', 0 WHERE EXISTS(SELECT 1 FROM messages)`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("adding message usage counters: %w", err)
		}
	}
	pending, err := usageCounterFillPending(tx.QueryRowContext(ctx, usageCounterFillPendingSQL))
	if err != nil {
		return err
	}
	if pending {
		if err := setUsageCounterFillVersion(ctx, tx, true); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const usageCounterFillPendingSQL = `SELECT EXISTS(SELECT 1 FROM stats WHERE key='usage_counter_fill_cursor')`

// usageCounterFillBatchSize is a package variable so serial unit tests can
// exercise multi-batch cursor resume on small fixtures. Tests overriding it
// must not call t.Parallel().
var usageCounterFillBatchSize = 5000

func usageCounterFillPending(row rowScanner) (bool, error) {
	var pending bool
	err := row.Scan(&pending)
	return pending, err
}

func setUsageCounterFillVersion(ctx context.Context, tx *sql.Tx, on bool) error {
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if on && !isUsageCounterFillVersion(version) {
		version += usageCounterFillVersionBase
	} else if !on && isUsageCounterFillVersion(version) {
		version -= usageCounterFillVersionBase
	}
	_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version))
	return err
}

// fillMessageUsageCounterBatch commits its cursor with the corresponding writes.
func fillMessageUsageCounterBatch(ctx context.Context, w *writerHandle) (bool, error) {
	tx, err := w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE stats SET value=value WHERE key='usage_counter_fill_cursor'`); err != nil {
		return false, err
	}
	var cursor sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT CAST(value AS INTEGER) FROM stats WHERE key='usage_counter_fill_cursor')`).Scan(&cursor); err != nil {
		return false, err
	}
	if !cursor.Valid {
		return true, tx.Commit()
	}
	var hi sql.NullInt64
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT MAX(id), COUNT(*) FROM (SELECT id FROM messages WHERE id > ? ORDER BY id LIMIT ?)`, cursor.Int64, usageCounterFillBatchSize).Scan(&hi, &count); err != nil {
		return false, err
	}
	if hi.Valid {
		_, err = tx.ExecContext(ctx, `UPDATE messages SET usage_output_tokens=agentsview_usage_output_tokens(token_usage), usage_web_search_requests=agentsview_usage_web_search_requests(token_usage) WHERE id > ? AND id <= ? AND token_usage != ''`, cursor.Int64, hi.Int64)
		if err != nil {
			return false, err
		}
	}
	done := count < usageCounterFillBatchSize
	if done {
		if _, err = tx.ExecContext(ctx, `DELETE FROM stats WHERE key='usage_counter_fill_cursor'`); err != nil {
			return false, err
		}
		if err = setUsageCounterFillVersion(ctx, tx, false); err != nil {
			return false, err
		}
	} else {
		if _, err = tx.ExecContext(ctx, `UPDATE stats SET value=? WHERE key='usage_counter_fill_cursor'`, hi.Int64); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if done {
		log.Print("finished filling message usage counters")
	}
	return done, nil
}

func fillMessageUsageCounters(ctx context.Context, w *writerHandle) error {
	for {
		done, err := fillMessageUsageCounterBatch(ctx, w)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

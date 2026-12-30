package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/money"
)

// CursorUsageEvent stores authoritative account billing data. Agent defaults
// to cursor for Cursor admin API imports; xAI CSV imports identify each product.
// Events are deduped by a stable fingerprint; account attribution can update existing rows.
type CursorUsageEvent struct {
	ConversationID   string
	ID               int64
	Agent            string
	OccurredAt       string
	Model            string
	Kind             string
	InputTokens      int
	OutputTokens     int
	CacheWriteTokens int
	CacheReadTokens  int
	Charged          money.Money
	CursorTokenFee   money.Money
	UserID           string
	UserEmail        string
	IsHeadless       bool
	DedupKey         string
}

const cursorAccountPollsSchemaSQL = `
CREATE TABLE IF NOT EXISTS cursor_account_polls (
    account_user_id TEXT NOT NULL,
    hour_start INTEGER NOT NULL,
    polled_at TEXT NOT NULL,
    PRIMARY KEY (account_user_id, hour_start)
);`

// Created after column migrations so older archives can open without a rebuild.
const cursorAccountEventIndexSQL = `CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_account_time
ON cursor_usage_events(agent, account_user_id, occurred_at, account_polled_at)`

const cursorCacheSourceIndexSQL = `CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_cache_source
ON cursor_usage_events(COALESCE(cache_source_id, id))`

func (db *DB) ensureCursorUsageEventsSchemaLocked(ctx context.Context, w *WriteHandle, deferIndexes bool) error {
	if _, err := w.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS cursor_usage_events (
			id INTEGER PRIMARY KEY,
			cache_source_id INTEGER,
			agent TEXT NOT NULL DEFAULT 'cursor',
			occurred_at TEXT NOT NULL,
			model TEXT NOT NULL,
			kind TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cache_write_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens INTEGER NOT NULL DEFAULT 0,
			charged_microdollars INTEGER NOT NULL DEFAULT 0,
			cursor_token_fee_microdollars INTEGER NOT NULL DEFAULT 0,
			user_id TEXT NOT NULL DEFAULT '',
			user_email TEXT NOT NULL DEFAULT '',
			account_user_id TEXT NOT NULL DEFAULT '',
			account_polled_at TEXT NOT NULL DEFAULT '',
			conversation_id TEXT NOT NULL DEFAULT '',
			is_headless INTEGER NOT NULL DEFAULT 0,
			dedup_key TEXT NOT NULL DEFAULT ''
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_cursor_usage_events_dedup
			ON cursor_usage_events(dedup_key)
			WHERE dedup_key != '';
		CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_occurred
			ON cursor_usage_events(occurred_at);
		CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_model
			ON cursor_usage_events(model);
	`); err != nil {
		return fmt.Errorf("creating cursor_usage_events: %w", err)
	}
	if !deferIndexes {
		if _, err := w.Exec(ctx, cursorCacheSourceIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor usage cache source: %w", err)
		}
		if _, err := w.Exec(ctx, cursorAccountEventIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor account usage: %w", err)
		}
	}
	return nil
}

// CursorUsageEventDedupKey returns the stable cross-backend identity for a
// Cursor usage event.
func CursorUsageEventDedupKey(ev CursorUsageEvent) string {
	var b strings.Builder
	b.Grow(256)
	if ev.Agent != "" && ev.Agent != "cursor" {
		fmt.Fprintf(&b, "%s|", ev.Agent)
	}
	fmt.Fprintf(&b, "%s|%s|%s|%d|%d|%d|%d|%s|%s|%t|%s|%s",
		cursorUsageEventFingerprintTimestamp(ev.OccurredAt),
		SanitizeUTF8(ev.Model),
		SanitizeUTF8(ev.Kind),
		ev.InputTokens,
		ev.OutputTokens,
		ev.CacheWriteTokens,
		ev.CacheReadTokens,
		formatMicrodollarsAsLegacyCents(ev.Charged.Microdollars),
		formatMicrodollarsAsLegacyCents(ev.CursorTokenFee.Microdollars),
		ev.IsHeadless,
		SanitizeUTF8(ev.UserID),
		SanitizeUTF8(ev.UserEmail),
	)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func cursorUsageEventFingerprintTimestamp(value string) string {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return value
	}
	return parsed.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

// formatMicrodollarsAsLegacyCents preserves the canonical decimal text used by
// the pre-microdollar Cursor fingerprint. Migrated rows are rekeyed after
// quantization, so a newly fetched copy hashes the same representable value.
func formatMicrodollarsAsLegacyCents(microdollars int64) string {
	negative := microdollars < 0
	magnitude := uint64(microdollars)
	if negative {
		magnitude = uint64(-(microdollars + 1)) + 1
	}

	whole := magnitude / 10_000
	fraction := magnitude % 10_000
	formatted := strconv.FormatUint(whole, 10)
	if fraction != 0 {
		fractional := strconv.FormatUint(fraction+10_000, 10)[1:]
		formatted += "." + strings.TrimRight(fractional, "0")
	}
	if negative {
		return "-" + formatted
	}
	return formatted
}

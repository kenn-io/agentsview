package postgres

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/storage"
)

// FormatISO8601 formats a time.Time to ISO-8601 UTC string
// for JSON API responses.
func FormatISO8601(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// syncTimestampLayout uses microsecond precision to match
// PostgreSQL's timestamp resolution.
const syncTimestampLayout = "2006-01-02T15:04:05.000000Z"

// LocalSyncTimestampLayout uses millisecond precision to match
// SQLite's datetime resolution.
const LocalSyncTimestampLayout = "2006-01-02T15:04:05.000Z"

// FormatSyncTimestamp formats a time as a microsecond-precision
// UTC ISO-8601 string for PG sync watermarks.
func FormatSyncTimestamp(t time.Time) string {
	return t.UTC().Format(syncTimestampLayout)
}

// NormalizeSyncTimestamp parses a RFC3339Nano timestamp and
// re-formats it to microsecond precision for PG sync.
func NormalizeSyncTimestamp(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	ts, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "", err
	}
	return FormatSyncTimestamp(ts), nil
}

// NormalizeLocalSyncTimestamp parses a RFC3339Nano timestamp and
// re-formats it to millisecond precision for SQLite sync state.
func NormalizeLocalSyncTimestamp(
	value string,
) (string, error) {
	if value == "" {
		return "", nil
	}
	ts, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "", err
	}
	return ts.UTC().Format(LocalSyncTimestampLayout), nil
}

// NormalizeLocalSyncStateTimestamps normalizes the last_push_at
// watermark in the local SQLite sync state to millisecond
// precision.
func NormalizeLocalSyncStateTimestamps(ctx context.Context,
	local storage.SyncStateStore,
) error {
	value, err := local.GetSyncState(ctx, "last_push_at")
	if err != nil {
		return fmt.Errorf("reading last_push_at: %w", err)
	}
	if value == "" {
		return nil
	}
	normalized, err := NormalizeLocalSyncTimestamp(value)
	if err != nil {
		return fmt.Errorf(
			"normalizing last_push_at: %w", err,
		)
	}
	if normalized == value {
		return nil
	}
	if err := local.SetSyncState(ctx,
		"last_push_at", normalized,
	); err != nil {
		return fmt.Errorf("writing last_push_at: %w", err)
	}
	return nil
}

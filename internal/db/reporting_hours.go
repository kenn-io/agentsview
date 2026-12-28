package db

import (
	"sort"
)

const ReportingCursorHour = `(agentsview_timestamp_unix_micro(occurred_at) / 3600000000 - (agentsview_timestamp_unix_micro(occurred_at) < 0 AND agentsview_timestamp_unix_micro(occurred_at) % 3600000000 != 0)) * 3600`

// SortedKeys returns the map keys sorted; never nil so JSON renders "[]"
// rather than "null".
func SortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// UTC timestamps sort by their first 13 characters through the hour. That
// is enough for both the date and the closed-hour cutoff. Keep offsets and
// missing timestamps together under NULL for the full parser and fallback.
// Use only built-in functions so ordinary SQLite clients can write the archive.
const ReportingUTCHour = `CASE WHEN timestamp GLOB '????-??-??T??:*Z' THEN substr(timestamp, 1, 13) END`

// Daemon startup and read-only exports must agree on when both seeks are available.
const ReportingHourIndexesPresent = `(
	SELECT COUNT(*) = 2 FROM sqlite_master WHERE type = 'index'
		AND name IN ('idx_messages_reporting_hour', 'idx_tool_result_events_reporting_hour')
)`

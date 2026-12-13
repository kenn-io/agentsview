package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// ReportingRange discovers dated evidence in closed UTC reporting hours.
// Its schema is independent of the hour, day, and digest schemas.
type ReportingRange struct {
	SchemaVersion int     `json:"schema_version"`
	EarliestDate  *string `json:"earliest_date"`
	ClosedThrough string  `json:"closed_through"`
}

// UTC timestamps sort by their first 13 characters through the hour. That
// is enough for both the date and the closed-hour cutoff. Keep offsets and
// missing timestamps together under NULL for the full parser and fallback.
// Use only built-in functions so ordinary SQLite clients can write the archive.
const reportingUTCHour = `CASE WHEN timestamp GLOB '????-??-??T??:*Z' THEN substr(timestamp, 1, 13) END`

// Daemon startup and read-only exports must agree on when both seeks are available.
const reportingHourIndexesPresent = `(
	SELECT COUNT(*) = 2 FROM sqlite_master WHERE type = 'index'
		AND name IN ('idx_messages_reporting_hour', 'idx_tool_result_events_reporting_hour')
)`

// ExportReportingRange returns a conservative starting date and an exclusive
// closed-hour cutoff. It reads timestamp metadata in one SQLite statement;
// discovery does not aggregate bodies, deduplicate usage, or promise completeness.
func (db *DB) ExportReportingRange(ctx context.Context, now time.Time) (ReportingRange, error) {
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.UTC().Truncate(time.Hour)
	result := ReportingRange{SchemaVersion: 1, ClosedThrough: cutoff.Format(time.RFC3339)}
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return ReportingRange{}, err
	}
	defer release()
	reader := db.getReader()
	var hasCursorUsage, hasHourIndexes bool
	err = reader.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'cursor_usage_events'
	), `+reportingHourIndexesPresent).Scan(&hasCursorUsage, &hasHourIndexes)
	if err != nil {
		return ReportingRange{}, fmt.Errorf("checking reporting range schema: %w", err)
	}
	var earliest sql.NullInt64
	err = reader.QueryRowContext(ctx, reportingRangeSQL(hasCursorUsage, hasHourIndexes)).Scan(&earliest)
	if err != nil {
		return ReportingRange{}, fmt.Errorf("query reporting range: %w", err)
	}
	if earliest.Valid && earliest.Int64 < cutoff.UnixMicro() {
		result.EarliestDate = new(time.UnixMicro(earliest.Int64).UTC().Format(time.DateOnly))
	}
	return result, nil
}

func reportingRangeSQL(hasCursorUsage, hasHourIndexes bool) string {
	// Usage can be eligible even if the session has no activity.
	activityWhere, _ := (AnalyticsFilter{IncludeSubagents: true, IncludeForks: true}).buildWhereWithDate("", false, "s.id")
	messageTimes := reportingEventTimes(hasHourIndexes, "messages m CROSS JOIN sessions s ON s.id = m.session_id",
		"("+activityWhere+") OR ("+usageMessageEligibility+")")
	toolTimes := reportingEventTimes(hasHourIndexes, "tool_result_events tre CROSS JOIN sessions s ON s.id = tre.session_id",
		activityWhere+" AND tre.source = 'tool_execution' AND tre.status IN ('completed', 'errored')")
	standaloneUsage := ""
	if hasCursorUsage {
		standaloneUsage = `UNION ALL
			SELECT agentsview_timestamp_unix_micro(occurred_at)
			FROM cursor_usage_events`
	}
	return `
		WITH timestamps(ts) AS (
			SELECT COALESCE(agentsview_timestamp_unix_micro(COALESCE(s.started_at, '')),
				agentsview_timestamp_unix_micro(s.created_at))
			FROM sessions s WHERE ` + activityWhere + `
			UNION ALL
			` + messageTimes + `
			UNION ALL
			SELECT MIN(ue.occurred_at_us)
			FROM usage_events ue CROSS JOIN sessions s ON s.id = ue.session_id
			WHERE ue.occurred_at_us IS NOT NULL AND ` + usageEventEligibility + `
			UNION ALL
			SELECT agentsview_timestamp_unix_micro(COALESCE(
				NULLIF(ue.occurred_at, ''), NULLIF(s.started_at, ''), s.created_at))
			FROM usage_events ue JOIN sessions s ON s.id = ue.session_id
			WHERE ue.occurred_at_us IS NULL AND ` + usageEventEligibility + `
			UNION ALL
			` + toolTimes + `
			` + standaloneUsage + `
		)
		SELECT MIN(ts) FROM timestamps`
}

// Seek the first eligible UTC hour. Validate candidates before LIMIT so a
// malformed timestamp or a deleted session cannot hide the next valid row.
// The second search handles all other timestamps, including session fallbacks.
func reportingEventTimes(indexed bool, from, eligible string) string {
	fallback := `SELECT agentsview_timestamp_unix_micro(COALESCE(
		NULLIF(timestamp, ''), NULLIF(s.started_at, ''), s.created_at))
	FROM ` + from + `
	WHERE (` + eligible + `)`
	// Read-only exports can run before deferred maintenance. Scan once
	// in that case instead of also sorting the table without an index.
	if !indexed {
		return fallback
	}
	return `SELECT (
		SELECT agentsview_timestamp_unix_micro(timestamp)
		FROM ` + from + `
		WHERE ` + reportingUTCHour + ` >= '' AND (` + eligible + `)
			AND agentsview_timestamp_unix_micro(timestamp) IS NOT NULL
		ORDER BY ` + reportingUTCHour + ` LIMIT 1
	)
	UNION ALL
	` + fallback + ` AND ` + reportingUTCHour + ` IS NULL`
}

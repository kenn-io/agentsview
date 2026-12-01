package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"log"
)

// Session publication follows dependent inserts and removal of older versions.
// Recompute the maximum there so corrections and empty replacements can lower it.
// The session's events carry versions from its content_version through its
// rows_version: a push that keeps them carries both over when it republishes
// only the session row, and a push that appends events keeps content_version.
// Events another push left after rows_version are not published.
//
// A materialized view runs inside the insert and reads the joined table in
// full. Inside the view, the inner sessions reference is the inserted block, so
// the filter keeps each publish to its own sessions' events rather than every
// event in the mirror.
//
// The version test sits in maxIf, not the join condition, because servers
// before inequality joins reject a non-equality ON clause.
const terminalEventSnapshotSelect = `SELECT s.id AS session_id, s.push_version AS push_version,
 maxIf(tre.timestamp, tre.push_version = s.rows_version OR (tre.tool_call_message_ordinal <= s.kept_through_ordinal AND if(empty(s.kept_versions), tre.push_version BETWEEN s.content_version AND s.rows_version, arrayExists((v, n) -> v = tre.push_version AND tre.tool_call_message_ordinal <= n, s.kept_versions, s.kept_ordinals)))) AS last_terminal_at, %s AS revision
 FROM sessions s LEFT JOIN (
  SELECT session_id, push_version, timestamp, tool_call_message_ordinal FROM tool_result_events
  WHERE session_id IN (SELECT id FROM sessions)
  AND source = 'tool_execution' AND status IN ('completed', 'errored')
 ) tre ON tre.session_id = s.id
 GROUP BY s.id, s.push_version`

var terminalEventSnapshotView = mirrorView{
	name:    "terminal_event_snapshots_mv",
	clauses: "TO terminal_event_snapshots",
	query:   fmt.Sprintf(terminalEventSnapshotSelect, "toUInt128(s.push_version) * 2 + 1"),
}

func ensureTerminalEventSnapshots(ctx context.Context, conn *sql.DB) error {
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS terminal_event_snapshots (
   session_id String, push_version UInt64,
   last_terminal_at Nullable(DateTime64(6, 'UTC')), revision UInt128)
   ENGINE = ReplacingMergeTree(revision) ORDER BY session_id
   SETTINGS index_granularity = 64`); err != nil {
		return fmt.Errorf("creating terminal event snapshots: %w", err)
	}
	// Mirrors created before the view filtered tool_result_events to the
	// inserted sessions scan that whole table on every session insert.
	if err := ensureView(ctx, conn, terminalEventSnapshotView); err != nil {
		return err
	}
	const marker = "terminal_event_snapshots_backfill"
	metadata, err := readMetadata(ctx, conn, marker)
	if err != nil {
		return err
	}
	if metadata[marker] == "1" {
		return nil
	}
	// Live inserts win over an older backfill of the same published version.
	log.Print("ClickHouse: filling terminal event snapshots before serving; source events remain unchanged")
	if _, err := conn.ExecContext(ctx, "INSERT INTO terminal_event_snapshots "+
		fmt.Sprintf(terminalEventSnapshotSelect, "toUInt128(s.push_version) * 2")); err != nil {
		return fmt.Errorf("backfilling terminal event snapshots (startup can retry): %w", err)
	}
	return writeMetadata(ctx, conn, map[string]string{marker: "1"})
}

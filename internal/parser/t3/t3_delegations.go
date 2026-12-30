package t3

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"go.kenn.io/agentsview/internal/parser"
)

// T3Delegation records that the Parent session started the Child session
// through T3 Code's delegate tool. Both are stored session IDs.
type T3Delegation struct{ Parent, Child string }

const t3DelegationsQuery = `
SELECT CASE WHEN json_valid(pt.payload_json) THEN json_extract(pt.payload_json, '$.nativeThreadRef.driver') END,
       CASE WHEN json_valid(pt.payload_json) THEN json_extract(pt.payload_json, '$.nativeThreadRef.nativeId') END,
       json_extract(ct.payload_json, '$.nativeThreadRef.driver'),
       json_extract(ct.payload_json, '$.nativeThreadRef.nativeId')
FROM orchestration_v2_projection_subagents s
LEFT JOIN orchestration_v2_projection_runs r ON r.run_id = s.run_id
LEFT JOIN orchestration_v2_projection_provider_threads pt ON pt.provider_thread_id = r.provider_thread_id
JOIN orchestration_v2_projection_provider_threads ct ON ct.thread_id = s.child_thread_id
WHERE s.origin = 'app_owned' AND s.child_thread_id IS NOT NULL
  AND json_valid(ct.payload_json)
ORDER BY s.started_at, s.subagent_id`

// ReadT3Delegations returns the session pairs T3 Code's delegate tool
// recorded, from the parent session that ran the delegating turn to each
// session of the delegated thread. A child delegated more than once belongs
// to the earliest delegating run. A missing, empty, or older state database
// yields none.
func ReadT3Delegations(ctx context.Context, path string) ([]T3Delegation, error) {
	if info, err := os.Stat(path); errors.Is(err, os.ErrNotExist) || (err == nil && info.Size() == 0) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	store, err := parser.OpenSQLite(path, parser.SqliteReadOptions{BusyTimeoutMS: 50})
	if err != nil {
		return nil, err
	}
	defer store.Close()
	var tables int
	err = store.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN (
		'orchestration_v2_projection_subagents', 'orchestration_v2_projection_runs',
		'orchestration_v2_projection_provider_threads')`).Scan(&tables)
	if err != nil || tables < 3 {
		return nil, err
	}
	rows, err := store.QueryContext(ctx, t3DelegationsQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var out []T3Delegation
	for rows.Next() {
		var parentDriver, parentID, childDriver, childID sql.NullString
		if err := rows.Scan(&parentDriver, &parentID, &childDriver, &childID); err != nil {
			return nil, err
		}
		child, ok := T3SessionID(ctx, childDriver.String, childID.String)
		if !ok || seen[child] {
			continue
		}
		seen[child] = true // claim first: an unreadable earliest parent leaves the child unlinked
		if parent, ok := T3SessionID(ctx, parentDriver.String, parentID.String); ok {
			out = append(out, T3Delegation{Parent: parent, Child: child})
		}
	}
	return out, rows.Err()
}

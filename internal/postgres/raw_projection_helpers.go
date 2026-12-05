package postgres

import (
	"context"
	"database/sql"
)

const rawGroupSpawnTargetsSQL = `SELECT DISTINCT e.target_alias
	FROM raw_session_branches b
	JOIN raw_session_links e ON e.branch_id=b.branch_id
	WHERE b.group_id=ANY($1) AND b.active AND e.kind IN ('call','event')
	ORDER BY e.target_alias`

const rawVisibleGroupSpawnTargetsSQL = `SELECT DISTINCT e.target_alias
	FROM raw_session_branches b
	JOIN sessions s ON s.id=b.session_id
	JOIN raw_session_links e ON e.branch_id=b.branch_id
	WHERE b.group_id=ANY($1) AND b.active AND NOT s.rollout_hidden AND e.kind IN ('call','event')
	ORDER BY e.target_alias`

func queryStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

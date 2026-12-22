package clickhouse

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// RecentFileActivity groups matching calls by project and path, newest call
// first. It excludes trashed sessions and inlines up to MaxCallsPerFile calls.
// It joins tool_calls on message_ordinal, the mirror's stable key.
func (s *Store) RecentFileActivity(
	ctx context.Context, p db.RecentFileActivityParams,
) (db.RecentFileActivityResult, error) {
	p = db.NormalizeRecentFileActivityParams(p)
	b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	query := db.BuildRecentFileActivityQuery(p, b, "m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal", "tc.session_id", "input_tc.session_id = r.session_id AND input_tc.message_ordinal = r.ordinal AND input_tc.call_index = r.call_index")
	rows, err := s.queryContext(ctx, query, b.Args()...)
	if err != nil {
		return db.RecentFileActivityResult{}, fmt.Errorf("querying clickhouse recent file activity: %w", err)
	}
	defer rows.Close()
	return db.ScanRecentFileActivity(rows, p)
}

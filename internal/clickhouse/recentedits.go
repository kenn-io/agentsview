package clickhouse

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// RecentEdits returns files ordered by most-recent edit across all sessions,
// grouped by (project, file_path), with up to MaxEditsPerFile recent edits
// inlined per file. Trashed sessions are excluded. Joins tool_calls on
// message_ordinal, the mirror's stable key.
func (s *Store) RecentEdits(
	ctx context.Context, p db.RecentEditsParams,
) (db.RecentEditsResult, error) {
	p = db.NormalizeRecentEditsParams(p)
	b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	query := strings.ReplaceAll(publishedReadSQL(db.BuildRecentEditsQuery(p, b, "m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal")), "FROM tool_calls", "FROM published_tool_calls")
	rows, err := s.queryContext(ctx, query, b.Args()...)
	if err != nil {
		return db.RecentEditsResult{}, fmt.Errorf("querying clickhouse recent edits: %w", err)
	}
	defer rows.Close()
	return db.ScanRecentEdits(rows, p)
}

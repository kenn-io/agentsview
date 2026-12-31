package clickhouse

import (
	"context"
	"fmt"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

// RecentFileActivity groups matching calls by project and path, newest call
// first. It excludes trashed sessions and inlines up to MaxCallsPerFile calls.
// It joins tool_calls on message_ordinal, the mirror's stable key.
func (s *Store) RecentFileActivity(
	ctx context.Context, p analyticsdb.RecentFileActivityParams,
) (analyticsdb.RecentFileActivityResult, error) {
	p = analyticsdb.NormalizeRecentFileActivityParams(p)
	b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	table, err := ext.NewTable("activity_paths", ext.Column("project", "String"), ext.Column("cwd", "String"), ext.Column("recorded", "String"), ext.Column("resolved", "String"), ext.Column("display", "String"))
	if err != nil {
		return analyticsdb.RecentFileActivityResult{}, err
	}
	offset, hasMore, err := analyticsdb.ResolveActivityPaths(ctx, p, db.ClickHouseQueryDialect(), s.queryContext, func(project, dir, path, full, display string) error {
		return table.Append(project, dir, path, full, display)
	})
	if err != nil {
		return analyticsdb.RecentFileActivityResult{}, err
	}
	p.Offset = offset
	ctx = chdriver.Context(ctx, chdriver.WithExternalTable(table))
	query := analyticsdb.BuildRecentFileActivityQuery(p, b, "activity_paths AS paths")
	rows, err := s.queryContext(ctx, query, b.Args()...)
	if err != nil {
		return analyticsdb.RecentFileActivityResult{}, fmt.Errorf("querying clickhouse recent file activity: %w", err)
	}
	defer rows.Close()
	return analyticsdb.ScanRecentFileActivity(rows, p, hasMore)
}

package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

// RecentFileActivity groups matching calls by project and path, newest call
// first. It excludes trashed sessions and inlines up to MaxCallsPerFile calls.
func (s *Store) RecentFileActivity(
	ctx context.Context, p analyticsdb.RecentFileActivityParams,
) (analyticsdb.RecentFileActivityResult, error) {
	p = analyticsdb.NormalizeRecentFileActivityParams(p)
	b := db.NewQueryBuilder(db.PostgresQueryDialect(), 0)
	var projects, dirs, recorded, resolved, displays []string
	offset, hasMore, err := analyticsdb.ResolveActivityPaths(ctx, p, db.PostgresQueryDialect(), s.pg.QueryContext, func(project, dir, path, full, display string) error {
		projects = append(projects, project)
		dirs = append(dirs, dir)
		recorded = append(recorded, path)
		resolved = append(resolved, full)
		displays = append(displays, display)
		return nil
	})
	if err != nil {
		return analyticsdb.RecentFileActivityResult{}, err
	}
	p.Offset = offset
	paths := "unnest(" + b.Add(projects) + "::text[], " + b.Add(dirs) + "::text[], " + b.Add(recorded) + "::text[], " + b.Add(resolved) + "::text[], " + b.Add(displays) + "::text[]) AS paths(project, cwd, recorded, resolved, display)"
	query := analyticsdb.BuildRecentFileActivityQuery(p, b, paths)
	rows, err := s.pg.QueryContext(ctx, query, append([]any{pgx.QueryExecModeDescribeExec}, b.Args()...)...)
	if err != nil {
		return analyticsdb.RecentFileActivityResult{}, fmt.Errorf("pg recent file activity: %w", err)
	}
	defer rows.Close()
	return analyticsdb.ScanRecentFileActivity(rows, p, hasMore)
}

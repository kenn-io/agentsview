package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"go.kenn.io/agentsview/internal/db"
)

// RecentFileActivity groups matching calls by project and path, newest call
// first. It excludes trashed sessions and inlines up to MaxCallsPerFile calls.
func (s *Store) RecentFileActivity(
	ctx context.Context, p db.RecentFileActivityParams,
) (db.RecentFileActivityResult, error) {
	p = db.NormalizeRecentFileActivityParams(p)
	b := db.NewQueryBuilder(db.PostgresQueryDialect(), 0)
	var projects, dirs, recorded, resolved, displays []string
	offset, hasMore, err := db.ResolveActivityPaths(ctx, p, db.PostgresQueryDialect(), s.pg.QueryContext, func(project, dir, path, full, display string) error {
		projects = append(projects, project)
		dirs = append(dirs, dir)
		recorded = append(recorded, path)
		resolved = append(resolved, full)
		displays = append(displays, display)
		return nil
	})
	if err != nil {
		return db.RecentFileActivityResult{}, err
	}
	p.Offset = offset
	paths := "unnest(" + b.Add(projects) + "::text[], " + b.Add(dirs) + "::text[], " + b.Add(recorded) + "::text[], " + b.Add(resolved) + "::text[], " + b.Add(displays) + "::text[]) AS paths(project, cwd, recorded, resolved, display)"
	query := db.BuildRecentFileActivityQuery(p, b, paths)
	rows, err := s.pg.QueryContext(ctx, query, append([]any{pgx.QueryExecModeDescribeExec}, b.Args()...)...)
	if err != nil {
		return db.RecentFileActivityResult{}, fmt.Errorf("pg recent file activity: %w", err)
	}
	defer rows.Close()
	return db.ScanRecentFileActivity(rows, p, hasMore)
}

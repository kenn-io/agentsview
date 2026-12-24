package postgres

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// RecentFileActivity groups matching calls by project and path, newest call
// first. It excludes trashed sessions and inlines up to MaxCallsPerFile calls.
func (s *Store) RecentFileActivity(
	ctx context.Context, p db.RecentFileActivityParams,
) (db.RecentFileActivityResult, error) {
	p = db.NormalizeRecentFileActivityParams(p)
	b := db.NewQueryBuilder(db.PostgresQueryDialect(), 0)
	var dirs, recorded, resolved, displays []string
	err := db.ResolveActivityPaths(ctx, p, db.PostgresQueryDialect(), s.pg.QueryContext, func(dir, path, full, display string) error {
		dirs = append(dirs, dir)
		recorded = append(recorded, path)
		resolved = append(resolved, full)
		displays = append(displays, display)
		return nil
	})
	if err != nil {
		return db.RecentFileActivityResult{}, err
	}
	paths := "unnest(" + b.Add(dirs) + "::text[], " + b.Add(recorded) + "::text[], " + b.Add(resolved) + "::text[], " + b.Add(displays) + "::text[]) AS paths(cwd, recorded, resolved, display)"
	query := db.BuildRecentFileActivityQuery(p, b, paths)
	rows, err := s.pg.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return db.RecentFileActivityResult{}, fmt.Errorf("pg recent file activity: %w", err)
	}
	defer rows.Close()
	return db.ScanRecentFileActivity(rows, p)
}

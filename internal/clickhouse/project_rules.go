package clickhouse

import (
	"context"

	"go.kenn.io/agentsview/internal/db/projectdb"
)

func (s *Store) ListProjectRules(ctx context.Context, machine string) (projectdb.ProjectRules, error) {
	return s.catalog().ListProjectRules(ctx, machine)
}

package postgres

import (
	"context"

	"go.kenn.io/agentsview/internal/db/frictiondb"
)

// FrictionErrorGroups reads the derived keys published with ordinary pushes.
// Opening a replica for reads does not upgrade its schema.
func (s *Store) FrictionErrorGroups(ctx context.Context, sessionID string, limit int) ([]frictiondb.FrictionErrorGroup, error) {
	groups, err := frictiondb.ReadFrictionErrorGroups(ctx, s.pg.QueryContext, true, sessionID, limit)
	if isUndefinedColumn(err) || isUndefinedTable(err) {
		return nil, frictiondb.ErrFrictionGroupsUnavailable
	}
	return groups, err
}

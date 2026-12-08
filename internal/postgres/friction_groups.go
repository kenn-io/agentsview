package postgres

import (
	"context"

	"go.kenn.io/agentsview/internal/db"
)

// FrictionErrorGroups reads the derived keys published with ordinary pushes.
// Opening a replica for reads does not upgrade its schema.
func (s *Store) FrictionErrorGroups(ctx context.Context, sessionID string, limit int) (db.FrictionErrorGroupReport, error) {
	report, err := db.ReadFrictionErrorGroups(ctx, s.pg.QueryContext, true, sessionID, limit)
	if isUndefinedColumn(err) || isUndefinedTable(err) {
		return db.FrictionErrorGroupReport{}, db.ErrFrictionGroupsUnavailable
	}
	return report, err
}

package listingdb

import (
	"context"
	"fmt"
	"slices"

	"go.kenn.io/agentsview/internal/db"
)

// LoadSessionModels fills Models on each session from its messages and usage events, with one
// query for the whole page.
func LoadSessionModels(
	ctx context.Context, q db.MessageRowsQuerier, dialect db.QueryDialect,
	sessions []db.Session,
) error {
	if len(sessions) == 0 {
		return nil
	}
	ids := make([]string, len(sessions))
	idx := make(map[string]int, len(sessions))
	for i := range sessions {
		ids[i] = sessions[i].ID
		idx[sessions[i].ID] = i
	}
	b := db.NewQueryBuilder(dialect, 0)
	// UNION ALL inside DISTINCT: bare UNION is rejected by ClickHouse's default mode.
	query := "SELECT DISTINCT session_id, model FROM (" +
		"SELECT session_id, model FROM messages m WHERE " +
		db.InPredicate("session_id", ids, b) + " AND " + db.MessageModelEvidence +
		" UNION ALL SELECT session_id, model FROM usage_events ue WHERE " +
		db.InPredicate("session_id", ids, b) + " AND " + db.UsageModelEvidence +
		") session_models"
	rows, err := q.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return fmt.Errorf("loading session models: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, model string
		if err := rows.Scan(&id, &model); err != nil {
			return fmt.Errorf("scanning session models: %w", err)
		}
		if i, ok := idx[id]; ok {
			sessions[i].Models = append(sessions[i].Models, model)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("loading session models: %w", err)
	}
	for i := range sessions {
		slices.Sort(sessions[i].Models)
	}
	return nil
}

package db

import (
	"context"
	"fmt"
	"go.kenn.io/agentsview/internal/usagefacts"
	"slices"
)

// LoadSessionModels fills Models on each session from its messages and usage events, with one
// query for the whole page.
func LoadSessionModels(
	ctx context.Context, q messageRowsQuerier, dialect QueryDialect,
	sessions []Session,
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
	b := NewQueryBuilder(dialect, 0)
	// UNION ALL inside DISTINCT: bare UNION is rejected by ClickHouse's default mode.
	query := "SELECT DISTINCT session_id, model FROM (" +
		"SELECT session_id, model FROM messages WHERE " +
		inPredicate("session_id", ids, b) + " AND " + messageModelEvidence +
		" UNION ALL SELECT session_id, model FROM usage_events WHERE " +
		inPredicate("session_id", ids, b) + " AND " + usageModelEvidence +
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

// SyntheticModel marks provider records that name no model.
const SyntheticModel = "<synthetic>"

// modelIdentifiedPredicate excludes empty, synthetic, and placeholder models.
func modelIdentifiedPredicate(col string) string {
	return col + " != '' AND " + col + " != '" + SyntheticModel +
		"' AND " + col + " != '" + usagefacts.UnknownModel +
		"' AND " + col + " != '" + usagefacts.CodexCloudUnknownModel + "'"
}

// messageModelEvidence keeps messages a model answered. A user message
// carries the turn's selected model, which proves nothing about use, so only
// assistant replies and messages with token usage count, as in usage
// accounting.
var messageModelEvidence = "(role = 'assistant' OR token_usage != '') AND " +
	modelIdentifiedPredicate("model")

// usageModelEvidence keeps usage events recorded under an identified model.
var usageModelEvidence = modelIdentifiedPredicate("model")

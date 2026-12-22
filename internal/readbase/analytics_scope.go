package readbase

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ResolveMessageScope returns nil without a model filter, preserving session-level reads.
func (s *Analytics) ResolveMessageScope(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
	includeContent bool,
) (*db.MessageScope, error) {
	if strings.TrimSpace(f.Model) == "" {
		return nil, nil
	}

	unique := db.UniqueAnalyticsIDs(sessionIDs)

	flt := f.MessageScopeFilter()
	loc := analyticsLocation(f.Timezone)
	bySession := db.NewMessageScope(len(unique))
	if len(unique) == 0 {
		return bySession, nil
	}

	if err := s.backend.VisitSessionIDSets(ctx, unique, func(ctx context.Context, ph string, args []any) error {
		reducer := db.NewScopeReducer(flt, bySession.AddMessage)
		query := analyticsCandidateMessagesSQL(ph, includeContent)
		rows, err := s.backend.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("querying %s analytics candidate messages: %w", s.name, err)
		}
		defer rows.Close()

		return scanAnalyticsMessageScope(rows, s.name, s.backend.FormatTime, loc, reducer)
	}); err != nil {
		return nil, err
	}

	ids := db.SortedKeys(bySession.Messages)
	if len(ids) == 0 {
		return bySession, nil
	}
	if err := s.backend.VisitSessionIDSets(ctx, ids, func(ctx context.Context, ph string, args []any) error {
		rows, err := s.backend.QueryContext(ctx, `
			SELECT u.session_id, u.model, u.output_tokens, COALESCE(u.occurred_at, s.started_at)
			FROM usage_events u JOIN sessions s ON s.id = u.session_id
			WHERE u.output_tokens > 0 AND u.session_id IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("querying analytics usage output: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, model string
			var tokens int
			var ts any
			if err := rows.Scan(&id, &model, &tokens, &ts); err != nil {
				return fmt.Errorf("scanning analytics usage output: %w", err)
			}
			at, valid := analyticsLocalTime(s.backend.FormatTime(ts), loc)
			bySession.AddUsageOutput(flt, id, model, tokens, at, valid)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return bySession, nil
}

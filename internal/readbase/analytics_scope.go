package readbase

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
)

// ResolveMessageScope returns nil without a model filter, preserving session-level reads.
func (s *Analytics) ResolveMessageScope(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
	includeContent bool,
) (analyticsdb.MessageScope, error) {
	return s.readMessageScope(ctx, sessionIDs, f, includeContent, "content_length")
}

func (s *Analytics) readMessageScope(ctx context.Context, sessionIDs []string, f db.AnalyticsFilter, includeContent bool, lengthExpr string) (analyticsdb.MessageScope, error) {
	if strings.TrimSpace(f.Model) == "" {
		return nil, nil
	}

	unique := analyticsdb.UniqueAnalyticsIDs(sessionIDs)

	flt := f.MessageScopeFilter()
	loc := analyticsLocation(f.Timezone)
	bySession := make(analyticsdb.MessageScope, len(unique))
	if len(unique) == 0 {
		return bySession, nil
	}
	emit := func(m searchdb.ScopedMessage) {
		bySession[m.SessionID] = append(bySession[m.SessionID], m)
	}

	if err := s.backend.VisitSessionIDSets(ctx, unique, func(ctx context.Context, ph string, args []any) error {
		reducer := searchdb.NewScopeReducer(flt, emit)
		query := analyticsCandidateMessagesSQL(ph, includeContent, lengthExpr)
		rows, err := s.backend.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("querying %s analytics candidate messages: %w", s.name, err)
		}
		defer rows.Close()

		return scanAnalyticsMessageScope(rows, s.name, s.backend.FormatTime, loc, reducer)
	}); err != nil {
		return nil, err
	}

	return bySession, nil
}

func (s *Analytics) analyticsUsageOutput(ctx context.Context, scope analyticsdb.MessageScope, f db.AnalyticsFilter) (analyticsdb.UsageOutput, error) {
	output := make(analyticsdb.UsageOutput)
	flt := f.MessageScopeFilter()
	loc := analyticsLocation(f.Timezone)
	ids := db.SortedKeys(scope)
	if len(ids) == 0 {
		return output, nil
	}
	if err := s.backend.VisitSessionIDSets(ctx, ids, func(ctx context.Context, ph string, args []any) error {
		rows, err := s.backend.QueryContext(ctx, `
			SELECT u.session_id, u.model, u.source, u.output_tokens, COALESCE(u.occurred_at, s.started_at)`+analyticsdb.UsageOutputSQL(ph), append(args, args...)...)
		if err != nil {
			return fmt.Errorf("querying analytics usage output: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, model, source string
			var tokens int
			var ts any
			if err := rows.Scan(&id, &model, &source, &tokens, &ts); err != nil {
				return fmt.Errorf("scanning analytics usage output: %w", err)
			}
			at, valid := analyticsLocalTime(s.backend.FormatTime(ts), loc)
			output.Add(flt, source, id, model, tokens, at, valid)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return output, nil
}

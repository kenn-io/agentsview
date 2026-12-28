package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
)

// resolveAnalyticsMessageScope streams candidate messages for sessionIDs and
// reduces them to the model/time-matched set. It returns nil when no model
// filter is set, signalling the caller to keep its session-grain path.
// includeContent omits the (expensive) content column for count-only panels.
func (s *Store) resolveAnalyticsMessageScope(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
	includeContent bool,
) (analyticsdb.MessageScope, error) {
	return s.readMessageScope(ctx, sessionIDs, f, includeContent, "content_length")
}

func (s *Store) readMessageScope(ctx context.Context, sessionIDs []string, f db.AnalyticsFilter, includeContent bool, lengthExpr string) (analyticsdb.MessageScope, error) {
	if strings.TrimSpace(f.Model) == "" {
		return nil, nil
	}

	seen := make(map[string]struct{}, len(sessionIDs))
	unique := make([]string, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}

	flt := f.MessageScopeFilter()
	loc := analyticsLocation(f)
	bySession := make(analyticsdb.MessageScope, len(unique))
	emit := func(m searchdb.ScopedMessage) {
		bySession[m.SessionID] = append(bySession[m.SessionID], m)
	}

	contentExpr := "''"
	if includeContent {
		contentExpr = "content"
	}

	if err := pgQueryChunked(unique, func(chunk []string) error {
		reducer := searchdb.NewScopeReducer(flt, emit)
		pb := &paramBuilder{}
		placeholders := pgInPlaceholders(chunk, pb)
		rows, err := s.pg.QueryContext(ctx, `
			SELECT session_id, ordinal, role, source_subtype, is_system,
				model, has_thinking, has_tool_use,
				timestamp,
				output_tokens, has_output_tokens, `+lengthExpr+`,
				`+contentExpr+`
			FROM messages
			WHERE session_id IN `+placeholders+`
			ORDER BY session_id, ordinal`,
			pb.args...,
		)
		if err != nil {
			return fmt.Errorf("querying analytics candidate messages: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var (
				sessionID, role, sourceSubtype, model, content     string
				ordinal, outputTokens, contentLength               int
				isSystem, hasThinking, hasToolUse, hasOutputTokens bool
				ts                                                 *time.Time
			)
			if err := rows.Scan(
				&sessionID, &ordinal, &role, &sourceSubtype, &isSystem, &model,
				&hasThinking, &hasToolUse, &ts, &outputTokens,
				&hasOutputTokens, &contentLength, &content,
			); err != nil {
				return fmt.Errorf("scanning analytics candidate message: %w", err)
			}
			// Preserve subsecond precision: scan the timestamptz natively and
			// format at full RFC3339Nano precision, matching the non-model
			// velocity path and the SQLite scopes. A whole-second
			// TO_CHAR here would truncate turn-cycle/first-response gaps.
			tsStr := ""
			if ts != nil {
				tsStr = FormatISO8601(*ts)
			}
			parsed, has := db.LocalTime(tsStr, loc)
			if err := reducer.Push(searchdb.MessageInput{
				SessionID:       sessionID,
				Ordinal:         ordinal,
				Role:            role,
				SourceSubtype:   sourceSubtype,
				Model:           model,
				IsSystem:        isSystem,
				Timestamp:       tsStr,
				LocalTime:       parsed,
				HasLocalTime:    has,
				HasThinking:     hasThinking,
				HasToolUse:      hasToolUse,
				OutputTokens:    outputTokens,
				HasOutputTokens: hasOutputTokens,
				ContentLength:   contentLength,
				Content:         content,
			}); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating analytics candidate messages: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return bySession, nil
}

func (s *Store) analyticsUsageOutput(ctx context.Context, scope analyticsdb.MessageScope, f db.AnalyticsFilter) (analyticsdb.UsageOutput, error) {
	output := make(analyticsdb.UsageOutput)
	flt := f.MessageScopeFilter()
	loc := analyticsLocation(f)
	if err := pgQueryChunked(db.SortedKeys(scope), func(chunk []string) error {
		pb := &paramBuilder{}
		ph := pgInPlaceholders(chunk, pb)
		rows, err := s.pg.QueryContext(ctx, `
			SELECT u.session_id, u.model, u.source, u.output_tokens, COALESCE(u.occurred_at, s.started_at)`+analyticsdb.UsageOutputSQL(ph), pb.args...)
		if err != nil {
			return fmt.Errorf("querying analytics usage output: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, model, source string
			var tokens int
			var ts *time.Time
			if err := rows.Scan(&id, &model, &source, &tokens, &ts); err != nil {
				return fmt.Errorf("scanning analytics usage output: %w", err)
			}
			at, valid := time.Time{}, ts != nil
			if valid {
				at = ts.In(loc)
			}
			output.Add(flt, source, id, model, tokens, at, valid)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return output, nil
}

package db

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/usagefacts"
)

// MessageScopeFilter adapts analytics model and time filters for message reduction.
func (f AnalyticsFilter) MessageScopeFilter() ScopeFilter {
	models := make(map[string]struct{})
	for _, m := range CSVFilterValues(f.Model) {
		models[m] = struct{}{}
	}
	return ScopeFilter{
		Models:    models,
		DayOfWeek: f.DayOfWeek,
		Hour:      f.Hour,
	}
}

// MessageScope groups model-matched messages by session. Nil means no model filter.
type MessageScope map[string][]ScopedMessage

// UsageOutput stores request output by session and model.
type UsageOutput map[string]map[string]int

// Add filters fallback events by model and event time.
func (s UsageOutput) Add(f ScopeFilter, source, id, model string, tokens int, at time.Time, valid bool) {
	if _, ok := f.Models[model]; !ok || strings.HasPrefix(source, usagefacts.RequestScopedSourcePrefix) || !f.MatchesDayHour(at, valid) {
		return
	}
	if s[id] == nil {
		s[id] = make(map[string]int)
	}
	s[id][model] += tokens
}

func (s MessageScope) stats(id string, output UsageOutput) MessageStats {
	stat := ScopeStats(s[id])
	for _, tokens := range output[id] {
		stat.OutputTokens += tokens
		stat.HasOutputTokens = true
	}
	return stat
}

// UsageOutputSQL uses events only when no message measures output for
// the session and model, even outside the selected hours or weekdays.
func UsageOutputSQL(idSet string) string {
	return `
			FROM usage_events u JOIN sessions s ON s.id = u.session_id
			WHERE u.output_tokens > 0 AND u.session_id IN ` + idSet + `
			AND (u.session_id, u.model) NOT IN (
				SELECT m.session_id, m.model FROM messages m
				WHERE m.has_output_tokens AND m.session_id IN ` + idSet + `
			)`
}

// UniqueAnalyticsIDs returns IDs in first-seen order, including a non-nil empty result.
func UniqueAnalyticsIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

type scopeProjection int

const (
	scopeStats scopeProjection = iota
	scopeDuration
	scopeVelocity
)

func analyticsScopeSQL(ph string, includeContent bool, projection scopeProjection) string {
	contentExpr := "''"
	if includeContent {
		contentExpr = "content"
	}

	fields := "has_thinking, has_tool_use, COALESCE(timestamp, ''), output_tokens, has_output_tokens, content_length, " + contentExpr
	table := "messages"
	switch projection {
	case scopeStats:
		// Use the full set of fields above.
	case scopeVelocity:
		table += " INDEXED BY idx_messages_velocity"
		fields = "0, 0, COALESCE(timestamp, ''), 0, 0, " + VelocityCharsSQL + ", ''"
	case scopeDuration:
		// Keep the duration scan covered by idx_messages_velocity.
		fields = "0, 0, COALESCE(timestamp, ''), 0, 0, content_length, ''"
	}
	return `
			SELECT session_id, ordinal, role, source_subtype, is_system, model,
				` + fields + `
			FROM ` + table + `
			WHERE session_id IN ` + ph + `
			ORDER BY session_id, ordinal`
}

// resolveAnalyticsMessageScope streams candidate messages for sessionIDs and
// reduces them to the model/time-matched set. It returns nil when no model
// filter is set, signalling the caller to keep its session-grain path.
// includeContent omits the (expensive) content column for count-only panels.
func (db *DB) resolveAnalyticsMessageScope(
	ctx context.Context,
	sessionIDs []string,
	f AnalyticsFilter,
	includeContent bool,
) (MessageScope, error) {
	if strings.TrimSpace(f.Model) == "" {
		return nil, nil
	}

	return db.readMessageScope(ctx, sessionIDs, f, includeContent, scopeStats)
}

func (db *DB) readMessageScope(ctx context.Context, sessionIDs []string, f AnalyticsFilter, includeContent bool, projection scopeProjection) (MessageScope, error) {
	unique := UniqueAnalyticsIDs(sessionIDs)

	flt := f.MessageScopeFilter()
	loc := f.location()
	bySession := make(MessageScope, len(unique))
	emit := func(m ScopedMessage) {
		bySession[m.SessionID] = append(bySession[m.SessionID], m)
	}

	if err := queryChunked(unique, func(chunk []string) error {
		reducer := NewScopeReducer(flt, emit)
		ph, args := InPlaceholders(chunk)
		rows, err := db.getReader().QueryContext(ctx, analyticsScopeSQL(ph, includeContent, projection),
			args...,
		)
		if err != nil {
			return fmt.Errorf("querying analytics candidate messages: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var (
				sessionID, role, sourceSubtype, model, ts, content string
				ordinal, outputTokens, contentLength               int
				isSystem, hasThinking, hasToolUse, hasOutputTokens bool
			)
			if err := rows.Scan(
				&sessionID, &ordinal, &role, &sourceSubtype, &isSystem, &model,
				&hasThinking, &hasToolUse, &ts, &outputTokens,
				&hasOutputTokens, &contentLength, &content,
			); err != nil {
				return fmt.Errorf("scanning analytics candidate message: %w", err)
			}
			parsed, has := LocalTime(ts, loc)
			if err := reducer.Push(MessageInput{
				SessionID:       sessionID,
				Ordinal:         ordinal,
				Role:            role,
				SourceSubtype:   sourceSubtype,
				Model:           model,
				IsSystem:        isSystem,
				Timestamp:       ts,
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

// StatsBySession aggregates matched rows per session.
func (s MessageScope) StatsBySession(output UsageOutput) map[string]MessageStats {
	out := make(map[string]MessageStats, len(s))
	for id := range s {
		out[id] = s.stats(id, output)
	}
	return out
}

// TimingBySession projects matched rows into the velocity timing view.
func (s MessageScope) TimingBySession() map[string][]TimingMessage {
	out := make(map[string][]TimingMessage, len(s))
	for id, rows := range s {
		out[id] = ScopeTiming(rows)
	}
	return out
}

// RankTopSessions ranks candidates by the selected models' activity.
func (scope MessageScope) RankTopSessions(sessions []TopSession, metric string, output UsageOutput) []TopSession {
	out := sessions[:0]
	for _, session := range sessions {
		rows := scope[session.ID]
		stat := scope.stats(session.ID, output)
		if len(rows) == 0 || metric == "output_tokens" && !stat.HasOutputTokens {
			continue
		}
		session.MessageCount = stat.Messages
		session.OutputTokens = stat.OutputTokens
		session.ActiveDurationMin = ScopeActiveSeconds(rows) / 60
		out = append(out, session)
	}
	if metric != "duration" {
		sort.Slice(out, func(i, j int) bool {
			a, b := out[i], out[j]
			if metric == "output_tokens" {
				if a.OutputTokens != b.OutputTokens {
					return a.OutputTokens > b.OutputTokens
				}
			} else if a.MessageCount != b.MessageCount {
				return a.MessageCount > b.MessageCount
			}
			return a.ID < b.ID
		})
	}
	out = rankTopSessions(out, metric == "duration")
	return out[:min(10, len(out))]
}

func (db *DB) analyticsUsageOutput(ctx context.Context, scope MessageScope, f AnalyticsFilter) (UsageOutput, error) {
	output := make(UsageOutput)
	flt := f.MessageScopeFilter()
	loc := f.location()
	if err := queryChunked(SortedKeys(scope), func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := db.getReader().QueryContext(ctx, `
			SELECT u.session_id, u.model, u.source, u.output_tokens, COALESCE(NULLIF(u.occurred_at, ''), s.started_at, '')`+UsageOutputSQL(ph), append(args, args...)...)
		if err != nil {
			return fmt.Errorf("querying analytics usage output: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, model, source string
			var tokens int
			var ts string
			if err := rows.Scan(&id, &model, &source, &tokens, &ts); err != nil {
				return fmt.Errorf("scanning analytics usage output: %w", err)
			}
			at, valid := LocalTime(ts, loc)
			output.Add(flt, source, id, model, tokens, at, valid)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return output, nil
}

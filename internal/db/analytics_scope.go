package db

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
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
type MessageScope struct {
	Messages    map[string][]ScopedMessage
	usageOutput map[string]map[string]int // session, then model
}

func NewMessageScope(size int) *MessageScope {
	return &MessageScope{Messages: make(map[string][]ScopedMessage, size), usageOutput: map[string]map[string]int{}}
}

func (s *MessageScope) AddMessage(m ScopedMessage) {
	s.Messages[m.SessionID] = append(s.Messages[m.SessionID], m)
}

// AddUsageOutput keeps request totals separate from messages: the hour filter
// can keep a prompt but exclude the corresponding reply.
func (s *MessageScope) AddUsageOutput(f ScopeFilter, id, model string, tokens int, at time.Time, valid bool) {
	if _, ok := f.Models[model]; !ok || !f.MatchesDayHour(at, valid) {
		return
	}
	if s.usageOutput[id] == nil {
		s.usageOutput[id] = make(map[string]int)
	}
	s.usageOutput[id][model] += tokens
}

func (s *MessageScope) stats(id string) MessageStats {
	stat := ScopeStats(s.Messages[id])
	for model, tokens := range s.usageOutput[id] {
		stat.OutputTokens += max(0, tokens-modelOutput(s.Messages[id], model))
		stat.HasOutputTokens = true
	}
	return stat
}

func modelOutput(rows []ScopedMessage, model string) (total int) {
	for _, row := range rows {
		if row.Model == model && row.HasOutputTokens {
			total += row.OutputTokens
		}
	}
	return total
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

func analyticsScopeSQL(ph string, includeContent, timingOnly bool) string {
	contentExpr := "''"
	if includeContent {
		contentExpr = "content"
	}

	fields := "has_thinking, has_tool_use, COALESCE(timestamp, ''), output_tokens, has_output_tokens, content_length, " + contentExpr
	if timingOnly {
		// Keep the duration scan covered by idx_messages_velocity.
		fields = "0, 0, COALESCE(timestamp, ''), 0, 0, content_length, ''"
	}
	return `
			SELECT session_id, ordinal, role, source_subtype, is_system, model,
				` + fields + `
			FROM messages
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
) (*MessageScope, error) {
	if strings.TrimSpace(f.Model) == "" {
		return nil, nil
	}

	return db.readMessageScope(ctx, sessionIDs, f, includeContent, false)
}

func (db *DB) readMessageScope(ctx context.Context, sessionIDs []string, f AnalyticsFilter, includeContent, timingOnly bool) (*MessageScope, error) {
	unique := UniqueAnalyticsIDs(sessionIDs)

	flt := f.MessageScopeFilter()
	loc := f.location()
	bySession := NewMessageScope(len(unique))

	if err := queryChunked(unique, func(chunk []string) error {
		reducer := NewScopeReducer(flt, bySession.AddMessage)
		ph, args := InPlaceholders(chunk)
		rows, err := db.getReader().QueryContext(ctx, analyticsScopeSQL(ph, includeContent, timingOnly),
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

	if timingOnly {
		return bySession, nil
	}
	if err := queryChunked(SortedKeys(bySession.Messages), func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := db.getReader().QueryContext(ctx, `
			SELECT u.session_id, u.model, u.output_tokens, COALESCE(NULLIF(u.occurred_at, ''), s.started_at, '')
			FROM usage_events u JOIN sessions s ON s.id = u.session_id
			WHERE u.output_tokens > 0 AND u.session_id IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("querying analytics usage output: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, model string
			var tokens int
			var ts string
			if err := rows.Scan(&id, &model, &tokens, &ts); err != nil {
				return fmt.Errorf("scanning analytics usage output: %w", err)
			}
			at, valid := LocalTime(ts, loc)
			bySession.AddUsageOutput(flt, id, model, tokens, at, valid)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return bySession, nil
}

// MessagesBySession returns no matches when there is no model scope.
func (s *MessageScope) MessagesBySession() map[string][]ScopedMessage {
	if s == nil {
		return nil
	}
	return s.Messages
}

// StatsBySession aggregates matched rows per session.
func (s *MessageScope) StatsBySession() map[string]MessageStats {
	if s == nil {
		return nil
	}
	out := make(map[string]MessageStats, len(s.Messages))
	for id := range s.Messages {
		out[id] = s.stats(id)
	}
	return out
}

// TimingBySession projects matched rows into the velocity timing view.
func (s *MessageScope) TimingBySession() map[string][]TimingMessage {
	messages := s.MessagesBySession()
	out := make(map[string][]TimingMessage, len(messages))
	for id, rows := range messages {
		out[id] = ScopeTiming(rows)
	}
	return out
}

// RankTopSessions ranks candidates by the selected models' activity.
func (scope *MessageScope) RankTopSessions(sessions []TopSession, metric string) []TopSession {
	if scope == nil {
		return sessions[:0]
	}
	out := sessions[:0]
	for _, session := range sessions {
		rows := scope.Messages[session.ID]
		stat := scope.stats(session.ID)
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

package postgres

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/timeutil"
)

// maxPGVars is the maximum bind variables per IN clause.
const maxPGVars = 500

// pgQueryChunked executes a callback for each chunk of IDs,
// splitting at maxPGVars to avoid excessive bind variables.
func pgQueryChunked(
	ids []string,
	fn func(chunk []string) error,
) error {
	for i := 0; i < len(ids); i += maxPGVars {
		end := min(i+maxPGVars, len(ids))
		if err := fn(ids[i:end]); err != nil {
			return err
		}
	}
	return nil
}

// pgInPlaceholders returns a "(placeholders)" string for PG
// numbered parameters.
func pgInPlaceholders(
	ids []string, pb *paramBuilder,
) string {
	phs := make([]string, len(ids))
	for i, id := range ids {
		phs[i] = pb.add(id)
	}
	return "(" + strings.Join(phs, ",") + ")"
}

// analyticsUTCRange returns UTC time bounds padded by +/-14h
// to cover all possible timezone offsets. Empty From/To
// inputs (callers like the Store API can construct a zero
// AnalyticsFilter when "all time" is intended) collapse to
// effectively unbounded sentinel values so the resulting
// ::timestamptz cast is always valid -- the previous version
// concatenated empty + "T00:00:00Z" and produced literals
// like "T00:00:00Z" which PG rejected at runtime.
func analyticsUTCRange(
	f db.AnalyticsFilter,
) (string, string) {
	const (
		// Wide-open sentinels. PG TIMESTAMPTZ tolerates
		// these literals across every supported version.
		unboundedFrom = "0001-01-01T00:00:00Z"
		unboundedTo   = "9999-12-31T23:59:59Z"
	)
	from := unboundedFrom
	if f.From != "" {
		from = f.From + "T00:00:00Z"
	}
	to := unboundedTo
	if f.To != "" {
		to = f.To + "T23:59:59Z"
	}
	tFrom, err := time.Parse(time.RFC3339, from)
	if err != nil {
		return unboundedFrom, unboundedTo
	}
	tTo, err := time.Parse(time.RFC3339, to)
	if err != nil {
		return unboundedFrom, unboundedTo
	}
	// Padding by ±14h could push the lower sentinel below
	// year 1 (which TIMESTAMPTZ does not accept); skip the
	// pad when we're already on a sentinel boundary.
	if f.From == "" {
		from = unboundedFrom
	} else {
		from = tFrom.Add(-14 * time.Hour).Format(time.RFC3339)
	}
	if f.To == "" {
		to = unboundedTo
	} else {
		to = tTo.Add(14 * time.Hour).Format(time.RFC3339)
	}
	return from, to
}

func pgAnalyticsMessageWindow(f db.AnalyticsFilter, col string, pb *paramBuilder) string {
	// Bind only the bounds that are set: PostgreSQL rejects a bound
	// parameter that the statement never uses.
	from, to := pgAnalyticsWindowBounds(f)
	if from != "" {
		from = pb.add(from)
	}
	if to != "" {
		to = pb.add(to)
	}
	return pgAnalyticsWindowPred(col, from, to)
}

// pgAnalyticsMessageWindowLiteral is pgAnalyticsMessageWindow with the
// bounds written into the SQL, so a cached generic plan cannot hide how
// narrow the window is. The bounds are RFC 3339 timestamps that Go formats
// from parsed dates, or fixed sentinels, so quoting them is safe.
func pgAnalyticsMessageWindowLiteral(f db.AnalyticsFilter, col string) string {
	from, to := pgAnalyticsWindowBounds(f)
	if from != "" {
		from = "'" + from + "'"
	}
	if to != "" {
		to = "'" + to + "'"
	}
	return pgAnalyticsWindowPred(col, from, to)
}

// pgAnalyticsWindowBounds returns the padded message window as RFC 3339 UTC
// timestamps, with an exclusive upper bound. An unset bound is empty.
func pgAnalyticsWindowBounds(f db.AnalyticsFilter) (string, string) {
	from, to := analyticsUTCRange(f)
	if f.From == "" {
		from = ""
	}
	if f.To == "" {
		to = ""
	} else if t, err := time.Parse(time.RFC3339, to); err == nil {
		to = t.Add(time.Second).Format(time.RFC3339)
	}
	return from, to
}

// pgAnalyticsWindowPred keeps rows whose col is NULL or between the from and
// to SQL expressions, skipping an empty one.
func pgAnalyticsWindowPred(col, from, to string) string {
	var preds []string
	if from != "" {
		preds = append(preds, col+" >= "+from+"::timestamptz")
	}
	if to != "" {
		preds = append(preds, col+" < "+to+"::timestamptz")
	}
	if len(preds) == 0 {
		return ""
	}
	return "(" + col + " IS NULL OR (" + strings.Join(preds, " AND ") + "))"
}

func pgAnalyticsToolSessionWindow(f db.AnalyticsFilter, pb *paramBuilder) string {
	sessionPred := pgAnalyticsMessageWindow(f, pgDateCol, pb)
	if sessionPred == "" {
		return ""
	}
	messagePred := pgAnalyticsMessageWindow(f, "wm.timestamp", pb)
	return "(" + sessionPred + " OR EXISTS (SELECT 1 FROM messages wm WHERE wm.session_id = sessions.id AND " + messagePred + "))"
}

// buildAnalyticsWhere builds a WHERE clause with PG
// placeholders. dateCol is the date expression.
func buildAnalyticsWhere(
	f db.AnalyticsFilter,
	dateCol string,
	pb *paramBuilder, dialect db.QueryDialect,
) string {
	return buildAnalyticsWhereWithDate(
		f, dateCol, pb, true, "id", dialect,
	)
}

// buildAnalyticsWhereWithoutDate returns common analytics
// predicates without adding session date bounds. Trends uses
// this because date, day, and hour filters are evaluated
// against message timestamps instead of session timestamps.
func buildAnalyticsWhereWithoutDate(
	f db.AnalyticsFilter,
	pb *paramBuilder, dialect db.QueryDialect,
) string {
	return buildAnalyticsWhereWithDate(
		f, "", pb, false, "id", dialect,
	)
}

func buildAnalyticsWhereWithDate(f db.AnalyticsFilter, dateCol string, pb *paramBuilder, includeDate bool, sessionIDExpr string, dialect db.QueryDialect) string {
	b := db.NewQueryBuilder(dialect, pb.n)
	var dates []string
	if includeDate {
		from, to := analyticsUTCRange(f)
		dates = append(dates, dateCol+" >= "+b.Add(from)+"::timestamptz", dateCol+" <= "+b.Add(to)+"::timestamptz")
	}
	where := db.BuildAnalyticsWhere(f, b, "", sessionIDExpr, dates)
	pb.args = append(pb.args, b.Args()...)
	pb.n += len(b.Args())
	return where
}

func appendPGAnalyticsCSVFilter(preds []string, col, raw string, pb *paramBuilder) []string {
	b := db.NewQueryBuilder(db.PostgresQueryDialect(), pb.n)
	if pred := b.ValuesPredicate(col, db.CSVFilterValues(raw), true); pred != "" {
		preds = append(preds, pred)
	}
	pb.args = append(pb.args, b.Args()...)
	pb.n += len(b.Args())
	return preds
}

func (s *Store) getAnalyticsFilteredMessageCounts(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
) (map[string]int, error) {
	stats, err := s.getAnalyticsFilteredMessageStats(
		ctx, sessionIDs, f,
	)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(stats))
	for sessionID, stat := range stats {
		counts[sessionID] = stat.Messages
	}
	return counts, nil
}

func (s *Store) getAnalyticsModelScopedMessages(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
) (map[string][]searchdb.ScopedMessage, error) {
	scope, err := s.resolveAnalyticsMessageScope(ctx, sessionIDs, f, true)
	if err != nil {
		return nil, err
	}
	if scope == nil {
		return map[string][]searchdb.ScopedMessage{}, nil
	}
	return scope, nil
}

func (s *Store) getAnalyticsFilteredMessageStats(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
) (map[string]searchdb.MessageStats, error) {
	scope, err := s.resolveAnalyticsMessageScope(ctx, sessionIDs, f, false)
	if err != nil {
		return nil, err
	}
	if scope == nil {
		return map[string]searchdb.MessageStats{}, nil
	}
	return scope.StatsBySession(nil), nil
}

func (s *Store) summaryMessageStats(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
) (map[string]searchdb.MessageStats, error) {
	scope, err := s.resolveAnalyticsMessageScope(ctx, sessionIDs, f, false)
	if err != nil {
		return nil, err
	}
	output, err := s.analyticsUsageOutput(ctx, scope, f)
	if err != nil {
		return nil, err
	}
	return scope.StatsBySession(output), nil
}

// analyticsLocation loads the timezone from the filter.
func analyticsLocation(
	f db.AnalyticsFilter,
) *time.Location {
	if f.Timezone == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(f.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// matchesTimeFilter checks whether a local time matches the
// active hour and/or day-of-week filter.
func matchesTimeFilter(
	f db.AnalyticsFilter, t time.Time,
) bool {
	if f.DayOfWeek != nil {
		dow := (int(t.Weekday()) + 6) % 7 // ISO Mon=0
		if dow != *f.DayOfWeek {
			return false
		}
	}
	if f.Hour != nil {
		if t.Hour() != *f.Hour {
			return false
		}
	}
	return true
}

// pgDateCol is the date column expression for analytics.
const pgDateCol = "COALESCE(started_at, created_at)"

// pgDateColS is the date column with "s." table prefix.
const pgDateColS = "COALESCE(s.started_at, s.created_at)"

// filteredSessionIDs returns session IDs that have at least
// one message matching the hour/dow filter.
// filteredSessionIDs returns the session IDs that have at least one message
// matching the hour/dow filter. With a model filter active it pairs through the
// shared scope reducer (see filteredSessionIDsModel) so an empty-model user turn
// at the selected hour keeps its session, matching the model-scoped panels.
func (s *Store) filteredSessionIDs(
	ctx context.Context, f db.AnalyticsFilter,
) (map[string]bool, error) {
	if strings.TrimSpace(f.Model) != "" {
		return s.filteredSessionIDsModel(ctx, f)
	}
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhereWithDate(
		f, pgDateColS, pb, true, "s.id", s.sessionDialect(),
	)
	preds := []string{
		where,
		"m.timestamp IS NOT NULL",
	}

	query := `SELECT s.id,
		TO_CHAR(m.timestamp AT TIME ZONE 'UTC',
			'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM sessions s
		JOIN messages m ON m.session_id = s.id
		WHERE ` + strings.Join(preds, " AND ")

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"querying filtered session IDs: %w", err,
		)
	}
	defer rows.Close()

	ids := make(map[string]bool)
	for rows.Next() {
		var sid, msgTS string
		if err := rows.Scan(&sid, &msgTS); err != nil {
			return nil, fmt.Errorf(
				"scanning filtered session ID: %w", err,
			)
		}
		if ids[sid] {
			continue
		}
		t, ok := db.LocalTime(msgTS, loc)
		if !ok {
			continue
		}
		if matchesTimeFilter(f, t) {
			ids[sid] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating filtered session IDs: %w", err,
		)
	}
	return ids, nil
}

// filteredSessionIDsModel returns the sessions that have at least one
// model-scoped message matching the hour/dow filter. It runs the shared scope
// reducer (with the day/hour filter) instead of a direct m.model predicate, so
// an empty-model user turn paired with a selected-model assistant keeps its
// session when the user turn falls in the selected hour.
func (s *Store) filteredSessionIDsModel(
	ctx context.Context, f db.AnalyticsFilter,
) (map[string]bool, error) {
	sessionIDs, err := s.analyticsModelCandidateSessionIDs(ctx, f)
	if err != nil {
		return nil, err
	}
	scope, err := s.resolveAnalyticsMessageScope(ctx, sessionIDs, f, false)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool)
	for id := range scope {
		ids[id] = true
	}
	return ids, nil
}

var pgToolCallCount = fmt.Sprintf(analyticsdb.ToolCallCountSQL, "tc", "tc.message_ordinal", "regexp_replace(tc.tool_use_id, '#[0-9]+$', '')", "tc.call_index")

func (s *Store) getModelScopedToolCallCounts(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
) (map[string]int, error) {
	counts := make(map[string]int, len(sessionIDs))
	if len(sessionIDs) == 0 || strings.TrimSpace(f.Model) == "" {
		return counts, nil
	}

	flt := f.MessageScopeFilter()
	loc := analyticsLocation(f)
	if err := pgQueryChunked(sessionIDs, func(chunk []string) error {
		pb := &paramBuilder{}
		placeholders := pgInPlaceholders(chunk, pb)
		rows, err := s.pg.QueryContext(ctx, `
			SELECT tc.session_id, m.model,
				COALESCE(TO_CHAR(m.timestamp AT TIME ZONE 'UTC',
					'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''),
				`+pgToolCallCount+`
			FROM tool_calls tc
			JOIN messages m
				ON m.session_id = tc.session_id
				AND m.ordinal = tc.message_ordinal
			WHERE `+db.NotWithdrawnSQL("m")+` AND tc.session_id IN `+placeholders+`
			GROUP BY tc.session_id, m.model,
				COALESCE(TO_CHAR(m.timestamp AT TIME ZONE 'UTC',
					'YYYY-MM-DD"T"HH24:MI:SS"Z"'), '')`,
			pb.args...,
		)
		if err != nil {
			return fmt.Errorf(
				"querying filtered analytics tool calls: %w",
				err,
			)
		}
		defer rows.Close()

		for rows.Next() {
			var sessionID, model, ts string
			var count int
			if err := rows.Scan(&sessionID, &model, &ts, &count); err != nil {
				return fmt.Errorf(
					"scanning filtered analytics tool calls: %w",
					err,
				)
			}
			if _, ok := flt.Models[model]; !ok {
				continue
			}
			parsed, has := db.LocalTime(ts, loc)
			if !flt.MatchesDayHour(parsed, has) {
				continue
			}
			counts[sessionID] += count
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}

	return counts, nil
}

func (s *Store) getAnalyticsActivityFilteredByModelTime(
	ctx context.Context,
	f db.AnalyticsFilter,
	granularity string,
) (analyticsdb.ActivityResponse, error) {
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())
	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.ActivityResponse{}, err
		}
	}

	rows, err := s.pg.QueryContext(ctx, `SELECT id, `+pgDateCol+`, agent
		FROM sessions
		WHERE `+where, pb.args...)
	if err != nil {
		return analyticsdb.ActivityResponse{},
			fmt.Errorf("querying analytics activity sessions: %w", err)
	}
	defer rows.Close()

	type sessionRow struct {
		id, date, agent string
	}
	sessions := make([]sessionRow, 0)
	sessionIDs := make([]string, 0)
	for rows.Next() {
		var id, agent string
		var ts *time.Time
		if err := rows.Scan(&id, &ts, &agent); err != nil {
			return analyticsdb.ActivityResponse{},
				fmt.Errorf("scanning analytics activity session: %w", err)
		}
		date := db.LocalDate(scanDateCol(ts), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[id] {
			continue
		}
		sessions = append(sessions, sessionRow{id: id, date: date, agent: agent})
		sessionIDs = append(sessionIDs, id)
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.ActivityResponse{},
			fmt.Errorf("iterating analytics activity sessions: %w", err)
	}

	messageStats, err := s.getAnalyticsFilteredMessageStats(
		ctx, sessionIDs, f,
	)
	if err != nil {
		return analyticsdb.ActivityResponse{}, err
	}
	toolCounts, err := s.getModelScopedToolCallCounts(
		ctx, sessionIDs, f,
	)
	if err != nil {
		return analyticsdb.ActivityResponse{}, err
	}

	buckets := make(map[string]*analyticsdb.ActivityEntry)
	for _, session := range sessions {
		bucket := analyticsdb.BucketDate(session.date, granularity)
		entry := buckets[bucket]
		if entry == nil {
			entry = &analyticsdb.ActivityEntry{
				Date:    bucket,
				ByAgent: make(map[string]int),
			}
			buckets[bucket] = entry
		}
		entry.Sessions++
		stat := messageStats[session.id]
		entry.Messages += stat.Messages
		entry.UserMessages += stat.UserMessages
		entry.AssistantMessages += stat.AssistantMessages
		entry.ThinkingMessages += stat.ThinkingMessages
		entry.ToolCalls += toolCounts[session.id]
		entry.ByAgent[session.agent] += stat.Messages
	}

	series := make([]analyticsdb.ActivityEntry, 0, len(buckets))
	for _, entry := range buckets {
		series = append(series, *entry)
	}
	sort.Slice(series, func(i, j int) bool {
		return series[i].Date < series[j].Date
	})
	return analyticsdb.ActivityResponse{
		Granularity: granularity,
		Series:      series,
	}, nil
}

// scanDateCol scans a TIMESTAMPTZ column and returns it as
// an ISO-8601 string for client-side date processing.
func scanDateCol(t *time.Time) string {
	if t == nil {
		return ""
	}
	return FormatISO8601(*t)
}

func (s *Store) getAnalyticsModelsForSessionIDs(
	ctx context.Context,
	sessionIDs []string,
) ([]string, error) {
	if len(sessionIDs) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(sessionIDs))
	unique := make([]string, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		if _, ok := seen[sessionID]; ok {
			continue
		}
		seen[sessionID] = struct{}{}
		unique = append(unique, sessionID)
	}

	modelSet := make(map[string]struct{})
	models := make([]string, 0)
	if err := pgQueryChunked(unique, func(chunk []string) error {
		pb := &paramBuilder{}
		placeholders := pgInPlaceholders(chunk, pb)
		rows, err := s.pg.QueryContext(ctx, `
			SELECT DISTINCT model
			FROM messages
			WHERE session_id IN `+placeholders+`
			AND model <> ''
			ORDER BY model`,
			pb.args...,
		)
		if err != nil {
			return fmt.Errorf("querying analytics models: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var model string
			if err := rows.Scan(&model); err != nil {
				return fmt.Errorf("scanning analytics model: %w", err)
			}
			if _, ok := modelSet[model]; ok {
				continue
			}
			modelSet[model] = struct{}{}
			models = append(models, model)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating analytics models: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Strings(models)
	return models, nil
}

func (s *Store) getAnalyticsModelsForSessionIDsFiltered(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
) ([]string, error) {
	if len(sessionIDs) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(sessionIDs))
	unique := make([]string, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		if _, ok := seen[sessionID]; ok {
			continue
		}
		seen[sessionID] = struct{}{}
		unique = append(unique, sessionID)
	}

	filterModels := db.CSVFilterValues(f.Model)
	allowedModels := make(map[string]struct{}, len(filterModels))
	for _, model := range filterModels {
		allowedModels[model] = struct{}{}
	}
	loc := analyticsLocation(f)
	modelSet := make(map[string]struct{})
	models := make([]string, 0)
	if err := pgQueryChunked(unique, func(chunk []string) error {
		pb := &paramBuilder{}
		placeholders := pgInPlaceholders(chunk, pb)
		rows, err := s.pg.QueryContext(ctx, `
			SELECT model,
				COALESCE(TO_CHAR(timestamp AT TIME ZONE 'UTC',
					'YYYY-MM-DD"T"HH24:MI:SS"Z"'), '')
			FROM messages
			WHERE session_id IN `+placeholders+`
			AND model <> ''`,
			pb.args...,
		)
		if err != nil {
			return fmt.Errorf("querying filtered analytics models: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var model, ts string
			if err := rows.Scan(&model, &ts); err != nil {
				return fmt.Errorf("scanning filtered analytics model: %w", err)
			}
			if len(allowedModels) > 0 {
				if _, ok := allowedModels[model]; !ok {
					continue
				}
			}
			if f.HasTimeFilter() {
				t, ok := db.LocalTime(ts, loc)
				if !ok || !matchesTimeFilter(f, t) {
					continue
				}
			}
			if _, ok := modelSet[model]; ok {
				continue
			}
			modelSet[model] = struct{}{}
			models = append(models, model)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating filtered analytics models: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Strings(models)
	return models, nil
}

// --- Summary ---

// GetAnalyticsSummary returns aggregate statistics.
func (s *Store) GetAnalyticsSummary(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.AnalyticsSummary, error) {
	// Sum/count aggregate: count subagent sessions (mirrors SQLite).
	f.IncludeSubagents = true
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())

	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.AnalyticsSummary{}, err
		}
	}

	query := `SELECT id, ` + pgDateCol +
		`, message_count, agent, project,
		total_output_tokens, has_total_output_tokens
		FROM sessions WHERE ` + where +
		` ORDER BY message_count ASC`

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return analyticsdb.AnalyticsSummary{},
			fmt.Errorf(
				"querying analytics summary: %w", err,
			)
	}
	defer rows.Close()

	type sessionRow struct {
		id           string
		date         string
		messages     int
		agent        string
		project      string
		outputTokens int
		hasTokens    bool
	}

	var all []sessionRow
	for rows.Next() {
		var id string
		var ts *time.Time
		var mc int
		var agent, project string
		var outputTokens int
		var hasTokens bool
		if err := rows.Scan(
			&id, &ts, &mc, &agent, &project,
			&outputTokens, &hasTokens,
		); err != nil {
			return analyticsdb.AnalyticsSummary{},
				fmt.Errorf(
					"scanning summary row: %w", err,
				)
		}
		date := db.LocalDate(scanDateCol(ts), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[id] {
			continue
		}
		all = append(all, sessionRow{
			id:           id,
			date:         date,
			messages:     mc,
			agent:        agent,
			project:      project,
			outputTokens: outputTokens,
			hasTokens:    hasTokens,
		})
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.AnalyticsSummary{},
			fmt.Errorf(
				"iterating summary rows: %w", err,
			)
	}

	var summary analyticsdb.AnalyticsSummary
	summary.Agents = make(map[string]*analyticsdb.AgentSummary)
	summary.Models = []string{}

	if len(all) == 0 {
		return summary, nil
	}

	if f.Model != "" {
		sessionIDs := make([]string, 0, len(all))
		for _, r := range all {
			sessionIDs = append(sessionIDs, r.id)
		}
		stats, err := s.summaryMessageStats(
			ctx, sessionIDs, f,
		)
		if err != nil {
			return analyticsdb.AnalyticsSummary{}, err
		}
		for i := range all {
			stat := stats[all[i].id]
			all[i].messages = stat.Messages
			all[i].outputTokens = stat.OutputTokens
			all[i].hasTokens = stat.HasOutputTokens
		}
	}

	days := make(map[string]bool)
	projects := make(map[string]int)
	msgCounts := make([]int, 0, len(all))
	sessionIDs := make([]string, 0, len(all))

	for _, r := range all {
		summary.TotalSessions++
		summary.TotalMessages += r.messages
		if r.hasTokens {
			summary.TotalOutputTokens += r.outputTokens
			summary.TokenReportingSessions++
		}
		days[r.date] = true
		projects[r.project] += r.messages
		msgCounts = append(msgCounts, r.messages)
		sessionIDs = append(sessionIDs, r.id)

		if summary.Agents[r.agent] == nil {
			summary.Agents[r.agent] = &analyticsdb.AgentSummary{}
		}
		summary.Agents[r.agent].Sessions++
		summary.Agents[r.agent].Messages += r.messages
	}

	var models []string
	if strings.TrimSpace(f.Model) != "" || f.HasTimeFilter() {
		models, err = s.getAnalyticsModelsForSessionIDsFiltered(
			ctx, sessionIDs, f,
		)
	} else {
		models, err = s.getAnalyticsModelsForSessionIDs(ctx, sessionIDs)
	}
	if err != nil {
		return analyticsdb.AnalyticsSummary{}, err
	}
	summary.Models = models

	summary.ActiveProjects = len(projects)
	summary.ActiveDays = len(days)
	summary.AvgMessages = math.Round(
		float64(summary.TotalMessages)/
			float64(summary.TotalSessions)*10,
	) / 10

	sort.Ints(msgCounts)
	n := len(msgCounts)
	if n%2 == 0 {
		summary.MedianMessages = (msgCounts[n/2-1] + msgCounts[n/2]) / 2
	} else {
		summary.MedianMessages = msgCounts[n/2]
	}
	p90Idx := int(float64(n) * 0.9)
	if p90Idx >= n {
		p90Idx = n - 1
	}
	summary.P90Messages = msgCounts[p90Idx]

	maxMsgs := 0
	for name, count := range projects {
		if count > maxMsgs ||
			(count == maxMsgs && name < summary.MostActive) {
			maxMsgs = count
			summary.MostActive = name
		}
	}

	if summary.TotalMessages > 0 {
		summary.Concentration = math.Round(
			float64(maxMsgs)/
				float64(summary.TotalMessages)*1000,
		) / 1000
	}

	return summary, nil
}

// --- Activity ---

// GetAnalyticsActivity returns session/message counts grouped
// by time bucket.
func (s *Store) GetAnalyticsActivity(
	ctx context.Context, f db.AnalyticsFilter,
	granularity string,
) (analyticsdb.ActivityResponse, error) {
	if granularity == "" {
		granularity = "day"
	}
	if strings.TrimSpace(f.Model) != "" {
		return s.getAnalyticsActivityFilteredByModelTime(
			ctx, f, granularity,
		)
	}
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhereWithDate(
		f, pgDateColS, pb, true, "s.id", s.sessionDialect(),
	)
	preds := appendPGAnalyticsCSVFilter(
		[]string{where}, "m.model", f.Model, pb,
	)

	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.ActivityResponse{}, err
		}
	}

	query := `SELECT ` + pgDateColS + `, s.agent, s.id,
		m.role, m.has_thinking, m.is_system, COALESCE(m.source_subtype, ''), COUNT(*)
		FROM sessions s
		LEFT JOIN messages m ON m.session_id = s.id
		WHERE ` + strings.Join(preds, " AND ") + `
		GROUP BY s.id, ` + pgDateColS +
		`, s.agent, m.role, m.has_thinking, m.is_system, m.source_subtype`

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return analyticsdb.ActivityResponse{},
			fmt.Errorf(
				"querying analytics activity: %w", err,
			)
	}
	defer rows.Close()

	buckets := make(map[string]*analyticsdb.ActivityEntry)
	sessionSeen := make(map[string]string)
	var sessionIDs []string

	for rows.Next() {
		var tsVal *time.Time
		var agent, sid string
		var role *string
		var sourceSubtype string
		var hasThinking, isSystem *bool
		var count int
		if err := rows.Scan(
			&tsVal, &agent, &sid, &role,
			&hasThinking, &isSystem, &sourceSubtype, &count,
		); err != nil {
			return analyticsdb.ActivityResponse{},
				fmt.Errorf(
					"scanning activity row: %w", err,
				)
		}

		date := db.LocalDate(scanDateCol(tsVal), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[sid] {
			continue
		}
		bucket := analyticsdb.BucketDate(date, granularity)

		entry, ok := buckets[bucket]
		if !ok {
			entry = &analyticsdb.ActivityEntry{
				Date:    bucket,
				ByAgent: make(map[string]int),
			}
			buckets[bucket] = entry
		}

		if _, seen := sessionSeen[sid]; !seen {
			sessionSeen[sid] = bucket
			sessionIDs = append(sessionIDs, sid)
			entry.Sessions++
		}

		sys := isSystem != nil && *isSystem
		if role != nil {
			entry.Messages += count
			entry.ByAgent[agent] += count
			switch *role {
			case "user":
				if !sys && sourceSubtype != "tool_result" {
					entry.UserMessages += count
				}
			case "assistant":
				entry.AssistantMessages += count
			}
			if hasThinking != nil && *hasThinking {
				entry.ThinkingMessages += count
			}
		}
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.ActivityResponse{},
			fmt.Errorf(
				"iterating activity rows: %w", err,
			)
	}

	if len(sessionIDs) > 0 {
		err = pgQueryChunked(sessionIDs,
			func(chunk []string) error {
				return s.mergeActivityToolCalls(
					ctx, chunk, sessionSeen, buckets, f.Model,
				)
			})
		if err != nil {
			return analyticsdb.ActivityResponse{}, err
		}
	}

	series := make([]analyticsdb.ActivityEntry, 0, len(buckets))
	for _, e := range buckets {
		series = append(series, *e)
	}
	sort.Slice(series, func(i, j int) bool {
		return series[i].Date < series[j].Date
	})

	return analyticsdb.ActivityResponse{
		Granularity: granularity,
		Series:      series,
	}, nil
}

const analyticsToolMessageJoin = ` LEFT JOIN messages m ON m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal`

// mergeActivityToolCalls queries tool_calls for a chunk of
// session IDs and adds counts to the matching activity
// buckets.
func (s *Store) mergeActivityToolCalls(
	ctx context.Context,
	chunk []string,
	sessionBucket map[string]string,
	buckets map[string]*analyticsdb.ActivityEntry,
	model string,
) error {
	pb := &paramBuilder{}
	ph := pgInPlaceholders(chunk, pb)
	preds := []string{"tc.session_id IN " + ph, db.NotWithdrawnSQL("m")}
	preds = appendPGAnalyticsCSVFilter(
		preds, "m.model", model, pb,
	)
	q := `SELECT tc.session_id, ` + pgToolCallCount + `
		FROM tool_calls tc` + analyticsToolMessageJoin + `
		WHERE ` + strings.Join(preds, " AND ") + `
		GROUP BY tc.session_id`
	rows, err := s.pg.QueryContext(ctx, q, pb.args...)
	if err != nil {
		return fmt.Errorf(
			"querying activity tool_calls: %w", err,
		)
	}
	defer rows.Close()

	for rows.Next() {
		var sid string
		var count int
		if err := rows.Scan(&sid, &count); err != nil {
			return fmt.Errorf(
				"scanning activity tool_call: %w", err,
			)
		}
		bucket := sessionBucket[sid]
		if entry, ok := buckets[bucket]; ok {
			entry.ToolCalls += count
		}
	}
	return rows.Err()
}

// --- Heatmap ---

// GetAnalyticsHeatmap returns daily counts with intensity
// levels.
func (s *Store) GetAnalyticsHeatmap(
	ctx context.Context, f db.AnalyticsFilter,
	metric string,
) (analyticsdb.HeatmapResponse, error) {
	if metric == "" {
		metric = "messages"
	}

	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())

	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.HeatmapResponse{}, err
		}
	}

	query := `SELECT id, ` + pgDateCol +
		`, message_count, total_output_tokens,
		has_total_output_tokens
		FROM sessions WHERE ` + where

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return analyticsdb.HeatmapResponse{},
			fmt.Errorf(
				"querying analytics heatmap: %w", err,
			)
	}
	defer rows.Close()

	type heatmapRow struct {
		id           string
		date         string
		messages     int
		outputTokens int
		hasTokens    bool
	}

	var heatmapRows []heatmapRow
	dayCounts := make(map[string]int)
	daySessions := make(map[string]int)
	dayOutputTokens := make(map[string]int)

	for rows.Next() {
		var id string
		var ts *time.Time
		var mc, outputTokens int
		var hasTokens bool
		if err := rows.Scan(
			&id, &ts, &mc, &outputTokens, &hasTokens,
		); err != nil {
			return analyticsdb.HeatmapResponse{},
				fmt.Errorf(
					"scanning heatmap row: %w", err,
				)
		}
		date := db.LocalDate(scanDateCol(ts), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[id] {
			continue
		}
		heatmapRows = append(heatmapRows, heatmapRow{
			id:           id,
			date:         date,
			messages:     mc,
			outputTokens: outputTokens,
			hasTokens:    hasTokens,
		})
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.HeatmapResponse{},
			fmt.Errorf(
				"iterating heatmap rows: %w", err,
			)
	}

	if f.Model != "" && (metric == "messages" || metric == "output_tokens") {
		ids := make([]string, 0, len(heatmapRows))
		for _, row := range heatmapRows {
			ids = append(ids, row.id)
		}
		messageStats := s.getAnalyticsFilteredMessageStats
		if metric == "output_tokens" {
			messageStats = s.summaryMessageStats
		}
		stats, err := messageStats(ctx, ids, f)
		if err != nil {
			return analyticsdb.HeatmapResponse{}, err
		}
		for i := range heatmapRows {
			stat := stats[heatmapRows[i].id]
			heatmapRows[i].messages = stat.Messages
			heatmapRows[i].outputTokens = stat.OutputTokens
			heatmapRows[i].hasTokens = stat.HasOutputTokens
		}
	}

	for _, row := range heatmapRows {
		dayCounts[row.date] += row.messages
		daySessions[row.date]++
		if row.hasTokens {
			dayOutputTokens[row.date] += row.outputTokens
		}
	}

	source := dayCounts
	switch metric {
	case "sessions":
		source = daySessions
	case "output_tokens":
		source = dayOutputTokens
	}

	return analyticsdb.BuildHeatmapResponse(f.From, f.To, metric, source), nil
}

// --- Projects ---

// GetAnalyticsProjects returns per-project analytics.
func (s *Store) GetAnalyticsProjects(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.ProjectsAnalyticsResponse, error) {
	// Per-project aggregate: count subagent sessions (mirrors SQLite).
	f.IncludeSubagents = true
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())

	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.ProjectsAnalyticsResponse{}, err
		}
	}

	query := `SELECT id, project, ` + pgDateCol + `,
		message_count, agent
		FROM sessions WHERE ` + where +
		` ORDER BY project, ` + pgDateCol

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return analyticsdb.ProjectsAnalyticsResponse{},
			fmt.Errorf(
				"querying analytics projects: %w", err,
			)
	}
	defer rows.Close()

	type projectData struct {
		name     string
		sessions int
		messages int
		first    string
		last     string
		counts   []int
		agents   map[string]int
		days     map[string]int
	}

	projectMap := make(map[string]*projectData)
	var projectOrder []string
	type projectRow struct {
		id       string
		project  string
		date     string
		messages int
		agent    string
	}
	var projectRows []projectRow

	for rows.Next() {
		var id, project, agent string
		var ts *time.Time
		var mc int
		if err := rows.Scan(
			&id, &project, &ts, &mc, &agent,
		); err != nil {
			return analyticsdb.ProjectsAnalyticsResponse{},
				fmt.Errorf(
					"scanning project row: %w", err,
				)
		}
		date := db.LocalDate(scanDateCol(ts), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[id] {
			continue
		}

		projectRows = append(projectRows, projectRow{
			id:       id,
			project:  project,
			date:     date,
			messages: mc,
			agent:    agent,
		})
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.ProjectsAnalyticsResponse{},
			fmt.Errorf(
				"iterating project rows: %w", err,
			)
	}

	if f.Model != "" {
		ids := make([]string, 0, len(projectRows))
		for _, row := range projectRows {
			ids = append(ids, row.id)
		}
		counts, err := s.getAnalyticsFilteredMessageCounts(
			ctx, ids, f,
		)
		if err != nil {
			return analyticsdb.ProjectsAnalyticsResponse{}, err
		}
		for i := range projectRows {
			projectRows[i].messages = counts[projectRows[i].id]
		}
	}

	for _, row := range projectRows {
		pd, ok := projectMap[row.project]
		if !ok {
			pd = &projectData{
				name:   row.project,
				agents: make(map[string]int),
				days:   make(map[string]int),
			}
			projectMap[row.project] = pd
			projectOrder = append(projectOrder, row.project)
		}

		pd.sessions++
		pd.messages += row.messages
		pd.counts = append(pd.counts, row.messages)
		pd.agents[row.agent]++
		pd.days[row.date] += row.messages

		if pd.first == "" || row.date < pd.first {
			pd.first = row.date
		}
		if row.date > pd.last {
			pd.last = row.date
		}
	}

	projects := make(
		[]analyticsdb.ProjectAnalytics, 0, len(projectMap),
	)
	for _, name := range projectOrder {
		pd, ok := projectMap[name]
		if !ok || pd == nil {
			continue
		}
		sort.Ints(pd.counts)
		n := len(pd.counts)

		avg := 0.0
		if n > 0 {
			avg = math.Round(
				float64(pd.messages)/float64(n)*10,
			) / 10
		}

		trend := 0.0
		if len(pd.days) > 0 {
			trend = math.Round(
				float64(pd.messages)/
					float64(len(pd.days))*10,
			) / 10
		}

		projects = append(projects, analyticsdb.ProjectAnalytics{
			Name:           pd.name,
			Sessions:       pd.sessions,
			Messages:       pd.messages,
			FirstSession:   pd.first,
			LastSession:    pd.last,
			AvgMessages:    avg,
			MedianMessages: analyticsdb.MedianInt(pd.counts, n),
			Agents:         pd.agents,
			DailyTrend:     trend,
		})
	}

	sort.Slice(projects, func(i, j int) bool {
		return projects[i].Messages > projects[j].Messages
	})

	return analyticsdb.ProjectsAnalyticsResponse{
		Projects: projects,
	}, nil
}

// --- Hour-of-Week ---

// GetAnalyticsHourOfWeek returns message counts bucketed by
// day-of-week and hour-of-day.
func (s *Store) GetAnalyticsHourOfWeek(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.HourOfWeekResponse, error) {
	if strings.TrimSpace(f.Model) != "" {
		return s.getAnalyticsHourOfWeekFilteredByModel(ctx, f)
	}
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhereWithDate(
		f, pgDateColS, pb, true, "s.id", s.sessionDialect(),
	)
	preds := []string{where, "m.timestamp IS NOT NULL"}

	query := `SELECT ` + pgDateColS + `,
		TO_CHAR(m.timestamp AT TIME ZONE 'UTC',
			'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM sessions s
		JOIN messages m ON m.session_id = s.id
		WHERE ` + strings.Join(preds, " AND ")

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return analyticsdb.HourOfWeekResponse{},
			fmt.Errorf(
				"querying hour-of-week: %w", err,
			)
	}
	defer rows.Close()

	var grid [7][24]int

	for rows.Next() {
		var sessTS *time.Time
		var msgTS string
		if err := rows.Scan(&sessTS, &msgTS); err != nil {
			return analyticsdb.HourOfWeekResponse{},
				fmt.Errorf(
					"scanning hour-of-week row: %w",
					err,
				)
		}
		sessDate := db.LocalDate(scanDateCol(sessTS), loc)
		if !db.InDateRange(sessDate, f.From, f.To) {
			continue
		}
		t, ok := db.LocalTime(msgTS, loc)
		if !ok {
			continue
		}
		dow := (int(t.Weekday()) + 6) % 7
		grid[dow][t.Hour()]++
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.HourOfWeekResponse{},
			fmt.Errorf(
				"iterating hour-of-week rows: %w", err,
			)
	}

	return analyticsdb.HourOfWeekResponseFromGrid(grid), nil
}

// getAnalyticsHourOfWeekFilteredByModel buckets model-scoped messages by
// day-of-week and hour. It pairs empty-model user turns with their
// selected-model assistant via the shared scope reducer, so those turns appear
// in the heatmap consistently with the summary, activity, velocity, and trends
// panels. The heatmap is the control that sets the day/hour filter, so it
// clears DayOfWeek/Hour before scoping to keep showing the full grid, matching
// the no-model path.
// analyticsModelCandidateSessionIDs returns the date-filtered, model-scoped
// session IDs that feed the shared message-scope reducer. The day/hour filter
// is intentionally not applied here: callers that need it let the reducer apply
// it (so paired empty-model user turns are kept), while the hour-of-week
// heatmap clears it to show the full grid.
func (s *Store) analyticsModelCandidateSessionIDs(
	ctx context.Context, f db.AnalyticsFilter,
) ([]string, error) {
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhereWithDate(
		f, pgDateCol, pb, true, "id", s.sessionDialect(),
	)

	rows, err := s.pg.QueryContext(ctx, `SELECT id, `+pgDateCol+`
		FROM sessions
		WHERE `+where, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("querying model candidate sessions: %w", err)
	}
	defer rows.Close()

	ids := make([]string, 0)
	for rows.Next() {
		var id string
		var ts *time.Time
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, fmt.Errorf("scanning model candidate session: %w", err)
		}
		if !db.InDateRange(db.LocalDate(scanDateCol(ts), loc), f.From, f.To) {
			continue
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating model candidate sessions: %w", err)
	}
	return ids, nil
}

func (s *Store) getAnalyticsHourOfWeekFilteredByModel(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.HourOfWeekResponse, error) {
	sessionIDs, err := s.analyticsModelCandidateSessionIDs(ctx, f)
	if err != nil {
		return analyticsdb.HourOfWeekResponse{}, err
	}

	scopeFilter := f
	scopeFilter.DayOfWeek = nil
	scopeFilter.Hour = nil
	scope, err := s.resolveAnalyticsMessageScope(
		ctx, sessionIDs, scopeFilter, false,
	)
	if err != nil {
		return analyticsdb.HourOfWeekResponse{}, err
	}

	var grid [7][24]int
	for _, msgs := range scope {
		for _, m := range msgs {
			if !m.HasLocalTime {
				continue
			}
			dow := (int(m.LocalTime.Weekday()) + 6) % 7
			grid[dow][m.LocalTime.Hour()]++
		}
	}

	return analyticsdb.HourOfWeekResponseFromGrid(grid), nil
}

// --- Session Shape ---

// GetAnalyticsSessionShape returns distribution histograms
// for session length, duration, and autonomy ratio.
func (s *Store) GetAnalyticsSessionShape(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.SessionShapeResponse, error) {
	loc := analyticsLocation(f)
	modelFilter := strings.TrimSpace(f.Model) != ""
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())

	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.SessionShapeResponse{}, err
		}
	}

	query := `SELECT ` + pgDateCol + `,
		EXTRACT(EPOCH FROM ended_at - started_at)
			AS duration_sec,
		message_count, id FROM sessions WHERE ` + where

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return analyticsdb.SessionShapeResponse{},
			fmt.Errorf(
				"querying session shape: %w", err,
			)
	}
	defer rows.Close()

	lengthCounts := make(map[string]int)
	durationCounts := make(map[string]int)
	var sessionIDs []string
	totalCount := 0

	for rows.Next() {
		var tsVal *time.Time
		var durationSec *float64
		var mc int
		var id string
		if err := rows.Scan(
			&tsVal, &durationSec, &mc, &id,
		); err != nil {
			return analyticsdb.SessionShapeResponse{},
				fmt.Errorf(
					"scanning session shape row: %w",
					err,
				)
		}
		date := db.LocalDate(scanDateCol(tsVal), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[id] {
			continue
		}

		totalCount++
		if !modelFilter {
			lengthCounts[analyticsdb.LengthBucket(mc)]++
		}
		sessionIDs = append(sessionIDs, id)

		if durationSec != nil && *durationSec >= 0 {
			mins := *durationSec / 60.0
			durationCounts[analyticsdb.DurationBucket(mins)]++
		}
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.SessionShapeResponse{},
			fmt.Errorf(
				"iterating session shape rows: %w",
				err,
			)
	}

	autonomyCounts := make(map[string]int)
	if modelFilter && len(sessionIDs) > 0 {
		stats, err := s.getAnalyticsFilteredMessageStats(
			ctx, sessionIDs, f,
		)
		if err != nil {
			return analyticsdb.SessionShapeResponse{}, err
		}
		lengthCounts = make(map[string]int)
		seen := make(map[string]struct{}, len(sessionIDs))
		for _, sessionID := range sessionIDs {
			if _, ok := seen[sessionID]; ok {
				continue
			}
			seen[sessionID] = struct{}{}
			stat := stats[sessionID]
			lengthCounts[analyticsdb.LengthBucket(stat.Messages)]++
			if stat.UserMessages > 0 {
				ratio := float64(stat.ToolUseMessages) /
					float64(stat.UserMessages)
				autonomyCounts[analyticsdb.AutonomyBucket(ratio)]++
			}
		}
	} else if len(sessionIDs) > 0 {
		err := pgQueryChunked(sessionIDs,
			func(chunk []string) error {
				return s.queryAutonomyChunk(
					ctx, chunk, autonomyCounts,
				)
			})
		if err != nil {
			return analyticsdb.SessionShapeResponse{}, err
		}
	}

	return analyticsdb.SessionShapeResponse{
		Count:                totalCount,
		LengthDistribution:   analyticsdb.LengthDistributionBuckets(lengthCounts),
		DurationDistribution: analyticsdb.DurationDistributionBuckets(durationCounts),
		AutonomyDistribution: analyticsdb.AutonomyDistributionBuckets(autonomyCounts),
	}, nil
}

// queryAutonomyChunk queries autonomy stats for a chunk of
// session IDs.
func (s *Store) queryAutonomyChunk(
	ctx context.Context,
	chunk []string,
	counts map[string]int,
) error {
	pb := &paramBuilder{}
	ph := pgInPlaceholders(chunk, pb)
	q := `SELECT session_id,
		SUM(CASE WHEN role='user' AND is_system=false
			AND source_subtype <> 'tool_result'
			THEN 1 ELSE 0 END),
		SUM(CASE WHEN role='assistant'
			AND has_tool_use=true THEN 1 ELSE 0 END)
		FROM messages
		WHERE session_id IN ` + ph + `
		GROUP BY session_id`

	rows, err := s.pg.QueryContext(ctx, q, pb.args...)
	if err != nil {
		return fmt.Errorf("querying autonomy: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var sid string
		var userCount, toolCount int
		if err := rows.Scan(
			&sid, &userCount, &toolCount,
		); err != nil {
			return fmt.Errorf(
				"scanning autonomy row: %w", err,
			)
		}
		if userCount > 0 {
			ratio := float64(toolCount) /
				float64(userCount)
			counts[analyticsdb.AutonomyBucket(ratio)]++
		}
	}
	return rows.Err()
}

// --- Tools ---

// pgAnalyticsZone returns the IANA zone PostgreSQL uses to localize
// analytics call timestamps. "Local" resolves through the shared
// timeutil.LocalTimezoneOrUTC helper; unknown names fall back to UTC.
func pgAnalyticsZone(f db.AnalyticsFilter) string {
	if f.Timezone == "Local" {
		return timeutil.LocalTimezoneOrUTC()
	}
	zone, err := db.NormalizeSessionTimezone(f.Timezone)
	if err != nil {
		return "UTC"
	}
	return zone
}

// pgAnalyticsCallsSQL renders the filtered sessions and their per-call
// facts shared by the tool and skill aggregates. Each call keeps its
// owning session so distinct-session counts stay exact. A call's time is
// its message timestamp, or the session start when the message has none;
// local_at is that time in the requested zone. sessionCols and callCols
// add panel-specific columns and callPreds add panel-specific predicates.
//
// analytics_sessions is MATERIALIZED so PostgreSQL filters sessions
// before it touches tool_calls and messages. pgx caches prepared
// statements per connection. After five executions PostgreSQL may switch
// to a generic plan. With an inlined CTE, that plan joins every tool call
// to every message before it applies a narrow project filter.
func pgAnalyticsCallsSQL(
	dialect db.QueryDialect,
	f db.AnalyticsFilter, pb *paramBuilder,
	sessionCols, callCols string, callPreds ...string,
) string {
	where := buildAnalyticsWhereWithoutDate(f, pb, dialect)
	if pred := pgAnalyticsToolSessionWindow(f, pb); pred != "" {
		where += " AND " + pred
	}
	preds := appendPGAnalyticsCSVFilter(callPreds, "m.model", f.Model, pb)
	if pred := pgAnalyticsMessageWindow(f, "m.timestamp", pb); pred != "" {
		preds = append(preds, pred)
	}
	callWhere := "\n\t\tWHERE " + strings.Join(append(preds, db.NotWithdrawnSQL("m")), " AND ")
	return `WITH analytics_sessions AS MATERIALIZED (
		SELECT id, ` + pgDateCol + ` AS session_at` + sessionCols + `
		FROM sessions WHERE ` + where + `
	),
	analytics_calls AS (
		SELECT tc.session_id` + callCols + `,
			COALESCE(m.timestamp, s.session_at) AS used_at,
			COALESCE(m.timestamp, s.session_at)
				AT TIME ZONE ` + pb.add(pgAnalyticsZone(f)) + `::text AS local_at
		FROM tool_calls tc
		JOIN analytics_sessions s ON s.id = tc.session_id` + analyticsToolMessageJoin + callWhere + `
	)`
}

// pgAnalyticsCallLocalWhere filters analytics_calls by the local date
// range and the hour/day-of-week filter, as ResolveSkillRowTime does. A
// call without any timestamp fails a lower bound and the hour/day-of-week
// filter but passes an upper bound. Bounds must be valid dates; callers
// validate them before they reach the store.
func pgAnalyticsCallLocalWhere(
	f db.AnalyticsFilter, pb *paramBuilder,
) string {
	preds := []string{"TRUE"}
	if f.From != "" {
		preds = append(preds, "local_at >= "+pb.add(f.From)+"::date")
	}
	if f.To != "" {
		preds = append(preds,
			"(local_at IS NULL OR local_at < "+pb.add(f.To)+"::date + 1)")
	}
	if f.DayOfWeek != nil {
		// ISODOW is Monday=1; the filter is Monday=0.
		preds = append(preds,
			"EXTRACT(ISODOW FROM local_at) = "+pb.add(*f.DayOfWeek+1)+"::int")
	}
	if f.Hour != nil {
		preds = append(preds,
			"EXTRACT(HOUR FROM local_at) = "+pb.add(*f.Hour)+"::int")
	}
	return strings.Join(preds, " AND ")
}

// pgScanLocalDate formats a scanned local DATE column, or returns ""
// when the call had no timestamp.
func pgScanLocalDate(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}

// GetAnalyticsTools returns tool usage analytics. PostgreSQL joins the
// filtered sessions to their tool calls and returns one row per session,
// category, tool name, and local date; BuildToolsAnalytics forms the
// weekly trend from those dates.
func (s *Store) GetAnalyticsTools(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.ToolsAnalyticsResponse, error) {
	f.IncludeSubagents = true
	return keptAnalytics(ctx, s, "tools", f, s.loadAnalyticsTools)
}

func (s *Store) loadAnalyticsTools(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.ToolsAnalyticsResponse, error) {
	rows, err := s.analyticsToolRows(ctx, f)
	return analyticsdb.BuildToolsAnalytics(rows), err
}

func (s *Store) analyticsToolRows(
	ctx context.Context, f db.AnalyticsFilter,
) ([]analyticsdb.ToolAnalyticsRow, error) {
	pb := &paramBuilder{}
	predicates := analyticsdb.ToolSelectionPredicates("tc", "s.quality_signal_version", f, func(value string) string { return pb.add(value) })
	q := pgAnalyticsCallsSQL(s.sessionDialect(), f, pb, ", agent, project, quality_signal_version",
		`, tc.category, tc.message_ordinal, tc.call_index, tc.tool_use_id,
			TRIM(tc.tool_name) AS tool_name, m.ordinal, s.quality_signal_version, tc.observed_outcome, tc.observed_repeat, tc.sequence_ending`, predicates...) + `,
	tool_totals (session_id, category, tool_name, local_date, call_count, ordinal,
		analyzed, known_outcome, empty_calls, repeated, recovered, abandoned, open, unknown) AS (
		SELECT session_id COLLATE "C", category COLLATE "C", tool_name COLLATE "C",
			local_at::date, ` + fmt.Sprintf(analyticsdb.ToolCallCountSQL, "analytics_calls", `message_ordinal::text COLLATE "C"`, "regexp_replace(tool_use_id, '#[0-9]+$', '')", "call_index") + `, MIN(ordinal)` + analyticsdb.ToolEffectivenessSQL("analytics_calls", "quality_signal_version") + `
		FROM analytics_calls
		WHERE ` + pgAnalyticsCallLocalWhere(f, pb) + `
		GROUP BY 1, 2, 3, 4
	)
	SELECT t.session_id, t.category, t.tool_name, s.agent, t.local_date, t.call_count,
		s.project, t.ordinal, t.analyzed, t.known_outcome, t.empty_calls, t.repeated,
		t.recovered, t.abandoned, t.open, t.unknown
	FROM tool_totals t JOIN analytics_sessions s ON s.id = t.session_id`

	rows, err := s.pg.QueryContext(ctx, q, pb.args...)
	if err != nil {
		return nil,
			fmt.Errorf("querying tool_calls: %w", err)
	}
	defer rows.Close()

	var toolRows []analyticsdb.ToolAnalyticsRow
	for rows.Next() {
		var row analyticsdb.ToolAnalyticsRow
		var date *time.Time
		if err := rows.Scan(
			append([]any{&row.SessionID, &row.Category, &row.ToolName, &row.Agent, &date, &row.Count, &row.Project, &row.Ordinal}, row.ScanTargets()...)...,
		); err != nil {
			return nil,
				fmt.Errorf("scanning tool_call: %w", err)
		}
		row.Date = pgScanLocalDate(date)
		toolRows = append(toolRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil,
			fmt.Errorf("iterating tool_calls: %w", err)
	}
	return toolRows, nil
}

// pgSkillsTrendGranularity maps a skills trend granularity to a
// date_trunc unit; empty or unknown values use week, as
// BuildSkillsAnalytics does.
func pgSkillsTrendGranularity(granularity string) string {
	switch granularity {
	case "day", "month":
		return granularity
	default:
		return "week"
	}
}

// GetAnalyticsSkills returns skill usage analytics. granularity picks
// the trend bucket size (day, week, or month); empty defaults to week.
// PostgreSQL returns one row per session, skill, and local trend bucket
// with the latest call time, so distinct sessions and last-used times
// stay exact without shipping individual calls.
func (s *Store) GetAnalyticsSkills(
	ctx context.Context, f db.AnalyticsFilter, granularity string,
) (analyticsdb.SkillsAnalyticsResponse, error) {
	f.IncludeSubagents = true
	direct := &paramBuilder{}
	where := buildAnalyticsWhereWithoutDate(f, direct, s.sessionDialect())
	skillRows, err := analyticsdb.DirectSkillAnalytics(ctx, s.pg, f, "SELECT id, "+pgDateCol+" AS ts, agent, project FROM sessions WHERE "+where, direct.args)
	if err != nil {
		return analyticsdb.SkillsAnalyticsResponse{}, err
	}
	pb := &paramBuilder{}
	q := pgAnalyticsCallsSQL(s.sessionDialect(), f, pb, ", agent, project",
		`, TRIM(tc.skill_name) AS skill_name, s.agent, s.project`,
		"TRIM(tc.skill_name) != ''") + `
	SELECT session_id, skill_name, agent, project,
		date_trunc(` + pb.add(pgSkillsTrendGranularity(granularity)) + `::text,
			local_at)::date AS bucket,
		MAX(used_at), COUNT(*)
	FROM analytics_calls
	WHERE ` + pgAnalyticsCallLocalWhere(f, pb) + `
	GROUP BY session_id, skill_name, agent, project, bucket`

	rows, err := s.pg.QueryContext(ctx, q, pb.args...)
	if err != nil {
		return analyticsdb.SkillsAnalyticsResponse{},
			fmt.Errorf("querying skill tool_calls: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var row analyticsdb.SkillAnalyticsRow
		var bucket, lastUsed *time.Time
		if err := rows.Scan(
			&row.SessionID, &row.SkillName, &row.Agent, &row.Project,
			&bucket, &lastUsed, &row.Count,
		); err != nil {
			return analyticsdb.SkillsAnalyticsResponse{},
				fmt.Errorf("scanning skill tool_call: %w", err)
		}
		row.Date = pgScanLocalDate(bucket)
		row.LastUsedAt = scanDateCol(lastUsed)
		skillRows = append(skillRows, row)
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.SkillsAnalyticsResponse{},
			fmt.Errorf("iterating skill tool_calls: %w", err)
	}
	return analyticsdb.BuildSkillsAnalytics(
		skillRows, f.From, f.To, granularity,
	), nil
}

// --- Velocity ---

// velocityMsg holds per-message data needed for velocity.
type velocityMsg struct {
	role          string
	ts            time.Time
	valid         bool
	contentLength int
}

// queryVelocityMsgs fetches messages for a chunk of session
// IDs and appends them to sessionMsgs.
func (s *Store) queryVelocityMsgs(
	ctx context.Context,
	chunk []string,
	loc *time.Location,
	sessionMsgs map[string][]velocityMsg,
) error {
	pb := &paramBuilder{}
	ph := pgInPlaceholders(chunk, pb)
	q := `SELECT session_id, ordinal, role,
		timestamp, ` + db.VelocityCharsSQL + `
		FROM messages
		WHERE ` + db.ExcludeClaudeHooksSQL("source_subtype") + ` AND session_id IN ` + ph + `
			AND NOT (role = 'assistant' AND is_system AND content_length = 0)
		ORDER BY session_id, ordinal`

	rows, err := s.pg.QueryContext(ctx, q, pb.args...)
	if err != nil {
		return fmt.Errorf(
			"querying velocity messages: %w", err,
		)
	}
	defer rows.Close()

	for rows.Next() {
		var sid string
		var ordinal int
		var role string
		var ts *time.Time
		var cl int
		if err := rows.Scan(
			&sid, &ordinal, &role, &ts, &cl,
		); err != nil {
			return fmt.Errorf(
				"scanning velocity msg: %w", err,
			)
		}
		t := time.Time{}
		ok := false
		if ts != nil {
			t = ts.In(loc)
			ok = true
		}
		sessionMsgs[sid] = append(sessionMsgs[sid],
			velocityMsg{
				role: role, ts: t, valid: ok,
				contentLength: cl,
			})
	}
	return rows.Err()
}

func (s *Store) getAnalyticsVelocityMessages(
	ctx context.Context,
	sessionIDs []string,
	f db.AnalyticsFilter,
) (map[string][]velocityMsg, error) {
	sessionMsgs := make(map[string][]velocityMsg, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return sessionMsgs, nil
	}

	loc := analyticsLocation(f)
	if strings.TrimSpace(f.Model) == "" {
		err := pgQueryChunked(sessionIDs, func(chunk []string) error {
			return s.queryVelocityMsgs(ctx, chunk, loc, sessionMsgs)
		})
		return sessionMsgs, err
	}

	scope, err := s.readMessageScope(ctx, sessionIDs, f, false, db.VelocityCharsSQL)
	if err != nil {
		return nil, err
	}
	if scope != nil {
		for sid, timings := range scope.TimingBySession() {
			for _, t := range timings {
				sessionMsgs[sid] = append(sessionMsgs[sid], velocityMsg{
					role: t.Role, ts: t.Time, valid: t.Valid,
					contentLength: t.ContentLength,
				})
			}
		}
	}

	return sessionMsgs, nil
}

// velocityAccumulator collects raw values for a velocity
// group.
type velocityAccumulator struct {
	turnCycles     []float64
	firstResponses []float64
	totalMsgs      int
	totalChars     int
	totalToolCalls int
	activeMinutes  float64
	sessions       int
}

func (a *velocityAccumulator) computeOverview() analyticsdb.VelocityOverview {
	sort.Float64s(a.turnCycles)
	sort.Float64s(a.firstResponses)

	var v analyticsdb.VelocityOverview
	v.TurnCycleSec = analyticsdb.Percentiles{
		P50: math.Round(
			analyticsdb.PercentileFloat(a.turnCycles, 0.5)*10) / 10,
		P90: math.Round(
			analyticsdb.PercentileFloat(a.turnCycles, 0.9)*10) / 10,
	}
	v.FirstResponseSec = analyticsdb.Percentiles{
		P50: math.Round(
			analyticsdb.PercentileFloat(
				a.firstResponses, 0.5)*10) / 10,
		P90: math.Round(
			analyticsdb.PercentileFloat(
				a.firstResponses, 0.9)*10) / 10,
	}
	if a.activeMinutes > 0 {
		v.MsgsPerActiveMin = math.Round(
			float64(a.totalMsgs)/
				a.activeMinutes*10) / 10
		v.CharsPerActiveMin = math.Round(
			float64(a.totalChars)/
				a.activeMinutes*10) / 10
		v.ToolCallsPerActiveMin = math.Round(
			float64(a.totalToolCalls)/
				a.activeMinutes*10) / 10
	}
	return v
}

// GetAnalyticsVelocity computes turn cycle, first response,
// and throughput metrics.
func (s *Store) GetAnalyticsVelocity(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.VelocityResponse, error) {
	return keptAnalytics(ctx, s, "velocity", f, s.loadAnalyticsVelocity)
}

func (s *Store) loadAnalyticsVelocity(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.VelocityResponse, error) {
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())

	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.VelocityResponse{}, err
		}
	}

	sessQuery := `SELECT id, ` + pgDateCol + `, agent,
		message_count FROM sessions WHERE ` + where

	sessRows, err := s.pg.QueryContext(
		ctx, sessQuery, pb.args...,
	)
	if err != nil {
		return analyticsdb.VelocityResponse{},
			fmt.Errorf(
				"querying velocity sessions: %w", err,
			)
	}
	defer sessRows.Close()

	type sessInfo struct {
		agent string
		mc    int
	}
	sessionMap := make(map[string]sessInfo)
	var sessionIDs []string

	for sessRows.Next() {
		var id, agent string
		var ts *time.Time
		var mc int
		if err := sessRows.Scan(
			&id, &ts, &agent, &mc,
		); err != nil {
			return analyticsdb.VelocityResponse{},
				fmt.Errorf(
					"scanning velocity session: %w",
					err,
				)
		}
		date := db.LocalDate(scanDateCol(ts), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[id] {
			continue
		}
		sessionMap[id] = sessInfo{agent: agent, mc: mc}
		sessionIDs = append(sessionIDs, id)
	}
	if err := sessRows.Err(); err != nil {
		return analyticsdb.VelocityResponse{},
			fmt.Errorf(
				"iterating velocity sessions: %w", err,
			)
	}

	if len(sessionIDs) == 0 {
		return analyticsdb.VelocityResponse{
			ByAgent:      []analyticsdb.VelocityBreakdown{},
			ByComplexity: []analyticsdb.VelocityBreakdown{},
		}, nil
	}
	if strings.TrimSpace(f.Model) != "" {
		stats, err := s.getAnalyticsFilteredMessageStats(
			ctx, sessionIDs, f,
		)
		if err != nil {
			return analyticsdb.VelocityResponse{}, err
		}
		for _, sid := range sessionIDs {
			info := sessionMap[sid]
			info.mc = stats[sid].Messages
			sessionMap[sid] = info
		}
	}

	sessionMsgs, err := s.getAnalyticsVelocityMessages(
		ctx, sessionIDs, f,
	)
	if err != nil {
		return analyticsdb.VelocityResponse{}, err
	}

	var toolCountMap map[string]int
	if strings.TrimSpace(f.Model) != "" {
		toolCountMap, err = s.getModelScopedToolCallCounts(
			ctx, sessionIDs, f,
		)
		if err != nil {
			return analyticsdb.VelocityResponse{}, err
		}
	} else {
		toolCountMap = make(map[string]int)
		err = pgQueryChunked(sessionIDs,
			func(chunk []string) error {
				chunkPB := &paramBuilder{}
				ph := pgInPlaceholders(chunk, chunkPB)
				q := `SELECT tc.session_id, ` + pgToolCallCount + `
					FROM tool_calls tc` + analyticsToolMessageJoin + `
					WHERE ` + db.NotWithdrawnSQL("m") + ` AND tc.session_id IN ` + ph + `
					GROUP BY tc.session_id`
				rows, qErr := s.pg.QueryContext(
					ctx, q, chunkPB.args...,
				)
				if qErr != nil {
					return fmt.Errorf(
						"querying velocity tool_calls: %w",
						qErr,
					)
				}
				defer rows.Close()
				for rows.Next() {
					var sid string
					var count int
					if err := rows.Scan(
						&sid, &count,
					); err != nil {
						return fmt.Errorf(
							"scanning velocity tool_call: %w",
							err,
						)
					}
					toolCountMap[sid] = count
				}
				return rows.Err()
			})
		if err != nil {
			return analyticsdb.VelocityResponse{}, err
		}
	}

	overall := &velocityAccumulator{}
	byAgent := make(map[string]*velocityAccumulator)
	byComplexity := make(map[string]*velocityAccumulator)

	const maxCycleSec = 1800.0
	// Shared with the Top Sessions "active duration" SQL so the two
	// "active" definitions stay in lockstep.
	const maxGapSec = db.ActiveGapCapSec

	for _, sid := range sessionIDs {
		info := sessionMap[sid]
		msgs := sessionMsgs[sid]
		if len(msgs) < 2 {
			continue
		}

		agentKey := info.agent
		compKey := analyticsdb.ComplexityBucket(info.mc)

		if byAgent[agentKey] == nil {
			byAgent[agentKey] = &velocityAccumulator{}
		}
		if byComplexity[compKey] == nil {
			byComplexity[compKey] = &velocityAccumulator{}
		}

		accums := []*velocityAccumulator{
			overall,
			byAgent[agentKey],
			byComplexity[compKey],
		}

		for _, a := range accums {
			a.sessions++
		}

		// Attached output rows do not break a user-to-assistant turn.
		var last velocityMsg
		for _, cur := range msgs {
			if cur.role == "tool" {
				continue
			}
			prev := last
			last = cur
			if !prev.valid || !cur.valid {
				continue
			}
			if prev.role == "user" &&
				cur.role == "assistant" {
				delta := cur.ts.Sub(prev.ts).Seconds()
				if delta > 0 && delta <= maxCycleSec {
					for _, a := range accums {
						a.turnCycles = append(
							a.turnCycles, delta,
						)
					}
				}
			}
		}

		var firstUser, firstAsst *velocityMsg
		firstUserIdx := -1
		for i := range msgs {
			if msgs[i].role == "user" && msgs[i].valid {
				firstUser = &msgs[i]
				firstUserIdx = i
				break
			}
		}
		if firstUserIdx >= 0 {
			for i := firstUserIdx + 1; i < len(msgs); i++ {
				if msgs[i].role == "assistant" &&
					msgs[i].valid {
					firstAsst = &msgs[i]
					break
				}
			}
		}
		if info.agent != "gemini-apps" && firstUser != nil && firstAsst != nil {
			delta := firstAsst.ts.Sub(
				firstUser.ts,
			).Seconds()
			if delta < 0 {
				delta = 0
			}
			for _, a := range accums {
				a.firstResponses = append(
					a.firstResponses, delta,
				)
			}
		}

		activeSec := 0.0
		asstChars := 0
		for i, m := range msgs {
			if m.role == "assistant" {
				asstChars += m.contentLength
			}
			if i > 0 && msgs[i-1].valid && m.valid {
				gap := m.ts.Sub(
					msgs[i-1].ts,
				).Seconds()
				if gap > 0 {
					if gap > maxGapSec {
						gap = maxGapSec
					}
					activeSec += gap
				}
			}
		}
		activeMins := activeSec / 60.0
		if activeMins > 0 {
			tc := toolCountMap[sid]
			for _, a := range accums {
				a.totalMsgs += len(msgs)
				a.totalChars += asstChars
				a.totalToolCalls += tc
				a.activeMinutes += activeMins
			}
		}
	}

	resp := analyticsdb.VelocityResponse{
		Overall: overall.computeOverview(),
	}

	agentKeys := make([]string, 0, len(byAgent))
	for k := range byAgent {
		agentKeys = append(agentKeys, k)
	}
	sort.Strings(agentKeys)
	resp.ByAgent = make(
		[]analyticsdb.VelocityBreakdown, 0, len(agentKeys),
	)
	for _, k := range agentKeys {
		a, ok := byAgent[k]
		if !ok || a == nil {
			continue
		}
		resp.ByAgent = append(resp.ByAgent,
			analyticsdb.VelocityBreakdown{
				Label:    k,
				Sessions: a.sessions,
				Overview: a.computeOverview(),
			})
	}

	compOrder := map[string]int{
		"1-15": 0, "16-60": 1, "61+": 2,
	}
	compKeys := make([]string, 0, len(byComplexity))
	for k := range byComplexity {
		compKeys = append(compKeys, k)
	}
	sort.Slice(compKeys, func(i, j int) bool {
		return compOrder[compKeys[i]] <
			compOrder[compKeys[j]]
	})
	resp.ByComplexity = make(
		[]analyticsdb.VelocityBreakdown, 0, len(compKeys),
	)
	for _, k := range compKeys {
		a, ok := byComplexity[k]
		if !ok || a == nil {
			continue
		}
		resp.ByComplexity = append(resp.ByComplexity,
			analyticsdb.VelocityBreakdown{
				Label:    k,
				Sessions: a.sessions,
				Overview: a.computeOverview(),
			})
	}

	return resp, nil
}

// --- Top Sessions ---

// GetAnalyticsTopSessions returns the top 10 sessions by the
// given metric.
func (s *Store) GetAnalyticsTopSessions(
	ctx context.Context, f db.AnalyticsFilter,
	metric string,
) (analyticsdb.TopSessionsResponse, error) {
	if metric == "" {
		metric = "messages"
	}
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())

	scoped := strings.TrimSpace(f.Model) != ""
	var timeIDs map[string]bool
	if f.HasTimeFilter() && !scoped {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return analyticsdb.TopSessionsResponse{}, err
		}
	}

	needsGoSort := metric == "duration"
	orderExpr := "message_count DESC, id ASC"
	switch metric {
	case "output_tokens":
		if !scoped {
			where += " AND has_total_output_tokens = TRUE"
		}
		orderExpr = "total_output_tokens DESC, id ASC"
	case "duration":
		where += " AND started_at IS NOT NULL" +
			" AND ended_at IS NOT NULL" +
			" AND ended_at >= started_at"
	default:
		metric = "messages"
	}

	limitClause := " LIMIT 1000"
	if f.HasTimeFilter() || needsGoSort || scoped {
		limitClause = ""
	}
	activeDurationSelectExpr := "0.0"
	if !scoped {
		activeDurationSelectExpr = fmt.Sprintf(`COALESCE(
		  (
			SELECT COALESCE(SUM(
				CASE
					WHEN inner2.delta_ms <= 0 THEN 0
					WHEN inner2.delta_ms > %[1]d THEN %[1]d
					ELSE inner2.delta_ms
				END), 0) / 60000.0
			FROM (
				SELECT CAST(
					EXTRACT(EPOCH FROM (
						LEAD(m2.timestamp) OVER (ORDER BY m2.ordinal)
						- m2.timestamp
					)) * 1000
				AS BIGINT) AS delta_ms
				FROM messages m2
				WHERE m2.session_id = sessions.id
					AND %[2]s
			) inner2
		), 0)`, analyticsdb.ActiveGapCapMs, db.ExcludeClaudeHooksSQL("m2.source_subtype"))
	}

	query := `SELECT id, ` + pgDateCol + `, project,
		first_message,
		COALESCE(display_name, session_name) AS display_name,
		message_count, total_output_tokens,
		COALESCE(EXTRACT(EPOCH FROM ended_at - started_at), 0)
			AS duration_sec,
		` + activeDurationSelectExpr + ` AS active_duration_min,
		started_at, ended_at,
		termination_status
		FROM sessions WHERE ` + where +
		` ORDER BY ` + orderExpr + limitClause

	rows, err := s.pg.QueryContext(
		ctx, query, pb.args...,
	)
	if err != nil {
		return analyticsdb.TopSessionsResponse{},
			fmt.Errorf(
				"querying top sessions: %w", err,
			)
	}
	defer rows.Close()

	sessions := []analyticsdb.TopSession{}
	for rows.Next() {
		var id, project string
		var ts *time.Time
		var startedAt, endedAt *time.Time
		var firstMsg, displayName, termStatus *string
		var mc, outputTokens int
		var durationSec, activeDurationMin float64
		if err := rows.Scan(
			&id, &ts, &project, &firstMsg,
			&displayName, &mc, &outputTokens,
			&durationSec, &activeDurationMin, &startedAt, &endedAt,
			&termStatus,
		); err != nil {
			return analyticsdb.TopSessionsResponse{},
				fmt.Errorf(
					"scanning top session: %w", err,
				)
		}
		date := db.LocalDate(scanDateCol(ts), loc)
		if !db.InDateRange(date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[id] {
			continue
		}
		durMin := durationSec / 60.0
		var startedStr, endedStr *string
		if startedAt != nil {
			s := FormatISO8601(*startedAt)
			startedStr = &s
		}
		if endedAt != nil {
			s := FormatISO8601(*endedAt)
			endedStr = &s
		}
		sessions = append(sessions, analyticsdb.TopSession{
			ID:                id,
			Project:           project,
			FirstMessage:      firstMsg,
			DisplayName:       displayName,
			MessageCount:      mc,
			OutputTokens:      outputTokens,
			DurationMin:       durMin,
			ActiveDurationMin: activeDurationMin,
			StartedAt:         startedStr,
			EndedAt:           endedStr,
			TerminationStatus: termStatus,
		})
	}
	if err := rows.Err(); err != nil {
		return analyticsdb.TopSessionsResponse{},
			fmt.Errorf(
				"iterating top sessions: %w", err,
			)
	}

	if scoped {
		sessionIDs := make([]string, 0, len(sessions))
		for _, session := range sessions {
			sessionIDs = append(sessionIDs, session.ID)
		}
		scope, err := s.resolveAnalyticsMessageScope(ctx, sessionIDs, f, false)
		if err != nil {
			return analyticsdb.TopSessionsResponse{}, err
		}
		output, err := s.analyticsUsageOutput(ctx, scope, f)
		if err != nil {
			return analyticsdb.TopSessionsResponse{}, err
		}
		sessions = scope.RankTopSessions(sessions, metric, output)
	} else {
		sessions = rankTopSessions(sessions, needsGoSort)
	}
	return analyticsdb.TopSessionsResponse{
		Metric:   metric,
		Sessions: sessions,
	}, nil
}

// GetAnalyticsSignals returns aggregated session signal data.
// Mirrors the SQLite implementation: select per-session signal
// columns, apply analytics filters, then hand the rows to the
// shared analyticsdb.AggregateSignals so the response shape stays
// identical across stores. Signals stay session-scoped under a
// model filter (totals are session-level aggregates over sessions
// that used the model, not re-attributed per model); see the
// SQLite GetAnalyticsSignals for the rationale.
func (s *Store) GetAnalyticsSignals(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.SignalsAnalyticsResponse, error) {
	return s.keptSignals(ctx, f)
}

func (s *Store) loadAnalyticsSignals(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.SignalsAnalyticsResponse, error) {
	return s.loadAnalyticsSignalsWithMode(ctx, f, false)
}

func (s *Store) loadAnalyticsSignalsWithMode(ctx context.Context, f db.AnalyticsFilter, shared bool) (analyticsdb.SignalsAnalyticsResponse, error) {
	versionColumn, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return analyticsdb.SignalsAnalyticsResponse{}, err
	}
	all, versions, err := s.signalRows(ctx, f, versionColumn)
	if err != nil {
		return analyticsdb.SignalsAnalyticsResponse{}, err
	}
	if err := s.populateFrustrationMarkers(ctx, all, versions, versionColumn, shared); err != nil {
		return analyticsdb.SignalsAnalyticsResponse{}, err
	}

	return analyticsdb.AggregateSignals(all), nil
}

func (s *Store) GetAnalyticsSignalSessions(
	ctx context.Context,
	f db.AnalyticsFilter,
	signal string,
	limit int,
) (analyticsdb.SignalSessionsResponse, error) {
	if analyticsdb.IsToolMetric(signal) {
		f.IncludeSubagents = true
		f.ToolMetric = signal
		rows, err := s.analyticsToolRows(ctx, f)
		if err != nil {
			return analyticsdb.SignalSessionsResponse{}, err
		}
		return analyticsdb.BuildToolMetricEvidence(rows, signal, f.ToolName, f.EvidenceOffset, limit), nil
	}
	if !analyticsdb.IsSupportedAnalyticsSignal(signal) {
		return analyticsdb.SignalSessionsResponse{},
			analyticsdb.ErrUnsupportedAnalyticsSignal
	}
	if limit <= 0 || limit > 20 {
		limit = 10
	}
	versionColumn, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return analyticsdb.SignalSessionsResponse{}, err
	}
	rows, versions, err := s.signalRows(ctx, f, versionColumn)
	if err != nil {
		return analyticsdb.SignalSessionsResponse{}, err
	}
	if err := s.populateFrustrationMarkers(ctx, rows, versions, versionColumn, false); err != nil {
		return analyticsdb.SignalSessionsResponse{}, err
	}
	candidates := analyticsdb.SignalCandidates(rows, signal, limit)
	messages, err := analyticsdb.LoadSignalMessages(ctx, candidates, f, signal, s.signalMessages, s.GetAllMessages)
	if err != nil {
		return analyticsdb.SignalSessionsResponse{}, err
	}
	return analyticsdb.SignalSessionsResponse{
		Signal:   signal,
		Sessions: analyticsdb.BuildSignalExamples(candidates, messages, signal),
	}, nil
}

func (s *Store) signalRows(
	ctx context.Context,
	f db.AnalyticsFilter,
	versionColumn string,
) ([]analyticsdb.SignalRow, map[string]string, error) {
	loc := analyticsLocation(f)
	pb := &paramBuilder{}
	where := buildAnalyticsWhere(f, pgDateCol, pb, s.sessionDialect())
	var timeIDs map[string]bool
	if f.HasTimeFilter() {
		var err error
		timeIDs, err = s.filteredSessionIDs(ctx, f)
		if err != nil {
			return nil, nil, err
		}
	}
	query := `SELECT id, agent, project, first_message, is_automated,
		` + pgDateCol + `,
		health_score, health_grade, outcome,
		outcome_confidence,
		tool_failure_signal_count, tool_retry_count,
		edit_churn_count, compaction_count,
		mid_task_compaction_count,
		context_pressure_max,
		quality_signal_version,
		short_prompt_count, unstructured_start,
		missing_success_criteria_count,
		missing_verification_count, duplicate_prompt_count,
		no_code_context_count, runaway_tool_loop_count, ` + frustrationSessionVersion(versionColumn) + `
		FROM sessions WHERE ` + where
	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"querying analytics signal rows: %w", err,
		)
	}
	defer rows.Close()
	var all []analyticsdb.SignalRow
	versions := make(map[string]string)
	for rows.Next() {
		r, version, err := scanPGSignalRow(rows, loc)
		if err != nil {
			return nil, nil, err
		}
		if !db.InDateRange(r.Date, f.From, f.To) {
			continue
		}
		if timeIDs != nil && !timeIDs[r.ID] {
			continue
		}
		all = append(all, r)
		versions[r.ID] = version
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf(
			"iterating analytics signal rows: %w", err,
		)
	}
	return all, versions, nil
}

func scanPGSignalRow(
	rows interface{ Scan(dest ...any) error },
	loc *time.Location,
) (analyticsdb.SignalRow, string, error) {
	var (
		r       analyticsdb.SignalRow
		ts      *time.Time
		version string
	)
	if err := rows.Scan(
		&r.ID, &r.Agent, &r.Project,
		&r.FirstMessage, &r.IsAutomated, &ts,
		&r.HealthScore, &r.HealthGrade,
		&r.Outcome, &r.OutcomeConfidence,
		&r.ToolFailureSignalCount,
		&r.ToolRetryCount, &r.EditChurnCount,
		&r.CompactionCount, &r.MidTaskCompactionCount,
		&r.ContextPressureMax,
		&r.QualitySignalVersion,
		&r.ShortPromptCount, &r.UnstructuredStart,
		&r.MissingSuccessCriteriaCount,
		&r.MissingVerificationCount,
		&r.DuplicatePromptCount,
		&r.NoCodeContextCount, &r.RunawayToolLoopCount, &version,
	); err != nil {
		return analyticsdb.SignalRow{}, "", fmt.Errorf(
			"scanning signal row: %w", err,
		)
	}
	r.Date = db.LocalDate(scanDateCol(ts), loc)
	return r, version, nil
}

func (s *Store) signalMessages(
	ctx context.Context,
	rows []analyticsdb.SignalRow,
	f db.AnalyticsFilter,
) (map[string][]analyticsdb.SignalMessage, error) {
	out := make(map[string][]analyticsdb.SignalMessage, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	if strings.TrimSpace(f.Model) != "" {
		rowsBySession, err := s.getAnalyticsModelScopedMessages(ctx, ids, f)
		if err != nil {
			return nil, err
		}
		for sessionID, scopedRows := range rowsBySession {
			for _, row := range scopedRows {
				out[sessionID] = append(out[sessionID], analyticsdb.SignalMessage{
					SessionID:     row.SessionID,
					Ordinal:       row.Ordinal,
					Role:          row.Role,
					SourceSubtype: row.SourceSubtype,
					Content:       row.Content,
					Timestamp:     row.Timestamp,
					IsSystem:      row.IsSystem,
					HasToolUse:    row.HasToolUse,
				})
			}
		}
		return out, nil
	}
	filterModels := db.CSVFilterValues(f.Model)
	err := pgQueryChunked(ids, func(chunk []string) error {
		pb := &paramBuilder{}
		placeholders := make([]string, 0, len(chunk))
		for _, id := range chunk {
			placeholders = append(placeholders, pb.add(id))
		}
		q := `SELECT session_id, ordinal, role, content,
					COALESCE(to_char(timestamp AT TIME ZONE 'UTC',
						'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), ''),
					is_system, has_tool_use, source_subtype
				FROM messages
				WHERE session_id IN (` + strings.Join(placeholders, ",") + `)`
		if len(filterModels) == 1 {
			q += ` AND model = ` + pb.add(filterModels[0])
		} else if len(filterModels) > 1 {
			modelPlaceholders := make([]string, 0, len(filterModels))
			for _, model := range filterModels {
				modelPlaceholders = append(
					modelPlaceholders,
					pb.add(model),
				)
			}
			q += ` AND model IN (` + strings.Join(modelPlaceholders, ",") + `)`
		}
		q += `
				ORDER BY session_id, ordinal`
		msgRows, err := s.pg.QueryContext(ctx, q, pb.args...)
		if err != nil {
			return fmt.Errorf(
				"querying signal messages: %w", err,
			)
		}
		defer msgRows.Close()
		for msgRows.Next() {
			var m analyticsdb.SignalMessage
			if err := msgRows.Scan(
				&m.SessionID, &m.Ordinal, &m.Role,
				&m.Content, &m.Timestamp,
				&m.IsSystem, &m.HasToolUse, &m.SourceSubtype,
			); err != nil {
				return fmt.Errorf(
					"scanning signal message: %w", err,
				)
			}
			out[m.SessionID] = append(out[m.SessionID], m)
		}
		if err := msgRows.Err(); err != nil {
			return fmt.Errorf(
				"iterating signal messages: %w", err,
			)
		}
		return nil
	})
	return out, err
}

func (s *Store) populateFrustrationMarkers(
	ctx context.Context,
	rows []analyticsdb.SignalRow,
	versions map[string]string,
	versionColumn string,
	shared bool,
) error {
	if rows == nil {
		return nil
	}
	memo := &s.runtimeState().frustrationMarkers
	generation := memo.Generation()
	idx := make(map[string]int, len(rows))
	ids := make([]string, 0, len(rows))
	for i := range rows {
		if count, hit := memo.Lookup(generation, rows[i].ID, versions[rows[i].ID]); hit {
			rows[i].FrustrationMarkerCount = count
			continue
		}
		idx[rows[i].ID] = i
		ids = append(ids, rows[i].ID)
	}
	if len(ids) == 0 {
		return nil
	}
	if s.DB() != nil && !s.hostedRelations {
		load := func(ids []string) []string {
			counts, err := s.loadStoredFrustrationCounts(ctx, ids, versions, versionColumn)
			if err != nil {
				log.Printf("loading frustration counts: %v", err)
			}
			remaining := ids[:0]
			for _, id := range ids {
				if count, ok := counts[id]; ok {
					rows[idx[id]].FrustrationMarkerCount = count
					memo.Store(generation, id, versions[id], count)
				} else {
					remaining = append(remaining, id)
				}
			}
			return remaining
		}
		completed := s.runtimeState().frustrationFill.completedCount()
		ids = load(ids)
		if len(ids) > 0 {
			joined, err := s.joinFrustrationFill(ctx, ids, completed, shared)
			if err != nil {
				return err
			}
			if joined {
				ids = load(ids)
			}
		}
		if len(ids) == 0 {
			return nil
		}
	}
	counts, scannedVersions, err := s.scanFrustrationCounts(ctx, ids, versionColumn)
	if err != nil {
		return err
	}
	for id, version := range scannedVersions {
		rows[idx[id]].FrustrationMarkerCount = counts[id]
		memo.Store(generation, id, version, counts[id])
	}
	if s.DB() != nil && !s.hostedRelations {
		s.storeFrustrationCountsForRead(scannedVersions, counts, versionColumn)
	}
	return nil
}

// rankTopSessions sorts sessions by active duration (if
// needsGoSort), truncates to top 10, and rounds duration fields.
func rankTopSessions(
	sessions []analyticsdb.TopSession, needsGoSort bool,
) []analyticsdb.TopSession {
	if sessions == nil {
		return []analyticsdb.TopSession{}
	}
	if needsGoSort && len(sessions) > 1 {
		sort.SliceStable(sessions, func(i, j int) bool {
			if sessions[i].ActiveDurationMin !=
				sessions[j].ActiveDurationMin {
				return sessions[i].ActiveDurationMin >
					sessions[j].ActiveDurationMin
			}
			return sessions[i].ID < sessions[j].ID
		})
	}
	if len(sessions) > 10 {
		sessions = sessions[:10]
	}
	for i := range sessions {
		sessions[i].DurationMin = math.Round(
			sessions[i].DurationMin*10) / 10
		sessions[i].ActiveDurationMin = math.Round(
			sessions[i].ActiveDurationMin*10) / 10
	}
	return sessions
}

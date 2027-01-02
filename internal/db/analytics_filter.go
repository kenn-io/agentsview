package db

import (
	"fmt"
	"strings"
	"time"
)

// MaxSQLVars is the maximum bind variables per IN clause to stay
// within SQLite's default SQLITE_MAX_VARIABLE_NUMBER (999).
const MaxSQLVars = 500

// AnalyticsDateIndexMaxWindow matches 90 days, the widest short range preset
// in the UI (frontend/src/lib/components/shared/rangeSelection.ts).
// Wider windows keep the scan plan to avoid fetching most rows in date-index order.
const AnalyticsDateIndexMaxWindow = 90 * 24 * time.Hour

// InPlaceholders binds string IDs with question-mark placeholders.
func InPlaceholders(ids []string) (string, []any) {
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	return "(" + strings.Join(ph, ",") + ")", args
}

// QueryChunked executes a callback for each chunk of IDs,
// splitting at MaxSQLVars to avoid SQLite bind-variable limits.
func QueryChunked(
	ids []string,
	fn func(chunk []string) error,
) error {
	return QueryChunkedSize(ids, MaxSQLVars, fn)
}

// QueryChunkedSize executes ID batches in order, stopping on the first error.
func QueryChunkedSize(
	ids []string,
	size int,
	fn func(chunk []string) error,
) error {
	for i := 0; i < len(ids); i += size {
		end := min(i+size, len(ids))
		if err := fn(ids[i:end]); err != nil {
			return err
		}
	}
	return nil
}

// AnalyticsFilter is the shared filter for all analytics queries.
type AnalyticsFilter struct {
	ToolCategory   string
	ToolName       string
	ToolMetric     string
	EvidenceOffset int
	From           string // ISO date YYYY-MM-DD, inclusive
	To             string // ISO date YYYY-MM-DD, inclusive
	Machine        string // optional machine filter
	Project        string // optional project filter
	ExcludeProject string
	// GitBranch is a BranchListSep-joined list of opaque (project, branch) tokens (EncodeBranchFilterToken).
	GitBranch        string
	Agent            string    // optional agent filter
	Model            string    // optional model filter
	Timezone         string    // IANA timezone for day bucketing
	DayOfWeek        *int      // nil = all, 0=Mon, 6=Sun (ISO)
	Hour             *int      // nil = all, 0-23
	WeekHours        WeekHours // empty = all
	MinUserMessages  int       // user_message_count >= N
	ExcludeOneShot   bool      // exclude sessions with user_message_count <= 1
	ExcludeAutomated bool      // exclude automated (roborev) sessions
	// ExcludeInteractive is the mirror of ExcludeAutomated: it keeps only
	// automated sessions. The two are never set together (that would match
	// nothing); the activity report uses them for its automation filter.
	ExcludeInteractive bool
	AutomatedScope     string // "", "human", "all", or "automated"
	ActiveSince        string // ISO timestamp cutoff
	Termination        string // "", "clean", or "unclean"
	// IncludeSubagents counts independent subagent work in totals and
	// their drilldowns. Leave it false for session distributions.
	IncludeSubagents bool
	// IncludeForks counts fork sessions (rewound conversation branches
	// split out by the claude and piebald parsers). Fork sessions hold
	// only their own branch's messages, never replayed copies, so their
	// usage is real spend; GetDailyUsage counts it via per-row dedup.
	// Set only by GetActivityReport so its cost totals match daily
	// usage. Aggregate analytics surfaces leave forks excluded so a
	// rewound branch does not count as an extra session.
	IncludeForks bool
}

// TrendsSessionFilter keeps session-level filters for Trends candidate selection.
func (f AnalyticsFilter) TrendsSessionFilter() AnalyticsFilter {
	f.From, f.To, f.Model = "", "", ""
	f.DayOfWeek, f.Hour, f.WeekHours = nil, nil, WeekHours{}
	return f
}

// RelationshipExclusionSQL returns the relationship_type predicate for
// analytics aggregation. The default excludes subagent and fork rows
// (matching the session list); IncludeSubagents and IncludeForks each
// lift one exclusion. Exported so the PostgreSQL and ClickHouse analytics
// builders apply the same rule.
func (f AnalyticsFilter) RelationshipExclusionSQL() string {
	return RelationshipExclusionSQL(f.IncludeSubagents, f.IncludeForks, "")
}

// RelationshipExclusionSQL is the single source of truth for the
// relationship_type analytics predicate, shared by the analytics
// builders (AnalyticsFilter) and the stats pipeline (StatsFilter).
// colPrefix qualifies the column for callers that alias the sessions
// table (e.g. "s."); pass "" for an unqualified column. Subagent and
// fork rows are excluded unless the corresponding include flag is set;
// with both set the predicate is a no-op so the clause stays composable.
func RelationshipExclusionSQL(includeSubagents, includeForks bool, colPrefix string) string {
	col := colPrefix + "relationship_type"
	switch {
	case includeSubagents && includeForks:
		return "1=1"
	case includeSubagents:
		return col + " NOT IN ('fork')"
	case includeForks:
		return col + " NOT IN ('subagent')"
	default:
		return col + " NOT IN ('subagent', 'fork')"
	}
}

func (f AnalyticsFilter) oneShotExclusionSQL(base, colPrefix string) string {
	if f.IncludeSubagents {
		return "(" + base + " OR " + colPrefix + "relationship_type = 'subagent')"
	}
	return base
}

// Location resolves the filter's timezone once per name, or returns UTC on
// error. Row-level helpers such as ResolveSkillRowTime call it for every row,
// and loading a location reads the zone database each time.
func (f AnalyticsFilter) Location() *time.Location {
	return LoadLocationOr(f.Timezone, time.UTC)
}

// utcRange returns UTC time bounds padded by ±14h to cover
// all possible timezone offsets. The WHERE clause uses these
// to leverage the started_at index. Empty From/To inputs
// collapse to wide-open sentinels so a zero AnalyticsFilter
// matches every session (mirrors the PG store).
func (f AnalyticsFilter) utcRange() (string, string) {
	const (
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

	// Skip ±14h padding on the sentinels to avoid pushing the
	// lower bound below year 1.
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

func (f AnalyticsFilter) MessageWindowBoundsUTC() (string, string) {
	from, to := f.utcRange()
	if f.From == "" {
		from = ""
	}
	if f.To == "" {
		to = ""
	} else if f.To == "9999-12-31" {
		to = ""
	} else if t, err := time.Parse(time.RFC3339, to); err == nil {
		to = t.Add(time.Second).Format(time.RFC3339)
	}
	return strings.TrimSuffix(from, "Z"), strings.TrimSuffix(to, "Z")
}

func AnalyticsMessageWindowPred(col, from, to string) (string, []any) {
	rangePred, args := AnalyticsMessageRangePred(col, from, to)
	if rangePred == "" {
		return "", nil
	}
	return "(" + col + " IS NULL OR " + col + " = '' OR strftime('%Y', " + col + ") IS NULL OR " + rangePred + ")", args
}

func AnalyticsMessageRangePred(col, from, to string) (string, []any) {
	var preds []string
	var args []any
	if from != "" {
		preds = append(preds, col+" >= ?")
		args = append(args, from)
	}
	if to != "" {
		preds = append(preds, col+" < ?")
		args = append(args, to)
	}
	if len(preds) == 0 {
		return "", nil
	}
	return "(" + strings.Join(preds, " AND ") + ")", args
}

func (f AnalyticsFilter) ToolSessionWindowSQL(dateCol, sessionID string, scanMessages bool) (string, []any) {
	from, to := f.MessageWindowBoundsUTC()
	sessionPred, args := AnalyticsMessageWindowPred(dateCol, from, to)
	if sessionPred == "" {
		return "", nil
	}
	// A message matches when its timestamp is in the window or cannot be
	// read. Keep the two cases separate so idx_messages_unparsed_timestamp
	// handles the unreadable rows without parsing every timestamp.
	rangePred, rangeArgs := AnalyticsMessageRangePred("wm.timestamp", from, to)
	matches := func(pred string) string {
		if scanMessages {
			// Read the covering index in order instead of seeking once per old session.
			return sessionID + " IN (SELECT DISTINCT wm.session_id FROM messages wm WHERE " + pred + ")"
		}
		return "EXISTS (SELECT 1 FROM messages wm WHERE wm.session_id = " + sessionID + " AND " + pred + ")"
	}
	return "(" + sessionPred + " OR " + matches(rangePred) + " OR " + matches(unparsedMessageTimestampSQL) + ")",
		append(args, rangeArgs...)
}

// unparsedMessageTimestampSQL matches the WHERE clause of
// idx_messages_unparsed_timestamp, which SQLite requires before it uses the
// partial index.
const unparsedMessageTimestampSQL = "(wm.timestamp IS NULL OR wm.timestamp = '' OR strftime('%Y', wm.timestamp) IS NULL)"

// BuildWhere returns a WHERE clause and args for common
// analytics filters.
func (f AnalyticsFilter) BuildWhere(
	dateCol string,
) (string, []any) {
	return f.BuildWhereWithDate(dateCol, true, "sessions.id")
}

// BuildWhereWithoutDate returns common analytics predicates
// without adding session date bounds. Callers that evaluate
// date windows against message timestamps should use this to
// avoid pre-filtering by the parent session timestamp.
func (f AnalyticsFilter) BuildWhereWithoutDate() (string, []any) {
	return f.BuildWhereWithDate("", false, "sessions.id")
}

// CSVFilterValues splits a comma-separated filter and drops blank entries.
func CSVFilterValues(raw string) []string {
	values := strings.Split(raw, ",")
	out := values[:0]
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (f AnalyticsFilter) BuildWhereWithDate(dateCol string, includeDate bool, sessionIDExpr string) (string, []any) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	var dates []string
	if includeDate {
		start, startErr := time.Parse(time.DateOnly, f.From)
		end, endErr := time.Parse(time.DateOnly, f.To)
		if startErr != nil || endErr != nil || end.Sub(start) > AnalyticsDateIndexMaxWindow {
			// Wide windows keep the scan plan instead of fetching rows through the date index.
			dateCol = "+" + dateCol
		}
		from, to := f.utcRange()
		dates = append(dates, dateCol+" >= "+b.Add(from), dateCol+" <= "+b.Add(to))
	}
	if sessionIDExpr == "" {
		sessionIDExpr = "sessions.id"
	}
	where := BuildAnalyticsWhere(f, b, "", sessionIDExpr, dates)
	return where, b.Args()
}

// NormalizeAutomatedScope resolves the explicit scope and legacy exclusion flag.
func NormalizeAutomatedScope(scope string, excludeAutomated bool) string {
	scope = strings.TrimSpace(scope)
	switch scope {
	case "human", "all", "automated":
		return scope
	}
	if excludeAutomated {
		return "human"
	}
	return "all"
}

// HasTimeFilter returns true when hour-of-day, day-of-week, or
// hour-of-week filtering is active.
func (f AnalyticsFilter) HasTimeFilter() bool {
	return f.DayOfWeek != nil || f.Hour != nil || f.WeekHours.Active()
}

// MatchesTimeFilter checks whether a local time matches the
// active hour and/or day-of-week filter.
func (f AnalyticsFilter) MatchesTimeFilter(
	t time.Time,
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
	return !f.WeekHours.Active() || f.WeekHours.Contains(t)
}

func (f AnalyticsFilter) CanUseSQLiteTimeSQL() bool {
	_, ok := f.SQLiteTimeModifier()
	return ok
}

func (f AnalyticsFilter) SQLiteTimeModifier() (string, bool) {
	if f.Timezone == "" || f.Timezone == "UTC" {
		return "", true
	}
	if f.From == "" || f.To == "" {
		return "", false
	}
	loc, err := time.LoadLocation(f.Timezone)
	if err != nil {
		return "", false
	}
	start, err := time.Parse("2006-01-02", f.From)
	if err != nil {
		return "", false
	}
	end, err := time.Parse("2006-01-02", f.To)
	if err != nil {
		return "", false
	}
	var offset *int
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		checks := []time.Time{
			time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc),
			time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 0, loc),
		}
		for _, local := range checks {
			_, current := local.Zone()
			if current%60 != 0 {
				return "", false
			}
			if offset == nil {
				v := current
				offset = &v
				continue
			}
			if *offset != current {
				return "", false
			}
		}
	}
	if offset == nil {
		return "", false
	}
	sign := "+"
	value := *offset
	if value < 0 {
		sign = "-"
		value = -value
	}
	return fmt.Sprintf("%s%02d:%02d", sign, value/3600, (value%3600)/60), true
}

// LocalTime parses a UTC timestamp string and converts it to the
// given location. Returns the local time and true on success.
func LocalTime(
	ts string, loc *time.Location,
) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05Z", ts)
		if err != nil {
			return time.Time{}, false
		}
	}
	return t.In(loc), true
}

// LocalDate converts a UTC timestamp string to a local date
// string (YYYY-MM-DD) in the given location.
func LocalDate(ts string, loc *time.Location) string {
	t, ok := LocalTime(ts, loc)
	if !ok {
		if len(ts) >= 10 {
			return ts[:10]
		}
		return ""
	}
	return t.Format("2006-01-02")
}

// InDateRange checks if a local date falls within [from, to].
// Empty bounds are treated as unbounded so callers can pass a
// zero AnalyticsFilter to get every session.
func InDateRange(date, from, to string) bool {
	if from != "" && date < from {
		return false
	}
	if to != "" && date > to {
		return false
	}
	return true
}

// ResolveSkillRowTime resolves the timestamp for a single skill call and
// applies the date and hour/day-of-week filters to it. The message
// timestamp is authoritative; the session timestamp is used only when the
// message has none. Because skill rows are bucketed by the call's own
// timestamp, the date/time filters must be applied here rather than to the
// owning session, so a session that started outside the range still
// contributes its in-range calls and drops its out-of-range ones.
//
// It returns the resolved timestamp, its local date, and whether the call
// passes the filters.
func (f AnalyticsFilter) ResolveSkillRowTime(
	messageTS, sessionTS string,
) (usedTS, date string, keep bool) {
	loc := f.Location()
	usedTS = messageTS
	if strings.TrimSpace(usedTS) == "" {
		usedTS = sessionTS
	}
	date = LocalDate(usedTS, loc)
	if !InDateRange(date, f.From, f.To) {
		return usedTS, date, false
	}
	if f.HasTimeFilter() {
		t, ok := LocalTime(usedTS, loc)
		if !ok || !f.MatchesTimeFilter(t) {
			return usedTS, date, false
		}
	}
	return usedTS, date, true
}

// Preserve the parser's byte total, which may exclude display markup.
// Correct separate reasoning only when its bytes contributed to that total.
const VelocityCharsSQL = `CASE WHEN role = 'assistant' THEN
	content_length - (octet_length(content) - length(content)) -
	CASE WHEN content_length = octet_length(content) + octet_length(thinking_text)
		THEN octet_length(thinking_text) - length(thinking_text) ELSE 0 END
	ELSE content_length END`

const ActiveGapCapSec = 300.0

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
		WeekHours: f.WeekHours,
	}
}

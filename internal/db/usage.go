package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/timeutil"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// CopilotReportedCostSource identifies the authoritative cumulative cost
// reported by Copilot CLI or Cline for the whole session.
const CopilotReportedCostSource = "copilot-reported"

// ReportedCostForPricing returns the reported cost that prices a usage row.
// It drops a harness-recorded cost (usagefacts.CostStatusRecorded) when
// usagefacts.ReportedCostIsPrice says the catalog price wins, so the row is
// charged at catalog rates and the recorded figure stays evidence. Every
// other status passes through unchanged. catalogPriced reports whether the
// catalog resolves a rate for the row's model; it runs only for recorded
// costs. Callers strip Copilot's authoritative session cost first.
func ReportedCostForPricing(
	cost sql.NullInt64, status string, catalogPriced func() bool,
) sql.NullInt64 {
	if !cost.Valid || status != usagefacts.CostStatusRecorded {
		return cost
	}
	if usagefacts.ReportedCostIsPrice(status, cost.Int64, catalogPriced()) {
		return cost
	}
	return sql.NullInt64{}
}

// MessageRecordedCost returns a message row's harness-recorded cost and its
// cost status from the token usage JSON (usagefacts.RecordedCostKey). Usage
// queries select no cost for message rows, so scanners fill it here.
func MessageRecordedCost(tokenJSON string) (sql.NullInt64, string) {
	if !strings.Contains(tokenJSON, usagefacts.RecordedCostKey) {
		return sql.NullInt64{}, ""
	}
	return recordedCost(usagefacts.ParseTokenUsage(tokenJSON))
}

func recordedCost(parsed usagefacts.ParsedTokenUsage) (sql.NullInt64, string) {
	cost := parsed.RecordedCostMicrodollars
	if cost == nil {
		return sql.NullInt64{}, ""
	}
	return sql.NullInt64{Int64: *cost, Valid: true}, usagefacts.CostStatusRecorded
}

// RecordedRowCost returns a usage row's harness-recorded cost for display,
// and whether it priced the row. original is the row's cost before
// ReportedCostForPricing; priced is the cost that function kept.
func RecordedRowCost(
	original sql.NullInt64, status string, priced sql.NullInt64,
) (*money.Money, bool) {
	if !original.Valid || status != usagefacts.CostStatusRecorded {
		return nil, false
	}
	return &money.Money{Microdollars: original.Int64}, priced.Valid
}

// aiCreditUSD is the USD value of one AI credit for agents whose cost
// is denominated in AI credits (the AICreditsDenominated capability).
const microdollarsPerAICredit = 10_000

// AICreditsFromCost converts a USD cost into AI credits when the
// agent's cost is denominated in AI credits, and returns 0 otherwise.
// It is the single home of the credit conversion shared by the SQLite,
// PostgreSQL, and ClickHouse usage paths; a per-agent credit rate would
// slot in here rather than at each accumulation site.
func AICreditsFromCost(agent string, cost money.Money) float64 {
	if cost.Microdollars == 0 || !parser.AgentNameUsesAICredits(agent) {
		return 0
	}
	return float64(cost.Microdollars) / microdollarsPerAICredit
}

// microdollarsPerDollar converts Money.Microdollars to float64 dollars
// for the deprecated CostUSD compatibility field.
const microdollarsPerDollar = 1_000_000.0

// CostUSDFromCost renders cost as float64 dollars for the deprecated
// SessionUsage.CostUSD compatibility field, or nil when hasCost is
// false. It is the single place that performs the microdollars-to-
// dollars conversion, so the SQLite, PostgreSQL, and ClickHouse session
// usage paths and the subagent rollup combiner all report an
// identical value for the same cost.
func CostUSDFromCost(hasCost bool, cost money.Money) *float64 {
	if !hasCost {
		return nil
	}
	usd := float64(cost.Microdollars) / microdollarsPerDollar
	return &usd
}

// NoTokenData reports whether a daily-usage total carries neither token
// data nor cost: every token counter, the cost total, and any Copilot AI
// credits are zero. It distinguishes a window whose sessions simply do not
// record token usage from one that genuinely has no sessions.
func NoTokenData(t UsageTotals) bool {
	return t.InputTokens == 0 &&
		t.OutputTokens == 0 &&
		t.CacheCreationTokens == 0 &&
		t.CacheReadTokens == 0 &&
		t.TotalCost.Microdollars == 0 &&
		t.CopilotAICredits == 0
}

// UsageFilter controls the date range, agent, and timezone
// for daily usage aggregation queries.
type UsageFilter struct {
	Partial bool   // permit installed daily totals while the cache catches up
	From    string // YYYY-MM-DD, inclusive
	To      string // YYYY-MM-DD, inclusive
	Agent   string // "" for all; supports comma-separated
	Project string // "" for all; supports comma-separated
	Machine string // "" for all; supports comma-separated
	// ProjectLabels and ExcludeProjectLabels preserve exact internal labels
	// that may themselves contain commas. A non-nil slice takes precedence
	// over the legacy comma-separated string field.
	ProjectLabels        []string
	ExcludeProjectLabels []string
	// GitBranch is a branchListSep-joined list of opaque (project, branch) tokens (EncodeBranchFilterToken).
	GitBranch          string
	Model              string // "" for all; supports comma-separated
	ExcludeProject     string // comma-separated projects to exclude
	ExcludeAgent       string // comma-separated agents to exclude
	ExcludeModel       string // comma-separated models to exclude
	Timezone           string // IANA timezone, "" for UTC
	MinUserMessages    int    // user_message_count >= N
	ExcludeOneShot     bool   // user_message_count > 1
	ExcludeAutomated   bool   // is_automated = false
	AutomatedScope     string // "", "human", "all", or "automated"
	ActiveSince        string // RFC3339 session recency cutoff
	Termination        string // "", "clean", "unclean", "active", or "stale"
	Breakdowns         bool   // populate Project/AgentBreakdowns per day
	BranchBreakdowns   bool   // populate BranchBreakdowns per day
	PairwiseSides      bool   // request ranking-derived comparison metadata
	SkipSessionCounts  bool   // skip distinct session counts when callers do not need them
	TopSessionsByGroup bool   // merge runs by project and group before ranking
	// TopSessionsSort ranks GetTopSessionsByCost results: ""/"cost"
	// (default) or "tokens". Ignored by other usage queries.
	TopSessionsSort string
	// TopSessionsTokenTypes selects the counters used for token ranking.
	// The zero value means all token types.
	TopSessionsTokenTypes UsageTokenTypes

	// ModelAliases groups plan-only model counts before per-session deduplication.
	ModelAliases map[string]string

	// Progress reports the work this query is waiting for, without session data.
	Progress func(string) `json:"-"`
}

// HasModelFilter reports whether normalized include or exclude values restrict models.
func (f UsageFilter) HasModelFilter() bool {
	return len(CSVFilterValues(f.Model)) > 0 || len(CSVFilterValues(f.ExcludeModel)) > 0
}

// ProjectFilterLabels returns exact include labels when present, otherwise it
// decodes the legacy comma-separated project filter.
func (f UsageFilter) ProjectFilterLabels() []string {
	if f.ProjectLabels != nil {
		return f.ProjectLabels
	}
	if f.Project == "" {
		return nil
	}
	return CSVFilterValues(f.Project)
}

// ExcludedProjectFilterLabels returns exact exclude labels when present,
// otherwise it decodes the legacy comma-separated project filter.
func (f UsageFilter) ExcludedProjectFilterLabels() []string {
	if f.ExcludeProjectLabels != nil {
		return f.ExcludeProjectLabels
	}
	if f.ExcludeProject == "" {
		return nil
	}
	return CSVFilterValues(f.ExcludeProject)
}

// RequiresSessionScope reports whether any session-scoped filter is set;
// cursor-imported usage rows carry no session attributes and cannot
// satisfy such filters, so backends must drop them entirely. Termination
// is session-scoped too, but each backend checks it separately because
// its predicate compilation differs per backend.
func (f UsageFilter) RequiresSessionScope() bool {
	return len(f.ProjectFilterLabels()) > 0 ||
		len(f.ExcludedProjectFilterLabels()) > 0 ||
		len(CSVFilterValues(f.Machine)) > 0 || f.GitBranch != "" ||
		f.MinUserMessages > 0 ||
		f.ExcludeOneShot ||
		f.ActiveSince != ""
}

func (f UsageFilter) appendUsageBranchFilterClauses(
	where string, args []any, modelCol string,
) (string, []any) {
	where, args = f.appendUsageSourceFilterClauses(where, args, modelCol)
	return f.appendUsageSessionFilterClauses(where, args)
}

func (f UsageFilter) appendUsageSourceFilterClauses(
	where string, args []any, modelCol string,
) (string, []any) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	preds := BuildUsageSourceFilter(f, b, modelCol)
	where = AppendUsagePredicates(where, preds, "\t")
	return where, append(args, b.Args()...)
}

func (f UsageFilter) appendUsageSessionFilterClauses(
	where string, args []any,
) (string, []any) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	preds := BuildUsageSessionFilter(f, b, "")
	where = AppendUsagePredicates(where, preds, "\t")
	return where, append(args, b.Args()...)
}

// appendUsageMatchingActivityClauses requires the session to have at
// least one row that GetUsageMatchingSessionCount's bounded branch would
// count: an assistant, non-synthetic message (model optional — some
// Copilot assistant messages parse before a model name is known) or a
// usage_events row with a model. Model/ExcludeModel narrow those same
// rows. Seeding the EXISTS subqueries with the matching eligibility
// predicates keeps the unbounded branch's semantics aligned with the
// bounded branch's per-row predicates, so the same filter matches the
// same sessions whether or not a date range is set.
func (f UsageFilter) appendUsageMatchingActivityClauses(
	where string, args []any,
) (string, []any) {
	var messageArgs []any
	messageWhere, messageArgs := f.appendUsageSourceFilterClauses(
		usageMatchingMessageSourceEligibility, messageArgs, "m.model",
	)
	var eventArgs []any
	eventWhere, eventArgs := f.appendUsageSourceFilterClauses(
		usageEventSourceEligibility, eventArgs, "ue.model",
	)

	where += `
	AND (
		EXISTS (
			SELECT 1
			FROM messages m
			WHERE m.session_id = s.id
				AND ` + messageWhere + `
		)
		OR EXISTS (
			SELECT 1
			FROM usage_events ue
			WHERE ue.session_id = s.id
				AND ` + eventWhere + `
		)
	)`
	args = append(args, messageArgs...)
	args = append(args, eventArgs...)
	return where, args
}

func buildUsageTerminationPredSQLite(status string) (string, []any) {
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	pred := b.reportTerminationPredicate(status, "s.")
	return pred, b.Args()
}

// location loads the timezone or returns the system local timezone.
var usageLocationCache sync.Map

// Location is the zone usage reports bucket calendar days in. Every backend
// uses it so default requests agree on day boundaries.
func (f UsageFilter) Location() *time.Location {
	location := LoadLocationOr(f.Timezone, time.Local) //nolint:forbidigo // Usage reports group UTC timestamps into local calendar dates when no timezone is selected.
	// Naming the local zone lets default and explicitly named requests share
	// one rollup set and bucket days by the same rules.
	if location == time.Local { //nolint:forbidigo // Only the process-local zone is renamed.
		return usageLocalLocation()
	}
	return location
}

// usageLocalLocation resolves the process-local zone once. Tests replace it.
var usageLocalLocation = sync.OnceValue(timeutil.LocalLocation)

// LoadLocationOr caches named timezones and returns fallback for an empty or
// unknown name. Local follows the current process timezone.
func LoadLocationOr(name string, fallback *time.Location) *time.Location {
	if name == "" {
		return fallback
	}
	if name == "Local" {
		// Tests can replace time.Local between report requests, so a cached
		// pointer could keep using the previous timezone's date boundaries.
		return time.Local //nolint:forbidigo // Preserve time.LoadLocation("Local") semantics without caching a mutable global.
	}
	if cached, ok := usageLocationCache.Load(name); ok {
		return cached.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return fallback
	}
	actual, _ := usageLocationCache.LoadOrStore(name, loc)
	return actual.(*time.Location)
}

// usageMessageEligibility is the WHERE-clause fragment that selects
// messages eligible for usage / cost aggregation. Every usage query
// (GetDailyUsage, GetUsageSessionCounts, GetTopSessionsByCost) MUST
// reference this constant so the set of counted messages stays
// identical across queries. Drift here is the bug that makes
// sessionCounts and daily totals disagree.
//
// Note: this does NOT filter by s.relationship_type. Duplicate
// messages across fork/subagent boundaries are handled by the
// per-query usage dedup in GetDailyUsage, which prefers the
// Claude response identity and falls back to persisted source
// identity when the message ID is missing. That is more precise than
// a blanket exclusion: a fork session can legitimately contribute
// unique-keyed messages that should still be counted (see
// TestDailyTopSessionsAndSessionCountsDedupClaudeKeyVariants).
const usageMessageEligibility = `
    m.token_usage != ''
    AND m.model != ''
    AND m.model != '<synthetic>'
    AND s.deleted_at IS NULL`

const usageMessageSourceEligibility = `
    m.token_usage != ''
    AND m.model != ''
    AND m.model != '<synthetic>'`

// usageMatchingMessageEligibility is usageMessageEligibility with the
// token-presence requirement removed and the model-presence requirement
// relaxed to a role check. GetUsageMatchingSessionCount counts sessions
// that have usage-shaped activity even when the agent (e.g. Copilot)
// never records per-message tokens or, for some assistant messages, a
// model name, so it must not gate on m.token_usage or m.model != ” the
// way every token/cost query does; Model/ExcludeModel filters are applied
// separately and still narrow the match when set. Do not reuse this for
// usageRowQuery or its callers — see the usageMessageEligibility doc
// comment above.
const usageMatchingMessageEligibility = `
    m.role = 'assistant'
    AND m.model != '<synthetic>'
    AND s.deleted_at IS NULL`

const usageMatchingMessageSourceEligibility = `
    m.role = 'assistant'
    AND m.model != '<synthetic>'`

const usageEventEligibility = `
    ue.model != ''
    AND s.deleted_at IS NULL`

const usageEventSourceEligibility = `
    ue.model != ''`

const usageSessionEligibility = `s.deleted_at IS NULL`

const usageRowsSQLTemplate = `
SELECT
	m.session_id,
	m.ordinal AS message_ordinal,
	'message' AS usage_source,
	COALESCE(NULLIF(m.timestamp, ''), s.started_at, '') AS ts,
	COALESCE(m.timestamp, '') AS pricing_ts,
	m.model,
	m.provider_id,
	m.token_usage,
	m.usage_output_tokens,
	NULL AS usage_web_search_requests,
	0 AS input_tokens,
	0 AS output_tokens,
	0 AS cache_creation_input_tokens,
	0 AS cache_read_input_tokens,
	0 AS reasoning_tokens,
	NULL AS cost_microdollars,
	'' AS cost_status,
	'' AS cost_source,
	m.claude_message_id,
	m.claude_request_id,
	m.source_uuid,
	'' AS usage_dedup_key,
	s.project,
	s.agent,
	s.machine,
	s.user_message_count,
	s.is_automated,
	COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at) AS session_activity_at,
	COALESCE(s.termination_status, '') AS termination_status,
	COALESCE(NULLIF(COALESCE(s.display_name, s.session_name), ''), NULLIF(s.first_message, ''), NULLIF(s.project, ''), s.id) AS display_name,
	COALESCE(s.started_at, '') AS started_at
FROM messages m
JOIN sessions s ON m.session_id = s.id
WHERE %s

UNION ALL

SELECT
	ue.session_id,
	ue.message_ordinal,
	ue.source AS usage_source,
	COALESCE(ue.occurred_at, s.started_at, '') AS ts,
	COALESCE(ue.occurred_at, '') AS pricing_ts,
	ue.model,
	ue.provider_id,
	'' AS token_usage,
	0 AS usage_output_tokens,
	0 AS usage_web_search_requests,
	ue.input_tokens,
	ue.output_tokens,
	ue.cache_creation_input_tokens,
	ue.cache_read_input_tokens,
	ue.reasoning_tokens,
	ue.cost_microdollars,
	ue.cost_status,
	ue.cost_source,
	'' AS claude_message_id,
	'' AS claude_request_id,
	'' AS source_uuid,
	CASE
		WHEN ue.dedup_key != '' THEN ue.session_id || ':' || ue.source || ':' || ue.dedup_key
		ELSE ue.session_id || ':' || ue.source || ':id:' || ue.id
	END AS usage_dedup_key,
	s.project,
	s.agent,
	s.machine,
	s.user_message_count,
	s.is_automated,
	COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at) AS session_activity_at,
	COALESCE(s.termination_status, '') AS termination_status,
	COALESCE(NULLIF(COALESCE(s.display_name, s.session_name), ''), NULLIF(s.first_message, ''), NULLIF(s.project, ''), s.id) AS display_name,
	COALESCE(s.started_at, '') AS started_at
FROM usage_events ue
JOIN sessions s ON s.id = ue.session_id
WHERE %s`

func usageRowsSQLWithWhere(
	messageWhere, usageEventWhere string,
) string {
	return fmt.Sprintf(
		usageRowsSQLTemplate,
		messageWhere,
		usageEventWhere,
	)
}

const dailyUsageRowsSQLTemplate = `
SELECT
	m.session_id,
	m.ordinal AS message_ordinal,
	'message' AS usage_source,
	COALESCE(NULLIF(m.timestamp, ''), s.started_at, '') AS ts,
	COALESCE(m.timestamp, '') AS pricing_ts,
	m.model,
	m.provider_id,
	m.token_usage,
	m.usage_output_tokens,
	NULL AS usage_web_search_requests,
	0 AS input_tokens,
	0 AS output_tokens,
	0 AS cache_creation_input_tokens,
	0 AS cache_read_input_tokens,
	0 AS reasoning_tokens,
	NULL AS cost_microdollars,
	'' AS cost_status,
	'' AS cost_source,
	m.claude_message_id,
	m.claude_request_id,
	m.source_uuid,
	'' AS usage_dedup_key,
	s.project,
	s.agent,
	s.machine,
	s.git_branch
FROM messages m
JOIN sessions s ON m.session_id = s.id
WHERE %s

UNION ALL

SELECT
	ue.session_id,
	ue.message_ordinal,
	ue.source AS usage_source,
	COALESCE(ue.occurred_at, s.started_at, '') AS ts,
	COALESCE(ue.occurred_at, '') AS pricing_ts,
	ue.model,
	ue.provider_id,
	'' AS token_usage,
	0 AS usage_output_tokens,
	0 AS usage_web_search_requests,
	ue.input_tokens,
	ue.output_tokens,
	ue.cache_creation_input_tokens,
	ue.cache_read_input_tokens,
	ue.reasoning_tokens,
	ue.cost_microdollars,
	ue.cost_status,
	ue.cost_source,
	'' AS claude_message_id,
	'' AS claude_request_id,
	'' AS source_uuid,
	CASE
		WHEN ue.dedup_key != '' THEN ue.session_id || ':' || ue.source || ':' || ue.dedup_key
		ELSE ue.session_id || ':' || ue.source || ':id:' || ue.id
	END AS usage_dedup_key,
	s.project,
	s.agent,
	s.machine,
	s.git_branch
FROM usage_events ue
JOIN sessions s ON s.id = ue.session_id
WHERE %s`

const dailyUsageMessageRowsSQLTemplate = `
SELECT
	m.session_id,
	m.ordinal AS message_ordinal,
	'message' AS usage_source,
	COALESCE(NULLIF(m.timestamp, ''), s.started_at, '') AS ts,
	COALESCE(m.timestamp, '') AS pricing_ts,
	m.model,
	m.provider_id,
	m.token_usage,
	%s,
	%s,
	0 AS input_tokens,
	0 AS output_tokens,
	0 AS cache_creation_input_tokens,
	0 AS cache_read_input_tokens,
	0 AS reasoning_tokens,
	NULL AS cost_microdollars,
	'' AS cost_status,
	'' AS cost_source,
	m.claude_message_id,
	m.claude_request_id,
	m.source_uuid,
	'' AS usage_dedup_key,
	s.project,
	s.agent,
	s.machine,
	s.git_branch
FROM %s m
JOIN sessions s ON m.session_id = s.id
WHERE %s`

const dailyUsageEventRowsSQLTemplate = `
SELECT
	ue.session_id,
	ue.message_ordinal,
	ue.source AS usage_source,
	COALESCE(ue.occurred_at, s.started_at, '') AS ts,
	COALESCE(ue.occurred_at, '') AS pricing_ts,
	ue.model,
	ue.provider_id,
	'' AS token_usage,
	0 AS usage_output_tokens,
	0 AS usage_web_search_requests,
	ue.input_tokens,
	ue.output_tokens,
	ue.cache_creation_input_tokens,
	ue.cache_read_input_tokens,
	ue.reasoning_tokens,
	ue.cost_microdollars,
	ue.cost_status,
	ue.cost_source,
	'' AS claude_message_id,
	'' AS claude_request_id,
	'' AS source_uuid,
	CASE
		WHEN ue.dedup_key != '' THEN ue.session_id || ':' || ue.source || ':' || ue.dedup_key
		ELSE ue.session_id || ':' || ue.source || ':id:' || ue.id
	END AS usage_dedup_key,
	s.project,
	s.agent,
	s.machine,
	s.git_branch
FROM %s ue
JOIN sessions s ON s.id = ue.session_id
WHERE %s`

func dailyUsageRowsSQLWithWhere(
	messageWhere, usageEventWhere string,
) string {
	return fmt.Sprintf(
		dailyUsageRowsSQLTemplate,
		messageWhere,
		usageEventWhere,
	)
}

// usageEventTimestampRowsSelect reads one arm of usage_event_timestamp_rows;
// each arm appends its own filter.
const usageEventTimestampRowsSelect = `	SELECT
		ue.id,
		ue.session_id,
		ue.message_ordinal,
		ue.source,
		ue.occurred_at,
		ue.model,
		ue.provider_id,
		ue.input_tokens,
		ue.output_tokens,
		ue.cache_creation_input_tokens,
		ue.cache_read_input_tokens,
		ue.reasoning_tokens,
		ue.cost_microdollars,
		ue.cost_status,
		ue.cost_source,
		ue.dedup_key
	FROM usage_events ue
	WHERE `

func dailyUsageRowsSQLWithTimestampCTEs(
	messageTimestampWhere string, eventTimestampWheres []string,
	messageTimestampJoinWhere, eventTimestampJoinWhere string,
	messageFallbackWhere, eventFallbackWhere string,
) string {
	eventTimestampSelects := make([]string, len(eventTimestampWheres))
	for i, where := range eventTimestampWheres {
		eventTimestampSelects[i] = usageEventTimestampRowsSelect + where
	}
	return `
WITH
message_timestamp_rows AS MATERIALIZED (
	SELECT
		m.session_id,
		m.ordinal,
		NULLIF(m.timestamp, '') AS timestamp,
		m.model,
		m.provider_id,
		m.token_usage,
		m.usage_output_tokens,
		m.usage_web_search_requests,
		m.claude_message_id,
		m.claude_request_id,
		m.source_uuid
	FROM messages m
	WHERE ` + messageTimestampWhere + `
),
usage_event_timestamp_rows AS MATERIALIZED (
` + strings.Join(eventTimestampSelects, "\n\tUNION ALL\n") + `
)
` + fmt.Sprintf(
		dailyUsageMessageRowsSQLTemplate,
		"m.usage_output_tokens", "NULL AS usage_web_search_requests",
		"message_timestamp_rows",
		messageTimestampJoinWhere,
	) + `

UNION ALL

` + fmt.Sprintf(
		dailyUsageEventRowsSQLTemplate,
		"usage_event_timestamp_rows",
		eventTimestampJoinWhere,
	) + `

UNION ALL

` + fmt.Sprintf(
		dailyUsageMessageRowsSQLTemplate,
		"m.usage_output_tokens", "NULL AS usage_web_search_requests",
		"messages",
		messageFallbackWhere,
	) + `

UNION ALL

` + fmt.Sprintf(
		dailyUsageEventRowsSQLTemplate,
		"usage_events",
		eventFallbackWhere,
	)
}

type usageScanRow struct {
	sessionID                string
	messageOrdinal           sql.NullInt64
	usageSource              string
	ts                       string
	pricingTS                string
	model                    string
	providerID               string
	tokenJSON                string
	inputTokens              int
	outputTokens             int
	cacheCreationInputTokens int
	cacheReadInputTokens     int
	reasoningTokens          int
	cost                     sql.NullInt64
	costStatus               string
	costSource               string
	claudeMessageID          string
	claudeRequestID          string
	sourceUUID               string
	usageDedupKey            string
	project                  string
	agent                    string
	machine                  string
	userMessageCount         int
	isAutomated              int
	sessionActivityAt        string
	terminationStatus        string
	displayName              string
	startedAt                string
	// tokens is tokenJSON parsed, when tokensParsed is set. scanUsageRow
	// fills it so the several readers of one row share one parse.
	tokens       usagefacts.ParsedTokenUsage
	tokensParsed bool
}

// tokenUsage returns the row's parsed token usage JSON. A row from
// scanUsageRow carries it; a row built another way parses it here.
func (r usageScanRow) tokenUsage() usagefacts.ParsedTokenUsage {
	if r.tokensParsed {
		return r.tokens
	}
	return usagefacts.ParseTokenUsage(r.tokenJSON)
}

func (r usageScanRow) UsageIdentity() activity.UsageIdentity {
	return activity.UsageIdentity{
		UsageSource: r.usageSource, Agent: r.agent,
		ClaudeMessageID: r.claudeMessageID,
		ClaudeRequestID: r.claudeRequestID,
		SourceUUID:      r.sourceUUID, UsageDedupKey: r.usageDedupKey,
	}
}

type dailyUsageScanRow struct {
	sessionID                string
	messageOrdinal           sql.NullInt64
	usageSource              string
	ts                       string
	pricingTS                string
	model                    string
	providerID               string
	tokenJSON                string
	webSearchRequests        sql.NullInt64
	inputTokens              int
	outputTokens             int
	cacheCreationInputTokens int
	cacheReadInputTokens     int
	reasoningTokens          int
	cost                     sql.NullInt64
	costStatus               string
	costSource               string
	claudeMessageID          string
	claudeRequestID          string
	sourceUUID               string
	usageDedupKey            string
	project                  string
	agent                    string
	machine                  string
	gitBranch                string
}

func (r dailyUsageScanRow) UsageIdentity() activity.UsageIdentity {
	return activity.UsageIdentity{
		UsageSource: r.usageSource, Agent: r.agent,
		ClaudeMessageID: r.claudeMessageID,
		ClaudeRequestID: r.claudeRequestID,
		SourceUUID:      r.sourceUUID, UsageDedupKey: r.usageDedupKey,
	}
}

type topSessionMetadata struct {
	machine     string
	groupKey    string
	sessionName string
	displayName string
	agent       string
	project     string
	startedAt   string
}

func usageRowSelectFromRows(rowsSQL string) string {
	return `
SELECT
	u.session_id,
	u.message_ordinal,
	u.usage_source,
	u.ts,
	u.pricing_ts,
	u.model,
	u.provider_id,
	u.token_usage,
	u.input_tokens,
	u.output_tokens,
	u.cache_creation_input_tokens,
	u.cache_read_input_tokens,
	u.reasoning_tokens,
	u.cost_microdollars,
	u.cost_status,
	u.cost_source,
	u.claude_message_id,
	u.claude_request_id,
	u.source_uuid,
	u.usage_dedup_key,
	u.project,
	u.agent,
	u.machine,
	u.user_message_count,
	u.is_automated,
	u.session_activity_at,
	u.termination_status,
	u.display_name,
	u.started_at
FROM (` + rowsSQL + `) u
WHERE 1=1`
}

func usageRowSelect() string {
	return usageRowSelectFromRows(usageRowsSQLWithWhere(
		usageMessageEligibility,
		usageEventEligibility,
	))
}

func dailyUsageRowSelectFromRows(rowsSQL string) string {
	return dailyUsageRowSelectFromRowsWithBreakdowns(rowsSQL, false, false)
}

// dailyUsageRowColumns names the per-row sources the daily usage select
// reads: the session a row is attributed to, its billed web-search count,
// and the session metadata reported alongside it.
type dailyUsageRowColumns struct {
	session   string
	webSearch string
	project   string
	agent     string
	machine   string
	gitBranch string
}

func dailyUsageRowSelectFromRowsWithBreakdowns(
	rowsSQL string, includeBreakdowns, includeBranchBreakdowns bool,
) string {
	return dailyUsageRowSelectFromRowsWithColumns(
		rowsSQL, includeBreakdowns, includeBranchBreakdowns, dailyUsageRowColumns{
			session:   "u.session_id",
			webSearch: "u.usage_web_search_requests",
			project:   "u.project",
			agent:     "u.agent",
			machine:   "u.machine",
			gitBranch: "u.git_branch",
		})
}

// dailyUsageRowSelectFromSnapshotRowsWithBreakdowns reads rows produced by
// snapshotRankedDailyUsageRowsSQL, which already carry the attributed
// session, its metadata, and the partition-wide web-search count (NULL
// for rows that were not ranked, which the scanner parses in Go).
func dailyUsageRowSelectFromSnapshotRowsWithBreakdowns(
	rowsSQL string, includeBreakdowns, includeBranchBreakdowns bool,
) string {
	return dailyUsageRowSelectFromRowsWithColumns(
		rowsSQL, includeBreakdowns, includeBranchBreakdowns, dailyUsageRowColumns{
			session:   "u.snapshot_attribution_session_id",
			webSearch: "u.snapshot_web_search_requests",
			project:   "u.snapshot_project",
			agent:     "u.snapshot_agent",
			machine:   "u.snapshot_machine",
			gitBranch: "u.snapshot_git_branch",
		})
}

func dailyUsageRowSelectFromRowsWithColumns(
	rowsSQL string, includeBreakdowns, includeBranchBreakdowns bool,
	cols dailyUsageRowColumns,
) string {
	machineColumn := ""
	if includeBreakdowns {
		machineColumn = ",\n	" + cols.machine + " AS machine"
	}
	branchColumn := ""
	if includeBranchBreakdowns {
		branchColumn = ",\n	" + cols.gitBranch + " AS git_branch"
	}
	return `
SELECT
	` + cols.session + `,
	u.message_ordinal,
	u.usage_source,
	u.ts,
	u.pricing_ts,
	u.model,
	u.provider_id,
	u.token_usage,
	` + cols.webSearch + ` AS web_search_requests,
	u.input_tokens,
		u.output_tokens,
		u.cache_creation_input_tokens,
		u.cache_read_input_tokens,
	u.reasoning_tokens,
	u.cost_microdollars,
	u.cost_status,
	u.cost_source,
	u.claude_message_id,
	u.claude_request_id,
	u.source_uuid,
	u.usage_dedup_key,
	` + cols.project + ` AS project,
	` + cols.agent + ` AS agent` + machineColumn + branchColumn + `
FROM (` + rowsSQL + `) u
WHERE 1=1`
}

type usageBounds struct {
	from string
	to   string
}

func (b usageBounds) bounded() bool {
	return b.from != "" || b.to != ""
}

func usageBoundsForFilter(f UsageFilter) usageBounds {
	var b usageBounds
	if f.From != "" {
		b.from = PaddedUTCBound(f.From+"T00:00:00Z", -14)
	}
	if f.To != "" {
		b.to = PaddedUTCBound(f.To+"T23:59:59Z", 14)
	}
	return b
}

func appendUsageColumnBounds(
	where, col string, b usageBounds, args []any,
) (string, []any) {
	if b.from != "" {
		where += "\n\tAND " + col + " >= ?"
		args = append(args, b.from)
	}
	if b.to != "" {
		where += "\n\tAND " + col + " <= ?"
		args = append(args, b.to)
	}
	return where, args
}

// usageEventTimeBranches splits the usage_events rows (alias ue) that match
// base into one filter per index seek of their own timestamp. Rows whose
// timestamp parses seek occurred_at_us. Rows whose text does not parse keep
// the padded text range, so the date-prefix fallback that places them on a
// day still finds them. A bound that does not parse as a timestamp leaves one
// filter with the text range over every row.
func usageEventTimeBranches(
	base string, baseArgs []any, b usageBounds,
) ([]string, []any) {
	parsed, args, ok := appendUsageEventMicroBounds(
		base+"\n\tAND ue.occurred_at_us IS NOT NULL", b, slices.Clone(baseArgs))
	if !ok {
		where, args := appendUsageColumnBounds(base, "ue.occurred_at", b, baseArgs)
		return []string{where}, args
	}
	args = append(args, baseArgs...)
	unparsed, args := appendUsageColumnBounds(
		base+"\n\tAND ue.occurred_at_us IS NULL", "ue.occurred_at", b, args)
	return []string{parsed, unparsed}, args
}

// appendUsageEventMicroBounds bounds ue.occurred_at_us by the padded RFC3339
// bounds in b. ok is false, and where is unchanged, when a set bound does not
// parse as a timestamp.
func appendUsageEventMicroBounds(
	where string, b usageBounds, args []any,
) (string, []any, bool) {
	var micros [2]int64
	for i, bound := range []string{b.from, b.to} {
		if bound == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, bound)
		if err != nil {
			return where, args, false
		}
		micros[i] = parsed.UTC().UnixMicro()
	}
	if b.from != "" {
		where += "\n\tAND ue.occurred_at_us >= ?"
		args = append(args, micros[0])
	}
	if b.to != "" {
		where += "\n\tAND ue.occurred_at_us <= ?"
		args = append(args, micros[1])
	}
	return where, args, true
}

func usageRowsSQLForBounds(
	f UsageFilter, b usageBounds,
) (string, []any) {
	if !b.bounded() {
		var messageArgs []any
		messageWhere, messageArgs := f.appendUsageBranchFilterClauses(
			usageMessageEligibility, messageArgs, "m.model")
		var eventArgs []any
		eventWhere, eventArgs := f.appendUsageBranchFilterClauses(
			usageEventEligibility, eventArgs, "ue.model")
		rowsSQL := dailyUsageRowsSQLWithWhere(messageWhere, eventWhere)
		args := make([]any, 0, len(messageArgs)+len(eventArgs))
		args = append(args, messageArgs...)
		args = append(args, eventArgs...)
		return rowsSQL, args
	}

	return usageBoundedRowsSQL(
		f, b, usageMessageSourceEligibility, usageMessageEligibility)
}

// usageBoundedRowsSQL builds the bounded-branch CTE row source shared by
// usageRowsSQLForBounds (token-eligible rows) and
// usageMatchingSessionRowsSQLForBounds (relaxed matching rows). The two
// callers differ only in the message eligibility predicates.
func usageBoundedRowsSQL(
	f UsageFilter, b usageBounds,
	messageSourceEligibility, messageEligibility string,
) (string, []any) {
	messageTimestampSourceWhere := messageSourceEligibility +
		"\n\tAND m.timestamp IS NOT NULL" +
		"\n\tAND m.timestamp != ''"
	var messageTimestampArgs []any
	messageTimestampSourceWhere, messageTimestampArgs = f.appendUsageSourceFilterClauses(
		messageTimestampSourceWhere, messageTimestampArgs, "m.model")
	messageTimestampSourceWhere, messageTimestampArgs = appendUsageColumnBounds(
		messageTimestampSourceWhere, "m.timestamp", b, messageTimestampArgs)
	var messageTimestampJoinArgs []any
	messageTimestampJoinWhere, messageTimestampJoinArgs := f.appendUsageSessionFilterClauses(
		usageSessionEligibility, messageTimestampJoinArgs)

	eventTimestampSourceWhere := usageEventSourceEligibility +
		"\n\tAND ue.occurred_at IS NOT NULL"
	var eventTimestampArgs []any
	eventTimestampSourceWhere, eventTimestampArgs = f.appendUsageSourceFilterClauses(
		eventTimestampSourceWhere, eventTimestampArgs, "ue.model")
	eventTimestampSourceWheres, eventTimestampArgs := usageEventTimeBranches(
		eventTimestampSourceWhere, eventTimestampArgs, b)
	var eventTimestampJoinArgs []any
	eventTimestampJoinWhere, eventTimestampJoinArgs := f.appendUsageSessionFilterClauses(
		usageSessionEligibility, eventTimestampJoinArgs)

	messageFallbackWhere := messageEligibility +
		"\n\tAND NULLIF(m.timestamp, '') IS NULL"
	var messageFallbackArgs []any
	messageFallbackWhere, messageFallbackArgs = f.appendUsageBranchFilterClauses(
		messageFallbackWhere, messageFallbackArgs, "m.model")
	messageFallbackWhere, messageFallbackArgs = appendUsageColumnBounds(
		messageFallbackWhere, "s.started_at", b, messageFallbackArgs)

	eventFallbackWhere := usageEventEligibility +
		"\n\tAND ue.occurred_at IS NULL"
	var eventFallbackArgs []any
	eventFallbackWhere, eventFallbackArgs = f.appendUsageBranchFilterClauses(
		eventFallbackWhere, eventFallbackArgs, "ue.model")
	eventFallbackWhere, eventFallbackArgs = appendUsageColumnBounds(
		eventFallbackWhere, "s.started_at", b, eventFallbackArgs)

	rowsSQL := dailyUsageRowsSQLWithTimestampCTEs(
		messageTimestampSourceWhere,
		eventTimestampSourceWheres,
		messageTimestampJoinWhere,
		eventTimestampJoinWhere,
		messageFallbackWhere,
		eventFallbackWhere,
	)
	args := make(
		[]any, 0,
		len(messageTimestampArgs)+len(eventTimestampArgs)+
			len(messageTimestampJoinArgs)+len(eventTimestampJoinArgs)+
			len(messageFallbackArgs)+len(eventFallbackArgs),
	)
	args = append(args, messageTimestampArgs...)
	args = append(args, eventTimestampArgs...)
	args = append(args, messageTimestampJoinArgs...)
	args = append(args, eventTimestampJoinArgs...)
	args = append(args, messageFallbackArgs...)
	args = append(args, eventFallbackArgs...)
	return rowsSQL, args
}

// usageMatchingSessionRowsSQLForBounds is usageRowsSQLForBounds's bounded
// branch built from the relaxed usageMatchingMessageEligibility predicates,
// so GetUsageMatchingSessionCount only relaxes the token-usage and
// model-presence requirements and keeps the same per-row
// Model/ExcludeModel filtering as the normal bounded path.
func usageMatchingSessionRowsSQLForBounds(
	f UsageFilter, b usageBounds,
) (string, []any) {
	return usageBoundedRowsSQL(
		f, b,
		usageMatchingMessageSourceEligibility, usageMatchingMessageEligibility)
}

func usageRowQuery(f UsageFilter) (string, []any) {
	rowsSQL, args := usageRowsSQLForBounds(f, usageBoundsForFilter(f))
	query := dailyUsageRowSelectFromRows(rowsSQL)
	return query, args
}

func topSessionsUsageRowQuery(f UsageFilter) (string, []any) {
	bounds := usageBoundsForFilter(f)
	rowsSQL, rowsArgs := usageRowsSQLForBounds(
		usageSnapshotInputFilter(f), bounds)
	rowsSQL, args := snapshotRankedDailyUsageRowsSQL(
		rowsSQL, rowsArgs, f, bounds)
	return dailyUsageRowSelectFromSnapshotRowsWithBreakdowns(
		rowsSQL, false, false,
	), args
}

func usageSnapshotInputFilter(f UsageFilter) UsageFilter {
	return UsageFilter{From: f.From, To: f.To, Timezone: f.Timezone}
}

const dailyCursorUsageRowsSQLTemplate = `
SELECT
	'' AS session_id,
	NULL AS message_ordinal,
	cu.agent AS usage_source,
	cu.occurred_at AS ts,
	cu.occurred_at AS pricing_ts,
	COALESCE(NULLIF(cu.model, ''), '<unknown>') AS model,
	'' AS provider_id,
	'' AS token_usage,
	0 AS usage_output_tokens,
	0 AS usage_web_search_requests,
	cu.input_tokens,
	cu.output_tokens,
	cu.cache_write_tokens AS cache_creation_input_tokens,
	cu.cache_read_tokens AS cache_read_input_tokens,
	0 AS reasoning_tokens,
	cu.charged_microdollars AS cost_microdollars,
	'' AS cost_status,
	cu.agent || '-reported' AS cost_source,
	'' AS claude_message_id,
	'' AS claude_request_id,
	'' AS source_uuid,
	cu.dedup_key AS usage_dedup_key,
	'' AS project,
	cu.agent AS agent,
	'' AS machine,
	'' AS git_branch
FROM cursor_usage_events cu
WHERE %s`

func cursorUsageRowsSQLForBounds(
	f UsageFilter, b usageBounds,
) (string, []any, bool) {
	// A termination filter only counts when it compiles to a predicate;
	// unrecognized values are ignored, matching the session-row path.
	termPred, _ := buildUsageTerminationPredSQLite(f.Termination)
	// Account usage rows carry no session, so any session-scoped filter
	// (project, machine, branch) must exclude them entirely rather than let
	// them leak into totals.
	if f.RequiresSessionScope() || termPred != "" {
		return "", nil, false
	}
	where := "1=1"
	var args []any
	scope := NormalizeAutomatedScope(f.AutomatedScope, f.ExcludeAutomated)
	if pred := SQLiteQueryDialect().AutomatedScopePredicate(scope, "cu.is_headless"); pred != "" {
		where += "\n\tAND " + pred
	}
	where, args = f.appendUsageSourceFilterClauses(
		where, args, "COALESCE(NULLIF(cu.model, ''), '<unknown>')",
	)
	var agentClauses []string
	for _, filter := range []struct{ values, op string }{
		{f.Agent, "IN"}, {f.ExcludeAgent, "NOT IN"},
	} {
		values := CSVFilterValues(filter.values)
		if len(values) == 0 {
			continue
		}
		placeholders := make([]string, len(values))
		for i, value := range values {
			placeholders[i] = "?"
			args = append(args, value)
		}
		agentClauses = append(agentClauses, "\n\tAND cu.agent "+filter.op+" ("+strings.Join(placeholders, ",")+")")
	}
	where += strings.Join(agentClauses, "")
	where, args = appendUsageColumnBounds(where, "cu.occurred_at", b, args)
	rowsSQL := fmt.Sprintf(dailyCursorUsageRowsSQLTemplate, where)
	return rowsSQL, args, true
}

func dailyUsageRowsSQLForBounds(
	f UsageFilter, b usageBounds, hasCursorTable bool,
) (string, []any) {
	sessionRowsSQL, sessionArgs := usageRowsSQLForBounds(
		usageSnapshotInputFilter(f), b)
	if !hasCursorTable {
		return sessionRowsSQL, sessionArgs
	}
	cursorRowsSQL, cursorArgs, ok := cursorUsageRowsSQLForBounds(f, b)
	if !ok {
		return sessionRowsSQL, sessionArgs
	}
	rowsSQL := sessionRowsSQL + "\n\nUNION ALL\n\n" + cursorRowsSQL
	args := make([]any, 0, len(sessionArgs)+len(cursorArgs))
	args = append(args, sessionArgs...)
	args = append(args, cursorArgs...)
	return rowsSQL, args
}

func exactUsageUTCWindow(f UsageFilter) usageBounds {
	loc := f.Location()
	var out usageBounds
	if f.From != "" {
		if from, _, err := FrictionDayBounds(f.From, loc); err == nil {
			out.from = from.UTC().Format(time.RFC3339Nano)
		}
	}
	if f.To != "" {
		if _, to, err := FrictionDayBounds(f.To, loc); err == nil {
			out.to = to.UTC().Format(time.RFC3339Nano)
		}
	}
	return out
}

// snapshotRankedDailyUsageRowsSQL wraps rowsSQL so that each Claude request
// (claude_message_id, claude_request_id) contributes one row: the greatest
// output snapshot, attributed to the session that streamed the request
// first, carrying the maximum billed web-search count across its snapshots.
// Rows without a Claude message ID bypass the ranking. The request ID is
// optional: Claude Agent SDK transcripts omit requestId.
//
// Only requests that appear more than once are ranked. usage_snapshot_dups
// finds them with an index-only pass over messages, usage_snapshot_ranked
// runs the window functions over just those rows, and every other row
// passes through with itself as attribution and a NULL web-search count that
// the scanner parses from token_usage in Go. Ranking every row through the
// window functions cost two to five times the underlying scan, because
// SQLite sorts and materializes the full-width rows once per window.
//
// The pass-through rows are selected with an IN probe against
// usage_snapshot_dups rather than a LEFT JOIN onto usage_snapshot_ranked.
// SQLite always builds an ephemeral index for an IN subquery, whereas
// joining onto a materialized CTE relies on the planner choosing an
// automatic index; if it scans instead, the join is quadratic in the row
// source. The ranked survivors are appended with UNION ALL.
//
// rowsArgs are the placeholders of rowsSQL; the returned args carry them in
// position with the ranking's own placeholders. Callers finish with
// dailyUsageRowSelectFromSnapshotRowsWithMachine.
func snapshotRankedDailyUsageRowsSQL(
	rowsSQL string, rowsArgs []any, f UsageFilter, b usageBounds,
) (string, []any) {
	windowWhere, windowArgs := usageSnapshotWindowWhere(f)
	dupsSQL, dupsArgs := usageSnapshotDuplicateRequestsSQL(b)
	claudeRowsSQL, claudeArgs := usageSnapshotClaudeMessageRowsSQL(b)
	filterWhere := "1=1"
	var filterArgs []any
	filterWhere, filterArgs = f.appendUsageSourceFilterClauses(
		filterWhere, filterArgs, "survivor.model")
	filterWhere, filterArgs = f.appendUsageSessionFilterClauses(
		filterWhere, filterArgs)
	survivorFilter := ""
	if filterWhere != "1=1" {
		survivorFilter = `
		LEFT JOIN sessions s
			ON s.id = survivor.snapshot_attribution_session_id
		WHERE survivor.snapshot_attribution_session_id = ''
			OR (` + filterWhere + `)`
	}
	args := make([]any, 0,
		len(dupsArgs)+len(claudeArgs)+2*len(windowArgs)+
			len(rowsArgs)+len(filterArgs))
	args = append(args, dupsArgs...)
	args = append(args, claudeArgs...)
	args = append(args, windowArgs...)
	args = append(args, rowsArgs...)
	args = append(args, windowArgs...)
	args = append(args, filterArgs...)
	return fmt.Sprintf(`
		WITH usage_snapshot_dups AS (%[1]s),
		usage_snapshot_ranked AS (
			SELECT u.*,
				FIRST_VALUE(u.session_id) OVER attribution
					AS snapshot_attribution_session_id,
				FIRST_VALUE(u.project) OVER attribution AS snapshot_project,
				FIRST_VALUE(u.agent) OVER attribution AS snapshot_agent,
				FIRST_VALUE(u.machine) OVER attribution AS snapshot_machine,
				FIRST_VALUE(u.git_branch) OVER attribution AS snapshot_git_branch,
				MAX(u.usage_web_search_requests) OVER (
					ranking ROWS BETWEEN UNBOUNDED PRECEDING
						AND UNBOUNDED FOLLOWING
				) AS snapshot_web_search_requests,
				ROW_NUMBER() OVER ranking AS snapshot_rank
			FROM (%[2]s) u
			WHERE %[3]s
			WINDOW attribution AS (
				PARTITION BY u.claude_message_id, u.claude_request_id
				ORDER BY julianday(u.ts) IS NULL ASC,
					julianday(u.ts) ASC, u.session_id ASC,
					COALESCE(u.message_ordinal, -1) ASC,
					CASE WHEN julianday(u.ts) IS NULL THEN u.ts ELSE '' END ASC
			), ranking AS (
				PARTITION BY u.claude_message_id, u.claude_request_id
				ORDER BY u.usage_output_tokens DESC,
					julianday(u.ts) IS NULL ASC, julianday(u.ts) DESC,
					u.session_id DESC, COALESCE(u.message_ordinal, -1) DESC,
					CASE WHEN julianday(u.ts) IS NULL THEN u.ts ELSE '' END DESC
			)
		),
		usage_snapshot_survivors AS (
			SELECT u.*,
				u.session_id AS snapshot_attribution_session_id,
				u.project AS snapshot_project,
				u.agent AS snapshot_agent,
				u.machine AS snapshot_machine,
				u.git_branch AS snapshot_git_branch,
				NULL AS snapshot_web_search_requests,
				1 AS snapshot_rank
			FROM (%[4]s) u
			WHERE %[3]s
				AND NOT (
					u.usage_source = 'message'
					AND u.claude_message_id != ''
					AND (%[6]s) IN (
						SELECT %[7]s FROM usage_snapshot_dups
					)
				)
			UNION ALL
			SELECT r.*
			FROM usage_snapshot_ranked r
			WHERE r.snapshot_rank = 1
		)
		SELECT survivor.*
		FROM usage_snapshot_survivors survivor%[5]s`,
		dupsSQL, claudeRowsSQL, windowWhere, rowsSQL, survivorFilter,
		usageSnapshotRequestKey("u."), usageSnapshotRequestKey("")), args
}

// usageSnapshotRequestKey encodes a Claude request identity as one text
// value so the pass-through IN probe hashes a single column: SQLite builds
// a Bloom filter for a single-column IN list but not for a row-value IN,
// which made the probe cost more than the ranking it guards. The
// length prefix keeps the encoding injective for any identifier content.
// prefix qualifies the column references, for example "u.".
func usageSnapshotRequestKey(prefix string) string {
	return "length(CAST(" + prefix + "claude_message_id AS BLOB)) || ':' || " +
		prefix + "claude_message_id || " + prefix + "claude_request_id"
}

// usageSnapshotWindowWhere restricts rows to the filter's exact UTC window
// so snapshots outside the requested dates neither win a partition nor
// reach the scanner. Rows whose timestamp julianday cannot parse fall back
// to a date-prefix comparison, mirroring the scanner's local-date filter.
func usageSnapshotWindowWhere(f UsageFilter) (string, []any) {
	window := exactUsageUTCWindow(f)
	where := "1=1"
	var args []any
	if window.from != "" {
		where += `
			AND (
				julianday(u.ts) >= julianday(?)
				OR (julianday(u.ts) IS NULL AND substr(u.ts, 1, 10) >= ?)
			)`
		args = append(args, window.from, f.From)
	}
	if window.to != "" {
		where += `
			AND (
				julianday(u.ts) < julianday(?)
				OR (julianday(u.ts) IS NULL AND substr(u.ts, 1, 10) <= ?)
			)`
		args = append(args, window.to, f.To)
	}
	return where, args
}

// usageSnapshotClaudeIdentity selects the message rows that carry a Claude
// message ID and could enter the usage row source.
const usageSnapshotClaudeIdentity = usageMessageSourceEligibility + `
	AND m.claude_message_id != ''`

// usageSnapshotDuplicateRequestsSQL lists the Claude requests that appear on
// more than one eligible message. It over-approximates the ranked set (it
// ignores session eligibility and the fallback session bounds), which only
// sends extra rows through the ranking; the ranking itself applies the exact
// row-source predicates. Bounded filters seek idx_messages_usage_timestamp
// per timestamp branch so the pass stays proportional to the window;
// unbounded filters read idx_messages_claude_snapshot in partition order.
func usageSnapshotDuplicateRequestsSQL(b usageBounds) (string, []any) {
	const key = `m.claude_message_id, m.claude_request_id`
	if !b.bounded() {
		return `
			SELECT ` + key + `
			FROM messages m
			WHERE ` + usageSnapshotClaudeIdentity + `
			GROUP BY ` + key + `
			HAVING COUNT(*) > 1`, nil
	}
	timestampWhere, args := appendUsageColumnBounds(
		usageSnapshotClaudeIdentity, "m.timestamp", b, nil)
	return `
			SELECT claude_message_id, claude_request_id
			FROM (
				SELECT ` + key + `
				FROM messages m
				WHERE ` + timestampWhere + `
				UNION ALL
				SELECT ` + key + `
				FROM messages m
				WHERE ` + usageSnapshotClaudeIdentity + `
					AND m.timestamp IS NULL
				UNION ALL
				SELECT ` + key + `
				FROM messages m
				WHERE ` + usageSnapshotClaudeIdentity + `
					AND m.timestamp = ''
			)
			GROUP BY claude_message_id, claude_request_id
			HAVING COUNT(*) > 1`, args
}

// usageSnapshotClaudeMessageRowsSQL produces the row-source shape for the
// messages of duplicated Claude requests, using the same eligibility and
// bounds as usageRowsSQLForBounds's message branches so the ranked rows are
// exactly the row source's Claude rows for those requests.
func usageSnapshotClaudeMessageRowsSQL(b usageBounds) (string, []any) {
	where := usageMessageEligibility + `
	AND m.claude_message_id != ''
	AND (m.claude_message_id, m.claude_request_id) IN (
		SELECT claude_message_id, claude_request_id FROM usage_snapshot_dups
	)`
	var args []any
	if b.bounded() {
		timestampWhere, timestampArgs := appendUsageColumnBounds(
			"m.timestamp IS NOT NULL AND m.timestamp != ''",
			"m.timestamp", b, nil)
		fallbackWhere, fallbackArgs := appendUsageColumnBounds(
			"NULLIF(m.timestamp, '') IS NULL", "s.started_at", b, nil)
		where += `
	AND ((` + timestampWhere + `) OR (` + fallbackWhere + `))`
		args = append(args, timestampArgs...)
		args = append(args, fallbackArgs...)
	}
	return fmt.Sprintf(dailyUsageMessageRowsSQLTemplate,
		"agentsview_usage_output_tokens(m.token_usage) AS usage_output_tokens",
		"agentsview_usage_web_search_requests(m.token_usage) AS usage_web_search_requests", "messages", where), args
}

func scanUsageRow(rows *sql.Rows) (usageScanRow, error) {
	var r usageScanRow
	err := rows.Scan(
		&r.sessionID,
		&r.messageOrdinal,
		&r.usageSource,
		&r.ts,
		&r.pricingTS,
		&r.model,
		&r.providerID,
		&r.tokenJSON,
		&r.inputTokens,
		&r.outputTokens,
		&r.cacheCreationInputTokens,
		&r.cacheReadInputTokens,
		&r.reasoningTokens,
		&r.cost,
		&r.costStatus,
		&r.costSource,
		&r.claudeMessageID,
		&r.claudeRequestID,
		&r.sourceUUID,
		&r.usageDedupKey,
		&r.project,
		&r.agent,
		&r.machine,
		&r.userMessageCount,
		&r.isAutomated,
		&r.sessionActivityAt,
		&r.terminationStatus,
		&r.displayName,
		&r.startedAt,
	)
	if err == nil && r.usageSource == "message" {
		r.tokens, r.tokensParsed = usagefacts.ParseTokenUsage(r.tokenJSON), true
		r.cost, r.costStatus = recordedCost(r.tokens)
	}
	return r, err
}

func scanDailyUsageRow(rows *sql.Rows) (dailyUsageScanRow, error) {
	return scanDailyUsageRowWithBreakdowns(rows, false, false)
}

func scanDailyUsageRowWithBreakdowns(
	rows *sql.Rows, includeBreakdowns, includeBranchBreakdowns bool,
) (dailyUsageScanRow, error) {
	var r dailyUsageScanRow
	dest := []any{
		&r.sessionID,
		&r.messageOrdinal,
		&r.usageSource,
		&r.ts,
		&r.pricingTS,
		&r.model,
		&r.providerID,
		&r.tokenJSON,
		&r.webSearchRequests,
		&r.inputTokens,
		&r.outputTokens,
		&r.cacheCreationInputTokens,
		&r.cacheReadInputTokens,
		&r.reasoningTokens,
		&r.cost,
		&r.costStatus,
		&r.costSource,
		&r.claudeMessageID,
		&r.claudeRequestID,
		&r.sourceUUID,
		&r.usageDedupKey,
		&r.project,
		&r.agent,
	}
	if includeBreakdowns {
		dest = append(dest, &r.machine)
	}
	if includeBranchBreakdowns {
		dest = append(dest, &r.gitBranch)
	}
	err := rows.Scan(dest...)
	if err == nil && r.usageSource == "message" {
		r.cost, r.costStatus = MessageRecordedCost(r.tokenJSON)
	}
	return r, err
}

func parseUsageTokenCounters(
	tokenJSON string,
) (inputTok, outputTok, cacheCrTok, cacheRdTok int) {
	parsed := usagefacts.ParseTokenUsage(tokenJSON)
	return int(parsed.InputTokens), int(parsed.OutputTokens),
		int(parsed.CacheCreationTokens), int(parsed.CacheReadTokens)
}

func parsedUsageTokenCountersWithReasoning(
	parsed usagefacts.ParsedTokenUsage,
) (inputTok, outputTok, cacheCrTok, cacheRdTok, reasoningTok int) {
	return int(parsed.InputTokens), int(parsed.OutputTokens),
		int(parsed.CacheCreationTokens), int(parsed.CacheReadTokens),
		int(parsed.ReasoningTokens)
}

func parseUsageWebSearchRequests(tokenJSON string) int {
	return int(usagefacts.ParseTokenUsage(tokenJSON).WebSearchRequests)
}

// clampedCacheCreation1hTokens returns the clamped 1h-TTL subset of a
// message row's cache-write tokens. Usage events never carry the nested
// breakdown, so event rows always price at the base write rate.
func clampedCacheCreation1hTokens(parsed usagefacts.ParsedTokenUsage) int {
	return int(usagefacts.ClampPlausibleTokens(parsed.CacheCreation1hTokens))
}

// usageRowWebSearchRequests returns how many billed Anthropic server-side
// web searches a usage row reports. Only per-message rows carry a usage
// blob; usage events never report server tool use.
func usageRowWebSearchRequests(usageSource, tokenJSON string) int {
	if usageSource != "message" {
		return 0
	}
	return parseUsageWebSearchRequests(tokenJSON)
}

// scanRowWebSearchRequests is usageRowWebSearchRequests for a scanned row,
// reusing the row's parsed token usage.
func scanRowWebSearchRequests(r usageScanRow) int {
	if r.usageSource != "message" {
		return 0
	}
	return int(r.tokenUsage().WebSearchRequests)
}

func dailyUsageRowWebSearchRequests(r dailyUsageScanRow) int {
	if r.webSearchRequests.Valid {
		return max(int(r.webSearchRequests.Int64), 0)
	}
	return usageRowWebSearchRequests(r.usageSource, r.tokenJSON)
}

func clampedUsageRowTokens(
	inputTokens, outputTokens, cacheCreationInputTokens,
	cacheReadInputTokens int,
) (inputTok, outputTok, cacheCrTok, cacheRdTok int) {
	return ClampPlausibleTokens(int64(inputTokens)),
		ClampPlausibleTokens(int64(outputTokens)),
		ClampPlausibleTokens(int64(cacheCreationInputTokens)),
		ClampPlausibleTokens(int64(cacheReadInputTokens))
}

// UsageEventRowTokens floors session-level token counts at zero and clamps
// other sources to the accepted row-level range.
func UsageEventRowTokens(
	source string,
	inputTokens, outputTokens, cacheCreationInputTokens,
	cacheReadInputTokens int,
) (inputTok, outputTok, cacheCrTok, cacheRdTok int) {
	if source == "session" {
		return max(inputTokens, 0),
			max(outputTokens, 0),
			max(cacheCreationInputTokens, 0),
			max(cacheReadInputTokens, 0)
	}
	return clampedUsageRowTokens(
		inputTokens, outputTokens,
		cacheCreationInputTokens, cacheReadInputTokens)
}

func clampedUsageTokenCounters(
	parsed usagefacts.ParsedTokenUsage,
) (inputTok, outputTok, cacheCrTok, cacheRdTok int) {
	inputTok, outputTok, cacheCrTok, cacheRdTok, _ = parsedUsageTokenCountersWithReasoning(parsed)
	return ClampPlausibleTokens(int64(inputTok)),
		ClampPlausibleTokens(int64(outputTok)),
		ClampPlausibleTokens(int64(cacheCrTok)),
		ClampPlausibleTokens(int64(cacheRdTok))
}

func clampedUsageTokenCountersWithReasoning(
	parsed usagefacts.ParsedTokenUsage,
) (inputTok, outputTok, cacheCrTok, cacheRdTok, reasoningTok int) {
	inputTok, outputTok, cacheCrTok, cacheRdTok, reasoningTok = parsedUsageTokenCountersWithReasoning(parsed)
	return ClampPlausibleTokens(int64(inputTok)),
		ClampPlausibleTokens(int64(outputTok)),
		ClampPlausibleTokens(int64(cacheCrTok)),
		ClampPlausibleTokens(int64(cacheRdTok)),
		ClampPlausibleTokens(int64(reasoningTok))
}

// usageLookupModel returns the canonical model used to price a usage row.
// Runtime aliases resolve to their fixed or timestamp-selected catalog
// model; all other model names pass through unchanged.
func usageLookupModel(model, ts string) string {
	if canonical := pricingpkg.CanonicalModelForTimestamp(model, ts); canonical != "" {
		return canonical
	}
	return model
}

func usagePricingTimestamp(ts string) time.Time {
	parsed, _ := time.Parse(time.RFC3339Nano, ts)
	return parsed
}

func dailyUsageAmounts(
	r dailyUsageScanRow, pricing *export.PricingResolver,
) (
	inputTok, outputTok, cacheCrTok, cacheRdTok int,
	cost, savings money.Money,
	unpriced bool, err error,
) {
	fact, _ := dailyUsageFact(r)
	if r.webSearchRequests.Valid {
		fact.WebSearchRequests = int64(max(int(r.webSearchRequests.Int64), 0))
	}
	inputTok = int(fact.InputTokens)
	outputTok = int(fact.OutputTokens)
	cacheCrTok = int(fact.CacheCreationTokens)
	cacheRdTok = int(fact.CacheReadTokens)
	priced, err := priceUsageFact(usagePriceInput{
		Fact: fact, Timestamp: r.pricingTS, ReportedModel: r.model,
		ProviderID: r.providerID,
	}, pricing)
	if err != nil {
		return 0, 0, 0, 0, money.Money{}, money.Money{}, false, err
	}
	// Record the exact lookup behind the charge, including provider billing
	// adjustments, rather than resolving the row again for provenance.
	switch {
	case priced.Reported > 0:
		pricing.RecordResolvedReported(r.model, priced.PricedModel, priced.lookup)
	case priced.ComputedRequest == 0 && priced.ComputedAggregate == 0:
		// A cost-only row whose recorded cost lost to the catalog is not a
		// priced request.
		pricing.RecordResolvedComputed(r.model, priced.PricedModel, priced.lookup)
	default:
		RecordComputedUsagePricing(
			pricing, r.model, priced.PricedModel, priced.lookup, fact.RequestScoped,
			inputTok, cacheCrTok, cacheRdTok,
		)
	}
	unpriced = priced.Reported == 0 && !priced.lookup.OK && HasUsageTokens(inputTok, outputTok, int(fact.ReasoningTokens), cacheCrTok, cacheRdTok)
	cost = priced.Cost
	savings = priced.Savings
	return
}

func dailyUsageRowTokens(
	r dailyUsageScanRow,
) (inputTok, outputTok, cacheCrTok, cacheRdTok, reasoningTok int) {
	fact, _ := dailyUsageFact(r)
	return int(fact.InputTokens), int(fact.OutputTokens),
		int(fact.CacheCreationTokens), int(fact.CacheReadTokens),
		int(fact.ReasoningTokens)
}

func dailyUsageFact(r dailyUsageScanRow) (usagefacts.Fact, bool) {
	if r.usageSource == "message" {
		return usagefacts.FromMessage(usagefacts.MessageInput{
			Ordinal: int(r.messageOrdinal.Int64), Role: "assistant",
			Timestamp: r.pricingTS, Model: r.model, ProviderID: r.providerID,
			TokenUsage:      r.tokenJSON,
			ClaudeMessageID: r.claudeMessageID,
			ClaudeRequestID: r.claudeRequestID,
			SourceUUID:      r.sourceUUID,
		})
	}
	var ordinal *int
	if r.messageOrdinal.Valid {
		value := int(r.messageOrdinal.Int64)
		ordinal = &value
	}
	var reportedCost *int64
	if r.cost.Valid {
		value := r.cost.Int64
		reportedCost = &value
	}
	return usagefacts.FromEvent(usagefacts.EventInput{
		AccountBilling: r.sessionID == "",
		MessageOrdinal: ordinal, Source: r.usageSource,
		Timestamp: r.pricingTS, Model: r.model, ProviderID: r.providerID,
		CostStatus: r.costStatus, CostSource: r.costSource,
		DedupKey:                 r.usageDedupKey,
		InputTokens:              int64(r.inputTokens),
		OutputTokens:             int64(r.outputTokens),
		ReasoningTokens:          int64(r.reasoningTokens),
		CacheCreationTokens:      int64(r.cacheCreationInputTokens),
		CacheReadTokens:          int64(r.cacheReadInputTokens),
		ReportedCostMicrodollars: reportedCost,
	})
}

// UsageRowIsRequestScoped reports whether a usage row is one provider request,
// either by its source or because it is attached to a message.
func UsageRowIsRequestScoped(
	usageSource string, messageOrdinal sql.NullInt64,
) bool {
	return UsageSourceIsRequestScoped(usageSource) || messageOrdinal.Valid
}

// UsageSourceIsRequestScoped reports whether a usage source represents one
// provider request even when the provider cannot attach it to a message.
// The policy lives in usagefacts so fact construction and row scanning
// cannot drift apart.
func UsageSourceIsRequestScoped(source string) bool {
	return usagefacts.SourceIsRequestScoped(source)
}

// RecordComputedUsagePricing records a computed cost as a per-request or
// aggregate pricing resolution.
func RecordComputedUsagePricing(
	pricing *export.PricingResolver,
	reportedModel, pricedModel string,
	lookup export.PricingLookup,
	requestScoped bool,
	inputTokens, cacheWriteTokens, cacheReadTokens int,
) {
	if requestScoped {
		pricing.RecordResolvedComputedRequest(
			reportedModel,
			pricedModel,
			lookup,
			inputTokens,
			cacheWriteTokens,
			cacheReadTokens,
		)
		return
	}
	pricing.RecordResolvedComputedAggregate(
		reportedModel, pricedModel, lookup)
}

func (db *DB) loadTopSessionMetadata(
	ctx context.Context, sessionIDs []string,
) (map[string]topSessionMetadata, error) {
	out := make(map[string]topSessionMetadata, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}

	placeholders := make([]string, len(sessionIDs))
	args := make([]any, len(sessionIDs))
	for i, id := range sessionIDs {
		placeholders[i] = "?"
		args[i] = id
	}

	query := `
SELECT
	id,
	COALESCE(NULLIF(COALESCE(display_name, session_name), ''), NULLIF(first_message, ''), NULLIF(project, ''), id) AS display_name,
	agent,
	project,
	COALESCE(started_at, '') AS started_at,
	machine,
	group_key,
	COALESCE(session_name, '')
FROM sessions
WHERE id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying top session metadata: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		var meta topSessionMetadata
		if err := rows.Scan(
			&id,
			&meta.displayName,
			&meta.agent,
			&meta.project,
			&meta.startedAt,
			&meta.machine,
			&meta.groupKey,
			&meta.sessionName,
		); err != nil {
			return nil, fmt.Errorf("scanning top session metadata: %w", err)
		}
		out[id] = meta
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating top session metadata: %w", err)
	}
	return out, nil
}

// DailyUsageEntry holds token counts and cost for one day.
type DailyUsageEntry struct {
	// Preserve original names when model breakdowns are grouped.
	UnpricedModels      []string           `json:"unpricedModels,omitempty"`
	Date                string             `json:"date"`
	InputTokens         int                `json:"inputTokens"`
	OutputTokens        int                `json:"outputTokens"`
	CacheCreationTokens int                `json:"cacheCreationTokens"`
	CacheReadTokens     int                `json:"cacheReadTokens"`
	TotalCost           money.Money        `json:"totalCost"`
	ModelsUsed          []string           `json:"modelsUsed"`
	ModelBreakdowns     []ModelBreakdown   `json:"modelBreakdowns"`
	ProjectBreakdowns   []ProjectBreakdown `json:"projectBreakdowns"`
	AgentBreakdowns     []AgentBreakdown   `json:"agentBreakdowns"`
	MachineBreakdowns   []MachineBreakdown `json:"machineBreakdowns"`
	BranchBreakdowns    []BranchBreakdown  `json:"branchBreakdowns"`
}

func (e DailyUsageEntry) MarshalJSON() ([]byte, error) {
	type alias DailyUsageEntry
	out := alias(e)
	if out.ModelsUsed == nil {
		out.ModelsUsed = []string{}
	}
	if out.ModelBreakdowns == nil {
		out.ModelBreakdowns = []ModelBreakdown{}
	}
	if out.ProjectBreakdowns == nil {
		out.ProjectBreakdowns = []ProjectBreakdown{}
	}
	if out.AgentBreakdowns == nil {
		out.AgentBreakdowns = []AgentBreakdown{}
	}
	if out.MachineBreakdowns == nil {
		out.MachineBreakdowns = []MachineBreakdown{}
	}
	if out.BranchBreakdowns == nil {
		out.BranchBreakdowns = []BranchBreakdown{}
	}
	return json.Marshal(out)
}

// ModelBreakdown holds per-model token and cost breakdown.
type ModelBreakdown struct {
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
	ModelName           string      `json:"modelName"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// ProjectBreakdown is the per-project slice of a day's usage.
type ProjectBreakdown struct {
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
	ProjectKey          string      `json:"project_key"`
	Project             string      `json:"project"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// AgentBreakdown is the per-agent slice of a day's usage.
type AgentBreakdown struct {
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
	Agent               string      `json:"agent"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// MachineBreakdown is the per-source-machine slice of a day's usage.
type MachineBreakdown struct {
	MachineName         string      `json:"machineName"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// BranchBreakdown is keyed by the raw (project, branch) pair.
type BranchBreakdown struct {
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
	ProjectKey          string      `json:"project_key"`
	Project             string      `json:"project"`
	Branch              string      `json:"branch"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// SortBranchBreakdowns orders breakdowns by cost descending, then project,
// then branch. All backends must emit breakdowns in this order.
func SortBranchBreakdowns(bbd []BranchBreakdown) {
	sort.Slice(bbd, func(i, j int) bool {
		if bbd[i].Cost.Microdollars != bbd[j].Cost.Microdollars {
			return bbd[i].Cost.Microdollars > bbd[j].Cost.Microdollars
		}
		if bbd[i].Project != bbd[j].Project {
			return bbd[i].Project < bbd[j].Project
		}
		return bbd[i].Branch < bbd[j].Branch
	})
}

// UsageTotals holds aggregate token and cost totals.
type UsageTotals struct {
	InputTokens           int         `json:"inputTokens"`
	OutputTokens          int         `json:"outputTokens"`
	CacheCreationTokens   int         `json:"cacheCreationTokens"`
	CacheReadTokens       int         `json:"cacheReadTokens"`
	TotalCost             money.Money `json:"totalCost"`
	CopilotAICredits      float64     `json:"copilotAICredits,omitzero"`
	CopilotUnpricedModels []string    `json:"copilotUnpricedModels,omitempty"`
	// CacheSavings is the net dollar delta vs an uncached run:
	// cache reads save (input_rate - cache_read_rate) per token,
	// cache creations cost (input_rate - cache_creation_rate)
	// per token (usually negative because creation is billed
	// above the input rate). Computed from per-model rates so
	// mixed-model workloads get the right number, not a fixed
	// Sonnet proxy.
	CacheSavings money.Money `json:"cacheSavings"`
}

// DailyUsageResult wraps the daily entries and totals.
type DailyUsageResult struct {
	UnpricedModels []string                          `json:"unpricedModels,omitempty"`
	CatchingUp     bool                              `json:"catchingUp,omitempty,omitzero"`
	Pairwise       *UsagePairwiseSides               `json:"-"`
	SchemaVersion  int                               `json:"schema_version,omitempty"`
	Pricing        *export.PricingBlock              `json:"pricing,omitempty"`
	Projects       map[string]export.ProjectMapEntry `json:"projects"`
	Daily          []DailyUsageEntry                 `json:"daily"`
	Totals         UsageTotals                       `json:"totals"`
	SessionCounts  UsageSessionCounts                `json:"sessionCounts,omitempty"`
}

// UsagePairwiseValue contains a ranking value's totals and distinct sessions.
// Inexact means filtering can select a duplicate omitted by the ranking.
type UsagePairwiseValue struct {
	Totals   UsageTotals
	Sessions []string
	Inexact  bool
}

// UsagePairwiseValues accumulates ranking totals and ordered session memberships.
type UsagePairwiseValues map[string]UsagePairwiseValue

// AddTotals marks overflowing sums inexact so callers use a filtered read.
func (values UsagePairwiseValues) AddTotals(name string, totals UsageTotals) {
	value := values[name]
	value.Totals.InputTokens += totals.InputTokens
	value.Totals.OutputTokens += totals.OutputTokens
	value.Totals.CacheCreationTokens += totals.CacheCreationTokens
	value.Totals.CacheReadTokens += totals.CacheReadTokens
	var err error
	value.Totals.TotalCost, err = money.Add(value.Totals.TotalCost, totals.TotalCost)
	value.Inexact = value.Inexact || err != nil
	values[name] = value
}

// AddSession requires session IDs in sorted order, so adjacent repeats suffice.
func (values UsagePairwiseValues) AddSession(name, sessionID string) {
	if sessionID == "" {
		return
	}
	value := values[name]
	if n := len(value.Sessions); n == 0 || value.Sessions[n-1] != sessionID {
		value.Sessions = append(value.Sessions, sessionID)
		values[name] = value
	}
}

// MarkInexact requires a filtered read for this value.
func (values UsagePairwiseValues) MarkInexact(name string) {
	value := values[name]
	value.Inexact = true
	values[name] = value
}

// UsagePairwiseSides is immutable once attached to a daily usage result.
type UsagePairwiseSides struct {
	Models, Projects UsagePairwiseValues
}

// NewUsagePairwiseSides creates the side totals and membership maps.
func NewUsagePairwiseSides() *UsagePairwiseSides {
	return &UsagePairwiseSides{Models: make(UsagePairwiseValues), Projects: make(UsagePairwiseValues)}
}

// AddBucket records token totals and allocated project cost.
func (s *UsagePairwiseSides) AddBucket(model, project string, totals UsageTotals) {
	cost := totals.TotalCost
	totals.TotalCost = money.Money{}
	s.Models.AddTotals(model, totals)
	if project != "" {
		totals.TotalCost = cost
		s.Projects.AddTotals(project, totals)
	}
}

// AddEstimate records the cost used by model-filtered reads.
func (s *UsagePairwiseSides) AddEstimate(model string, cost money.Money) {
	s.Models.AddTotals(model, UsageTotals{TotalCost: cost})
}

// AddMembership records a session for each applicable dimension.
func (s *UsagePairwiseSides) AddMembership(model, project, sessionID string) {
	s.Models.AddSession(model, sessionID)
	if project != "" {
		s.Projects.AddSession(project, sessionID)
	}
}

// MarkDifference records losing values whose filtered winner can differ.
func (s *UsagePairwiseSides) MarkDifference(model, project, winnerModel, winnerProject string) {
	if model != winnerModel {
		s.Models.MarkInexact(model)
	}
	if project != winnerProject {
		s.Projects.MarkInexact(project)
	}
}

// AddUnpriced records a row without a rate and requires a filtered read for its
// model, because a later session total can drop the row from unpriced.
func (s *UsagePairwiseSides) AddUnpriced(unpriced UnpricedUsage, session, date, model, project, agent, branch string, attributed bool) {
	unpriced.Add(session, date, model, project, agent, branch, attributed)
	if s != nil {
		s.Models.MarkInexact(model)
	}
}

// Side combines raw ranking values, including session unions for model groups.
// A filtered read must supply values whose totals cannot be derived exactly.
func (s *UsagePairwiseSides) Side(dimension string, values []string) (DailyUsageResult, bool) {
	if s == nil {
		return DailyUsageResult{}, false
	}
	entries := s.Models
	if dimension == "project" {
		entries = s.Projects
	}
	var result DailyUsageResult
	sessions := make(map[string]struct{})
	for _, value := range values {
		entry := entries[value]
		if entry.Inexact {
			return DailyUsageResult{}, false
		}
		t := &result.Totals
		t.InputTokens += entry.Totals.InputTokens
		t.OutputTokens += entry.Totals.OutputTokens
		t.CacheCreationTokens += entry.Totals.CacheCreationTokens
		t.CacheReadTokens += entry.Totals.CacheReadTokens
		var err error
		t.TotalCost, err = money.Add(t.TotalCost, entry.Totals.TotalCost)
		if err != nil {
			return DailyUsageResult{}, false
		}
		for _, id := range entry.Sessions {
			sessions[id] = struct{}{}
		}
	}
	result.SessionCounts.Total = len(sessions)
	return result, true
}

// Clone copies the slices and maps that usage response builders mutate.
func (r DailyUsageResult) Clone() DailyUsageResult {
	r.Daily = slices.Clone(r.Daily)
	for i := range r.Daily {
		r.Daily[i].ProjectBreakdowns = slices.Clone(r.Daily[i].ProjectBreakdowns)
		r.Daily[i].BranchBreakdowns = slices.Clone(r.Daily[i].BranchBreakdowns)
	}
	r.Projects = maps.Clone(r.Projects)
	r.SessionCounts.ByProject = maps.Clone(r.SessionCounts.ByProject)
	r.SessionCounts.ByAgent = maps.Clone(r.SessionCounts.ByAgent)
	return r
}

func SanitizeDailyUsageProjectLabelsWithCatalog(
	result *DailyUsageResult,
	projects map[string]export.ProjectMapEntry,
) {
	for i := range result.Daily {
		for j := range result.Daily[i].ProjectBreakdowns {
			raw := result.Daily[i].ProjectBreakdowns[j].Project
			result.Daily[i].ProjectBreakdowns[j].ProjectKey = export.ProjectKeyForEntry(projects[raw])
			result.Daily[i].ProjectBreakdowns[j].Project = export.SafeProjectDisplayLabel(raw)
		}
		for j := range result.Daily[i].BranchBreakdowns {
			raw := result.Daily[i].BranchBreakdowns[j].Project
			result.Daily[i].BranchBreakdowns[j].ProjectKey = export.ProjectKeyForEntry(projects[raw])
			result.Daily[i].BranchBreakdowns[j].Project = export.SafeProjectDisplayLabel(raw)
		}
	}
	if result.SessionCounts.ByProject != nil {
		byProject := make(map[string]int, len(result.SessionCounts.ByProject))
		for raw, count := range result.SessionCounts.ByProject {
			key := export.ProjectKeyForEntry(projects[raw])
			if key != "" {
				byProject[key] += count
			}
		}
		result.SessionCounts.ByProject = byProject
	}
}

// loadPricingMap reads the model_pricing table into a map for
// in-memory joins. This is much faster than a SQL LEFT JOIN
// on every row of the daily usage scan, since the pricing
// table is tiny and repeated resolver lookups are cached.
func (db *DB) loadPricingMap(
	ctx context.Context,
) ([]export.EffectivePricingRow, error) {
	return db.loadPricingMapFrom(ctx, db.getReader())
}

func (db *DB) loadPricingMapFrom(
	ctx context.Context, q sessionExportQuerier,
) ([]export.EffectivePricingRow, error) {
	prices, err := listModelPricingFrom(ctx, q)
	if err != nil {
		return nil, err
	}

	fallback := FallbackRateMap()
	out := make(map[string]export.ModelRates)
	for _, p := range prices {
		rates := ModelPricingRates(p)
		rates.Source = ModelPricingSource(p.ModelPattern, rates, fallback)
		out[p.ModelPattern] = rates
	}

	if len(out) == 0 {
		for model, rates := range db.emptyCatalogPricing {
			rates.Bands = append([]export.PricingBand(nil), rates.Bands...)
			out[model] = rates
		}
	}
	for model, cp := range db.customPricing {
		if cp.PriceAs != "" {
			continue
		}
		rates := export.ModelRates{
			InputPerMTok: money.Money{
				Microdollars: cp.InputMicrodollarsPerMTok,
			},
			OutputPerMTok: money.Money{
				Microdollars: cp.OutputMicrodollarsPerMTok,
			},
			CacheWritePerMTok: money.Money{
				Microdollars: cp.CacheCreationMicrodollarsPerMTok,
			},
			CacheWrite1hPerMTok: money.Money{
				Microdollars: cp.CacheCreation1hMicrodollarsPerMTok,
			},
			CacheReadPerMTok: money.Money{
				Microdollars: cp.CacheReadMicrodollarsPerMTok,
			},
		}
		rates.Source = export.PricingRowSourceCustom
		out[model] = rates
	}
	for model, rates := range db.effectivePricing {
		rates.Bands = append([]export.PricingBand(nil), rates.Bands...)
		out[model] = rates
	}
	genAI, err := genAIEffectivePricingRow(ctx, q)
	if err != nil {
		return nil, err
	}
	rows := PricingMapRows(out)
	return append(rows, genAI), nil
}

func genAIEffectivePricingRow(
	ctx context.Context, q sessionExportQuerier,
) (export.EffectivePricingRow, error) {
	stored, err := getGenAIPricingFrom(ctx, q)
	if err != nil {
		return export.EffectivePricingRow{}, err
	}
	return GenAIEffectivePricingRow(stored)
}

// FallbackRateMap converts the embedded fallback pricing into rates keyed by
// model pattern, tagged as embedded.
func FallbackRateMap() map[string]export.ModelRates {
	return export.FallbackRateMap()
}

// ModelPricingRates converts a stored pricing row to rates. An unparseable
// UpdatedAt becomes nil.
func ModelPricingRates(p ModelPricing) export.ModelRates {
	var updatedAt *time.Time
	if p.UpdatedAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, p.UpdatedAt); err == nil {
			t := parsed.UTC()
			updatedAt = &t
		}
	}
	return export.ModelRates{
		InputPerMTok:        p.InputPerMTok,
		OutputPerMTok:       p.OutputPerMTok,
		CacheWritePerMTok:   p.CacheCreationPerMTok,
		CacheWrite1hPerMTok: p.CacheCreation1hPerMTok,
		CacheReadPerMTok:    p.CacheReadPerMTok,
		UpdatedAt:           updatedAt,
		Bands:               storedPricingBands(p.Bands),
	}
}

func storedPricingBands(bands []PricingBand) []export.PricingBand {
	out := make([]export.PricingBand, len(bands))
	for i, band := range bands {
		var updatedAt *time.Time
		if parsed, err := time.Parse(time.RFC3339Nano, band.UpdatedAt); err == nil {
			t := parsed.UTC()
			updatedAt = &t
		}
		out[i] = export.PricingBand{
			AboveInputTokens:    band.AboveInputTokens,
			InputPerMTok:        band.InputPerMTok,
			OutputPerMTok:       band.OutputPerMTok,
			CacheWritePerMTok:   band.CacheCreationPerMTok,
			CacheWrite1hPerMTok: band.CacheCreation1hPerMTok,
			CacheReadPerMTok:    band.CacheReadPerMTok,
			UpdatedAt:           updatedAt,
		}
	}
	return out
}

// ModelPricingSource reports embedded when rates and bands equal the fallback
// entry for model, and fetched otherwise.
func ModelPricingSource(
	model string, rates export.ModelRates, fallback map[string]export.ModelRates,
) export.PricingRowSource {
	if f, ok := fallback[model]; ok &&
		f.InputPerMTok == rates.InputPerMTok &&
		f.OutputPerMTok == rates.OutputPerMTok &&
		f.CacheWritePerMTok == rates.CacheWritePerMTok &&
		f.CacheWrite1hPerMTok == rates.CacheWrite1hPerMTok &&
		f.CacheReadPerMTok == rates.CacheReadPerMTok &&
		exportPricingBandsEqual(f.Bands, rates.Bands) {
		return export.PricingRowSourceEmbedded
	}
	return export.PricingRowSourceFetched
}

func exportPricingBandsEqual(a, b []export.PricingBand) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].AboveInputTokens != b[i].AboveInputTokens ||
			a[i].InputPerMTok != b[i].InputPerMTok ||
			a[i].OutputPerMTok != b[i].OutputPerMTok ||
			a[i].CacheWritePerMTok != b[i].CacheWritePerMTok ||
			a[i].CacheWrite1hPerMTok != b[i].CacheWrite1hPerMTok ||
			a[i].CacheReadPerMTok != b[i].CacheReadPerMTok {
			return false
		}
	}
	return true
}

// PricingMapRows converts a rate map to effective pricing rows without
// copying bands.
func PricingMapRows(
	in map[string]export.ModelRates,
) []export.EffectivePricingRow {
	out := make([]export.EffectivePricingRow, 0, len(in))
	for pattern, rates := range in {
		out = append(out, export.EffectivePricingRow{
			ModelPattern: pattern,
			Rates:        rates,
		})
	}
	return out
}

// PaddedUTCBound pads a UTC timestamp by hours to cover timezone
// offsets. Positive hours pad forward, negative pad backward.
func PaddedUTCBound(ts string, hours int) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	padded := t.Add(time.Duration(hours) * time.Hour)
	if padded.Year() < 1 {
		padded = time.Date(1, time.January, 1, 0, 0, 0, 0, time.UTC)
	}
	return padded.Format(time.RFC3339)
}

// UsageBucket accumulates token counts and cost for one aggregation key.
// It is shared across backends so their aggregation paths stay identical.
type UsageBucket struct {
	InputTok  int
	OutputTok int
	CacheCr   int
	CacheRd   int
	Cost      money.Money
}

// AddUsageBucket adds b into the bucket stored under key, field by field.
func AddUsageBucket[K comparable](m map[K]UsageBucket, key K, b UsageBucket) error {
	cur := m[key]
	cur.InputTok += b.InputTok
	cur.OutputTok += b.OutputTok
	cur.CacheCr += b.CacheCr
	cur.CacheRd += b.CacheRd
	var err error
	cur.Cost, err = money.Add(cur.Cost, b.Cost)
	if err != nil {
		return fmt.Errorf("summing daily usage breakdown cost: %w", err)
	}
	m[key] = cur
	return nil
}

// getDailyUsageLegacy is the wide-row test oracle for the facts-backed path.
// Production callers enter through GetDailyUsage in usage_cache_daily.go.
// It scans messages with non-empty token_usage JSON blobs,
// parses them in Go (faster than SQLite's json_extract per row),
// joins against an in-memory pricing map, and buckets by
// local date.
func (db *DB) getDailyUsageLegacy(
	ctx context.Context, f UsageFilter,
) (DailyUsageResult, error) {
	loc := f.Location()

	pricing, err := db.loadPricingMap(ctx)
	if err != nil {
		return DailyUsageResult{},
			fmt.Errorf("loading pricing: %w", err)
	}
	rateResolver := export.NewPricingResolver(pricing)

	// Filter on usage timestamp (not only session started_at) so
	// long-lived sessions that span date boundaries are included.
	// Pad by +/-14h to cover all timezone offsets; the actual
	// date filtering happens post-query via LocalDate.
	bounds := usageBoundsForFilter(f)
	query, rowsArgs := dailyUsageRowsSQLForBounds(
		f, bounds, db.hasCursorUsageTable(ctx))
	query, args := snapshotRankedDailyUsageRowsSQL(query, rowsArgs, f, bounds)
	query = dailyUsageRowSelectFromSnapshotRowsWithBreakdowns(
		query, f.Breakdowns, f.BranchBreakdowns,
	)
	query += ` ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC`

	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return DailyUsageResult{},
			fmt.Errorf("querying daily usage: %w", err)
	}
	defer rows.Close()

	type sessionCost struct {
		estimated     map[usageCostAllocationKey]money.Money
		authoritative *money.Money
	}

	accum := make(map[usageCostAllocationKey]*UsageBucket)
	unpriced := UnpricedUsage{}
	sessionCosts := make(map[string]sessionCost)
	useAuthoritativeCost := !f.HasModelFilter()

	seen := make(map[activity.UsageDedupToken]struct{})
	var seenSessions map[string]UsageSessionInfo
	if !f.SkipSessionCounts {
		seenSessions = make(map[string]UsageSessionInfo)
	}
	projectLabels := make(map[string]struct{})

	// totalSavings is the running sum of per-message cache
	// savings using each row's actual per-model rates. We sum
	// at the message level instead of deriving from totals
	// later because the rate mix varies per workload and a
	// single fallback rate would misreport mixed-model periods.
	var totalSavings money.Money

	for rows.Next() {
		r, scanErr := scanDailyUsageRowWithBreakdowns(
			rows, f.Breakdowns, f.BranchBreakdowns,
		)
		if scanErr != nil {
			return DailyUsageResult{},
				fmt.Errorf("scanning daily usage row: %w", scanErr)
		}

		date := LocalDate(r.ts, loc)
		if f.From != "" && date < f.From {
			continue
		}
		if f.To != "" && date > f.To {
			continue
		}
		// Dedup AFTER the date filter so out-of-range rows
		// (pulled in by the ±14h timezone padding) don't mark
		// a key as seen and suppress the in-range duplicate.
		if !activity.KeepSessionUsageRow(seen, r.UsageIdentity()) {
			continue
		}

		if seenSessions != nil && r.sessionID != "" {
			if _, ok := seenSessions[r.sessionID]; !ok {
				seenSessions[r.sessionID] = UsageSessionInfo{
					Project: r.project,
					Agent:   r.agent,
				}
			}
		}
		if r.project != "" {
			projectLabels[r.project] = struct{}{}
		}

		inputTok, outputTok, cacheCrTok, cacheRdTok, cost, savings, missing, priceErr := dailyUsageAmounts(r, rateResolver)
		if priceErr != nil {
			return DailyUsageResult{}, priceErr
		}
		totalSavings, priceErr = money.Add(totalSavings, savings)
		if priceErr != nil {
			return DailyUsageResult{}, fmt.Errorf(
				"summing daily usage cache savings: %w", priceErr)
		}

		// Leave gitBranch out of the accumulator key unless breakdowns are
		// requested, so a plain totals query still sums one row per
		// (date, project, agent, model) instead of splitting by branch too.
		gitBranch := ""
		branchAttributed := f.BranchBreakdowns && r.usageSource != "cursor"
		if branchAttributed {
			gitBranch = r.gitBranch
		}
		key := usageCostAllocationKey{
			date: date, project: r.project,
			agent: r.agent, machine: r.machine, model: r.model,
			providerID: r.providerID,
			gitBranch:  gitBranch, branchAttributed: branchAttributed,
		}
		b, ok := accum[key]
		if !ok {
			b = &UsageBucket{}
			accum[key] = b
		}
		b.InputTok += inputTok
		b.OutputTok += outputTok
		b.CacheCr += cacheCrTok
		b.CacheRd += cacheRdTok

		if missing {
			unpriced.Add(r.sessionID, key.date, key.model, key.project, key.agent, key.gitBranch, key.branchAttributed)
		}
		sc := sessionCosts[r.sessionID]
		if sc.estimated == nil {
			sc.estimated = make(map[usageCostAllocationKey]money.Money)
		}
		sc.estimated[key], priceErr = money.Add(sc.estimated[key], cost)
		if priceErr != nil {
			return DailyUsageResult{}, fmt.Errorf(
				"summing daily usage session cost: %w", priceErr)
		}
		if useAuthoritativeCost &&
			r.costSource == CopilotReportedCostSource && r.cost.Valid {
			v := money.Money{Microdollars: r.cost.Int64}
			sc.authoritative = &v
			rateResolver.RecordUnattributedReported()
		}
		sessionCosts[r.sessionID] = sc
	}
	if err := rows.Err(); err != nil {
		return DailyUsageResult{},
			fmt.Errorf("iterating daily usage rows: %w", err)
	}
	sessionIDs := make([]string, 0, len(sessionCosts))
	for sessionID := range sessionCosts {
		sessionIDs = append(sessionIDs, sessionID)
	}
	sort.Strings(sessionIDs)
	for _, sessionID := range sessionIDs {
		sc := sessionCosts[sessionID]
		if sc.authoritative != nil {
			delete(unpriced, sessionID)
			costs := allocateUsageCostByKey(*sc.authoritative, sc.estimated)
			for key, cost := range costs {
				b := accum[key]
				if b == nil {
					b = &UsageBucket{}
					accum[key] = b
				}
				b.Cost, err = money.Add(b.Cost, cost)
				if err != nil {
					return DailyUsageResult{}, fmt.Errorf(
						"summing allocated daily usage cost: %w", err)
				}
			}
		} else {
			for key, cost := range sc.estimated {
				b := accum[key]
				if b == nil {
					b = &UsageBucket{}
					accum[key] = b
				}
				b.Cost, err = money.Add(b.Cost, cost)
				if err != nil {
					return DailyUsageResult{}, fmt.Errorf(
						"summing estimated daily usage cost: %w", err)
				}
			}
		}
	}

	// Two paths: without breakdowns (CLI, fast) and with breakdowns
	// (web UI). The fast path uses the original (date, model)
	// grouping with no extra column reads. The breakdown path adds
	// project/agent/branch dimensions and builds four decomposition slices.

	if !f.Breakdowns && !f.BranchBreakdowns {
		// Fast path: group by (date, model) only.
		type dateModelKey struct {
			date  string
			model string
		}
		type modelAccum struct {
			inputTok  int
			outputTok int
			cacheCr   int
			cacheRd   int
			cost      money.Money
		}
		dm := make(map[dateModelKey]*modelAccum)
		for key, b := range accum {
			dmk := dateModelKey{date: key.date, model: key.model}
			ma, ok := dm[dmk]
			if !ok {
				ma = &modelAccum{}
				dm[dmk] = ma
			}
			ma.inputTok += b.InputTok
			ma.outputTok += b.OutputTok
			ma.cacheCr += b.CacheCr
			ma.cacheRd += b.CacheRd
			ma.cost, err = money.Add(ma.cost, b.Cost)
			if err != nil {
				return DailyUsageResult{}, fmt.Errorf(
					"summing daily model cost: %w", err)
			}
		}

		type dayData struct {
			models map[string]*modelAccum
		}
		days := make(map[string]*dayData)
		for key, ma := range dm {
			dd, ok := days[key.date]
			if !ok {
				dd = &dayData{
					models: make(map[string]*modelAccum),
				}
				days[key.date] = dd
			}
			dd.models[key.model] = ma
		}

		dateKeys := make([]string, 0, len(days))
		for d := range days {
			dateKeys = append(dateKeys, d)
		}
		sort.Strings(dateKeys)

		daily := make([]DailyUsageEntry, 0, len(dateKeys))
		var totals UsageTotals

		for _, date := range dateKeys {
			dd, ok := days[date]
			if !ok || dd == nil {
				continue
			}
			var entry DailyUsageEntry
			entry.Date = date

			modelNames := make([]string, 0, len(dd.models))
			for m := range dd.models {
				modelNames = append(modelNames, m)
			}
			sort.Slice(modelNames, func(i, j int) bool {
				left := dd.models[modelNames[i]]
				right := dd.models[modelNames[j]]
				if left == nil || right == nil {
					return left != nil
				}
				ci := left.cost
				cj := right.cost
				if ci.Microdollars != cj.Microdollars {
					return ci.Microdollars > cj.Microdollars
				}
				return modelNames[i] < modelNames[j]
			})
			entry.ModelsUsed = modelNames
			mbd := make(
				[]ModelBreakdown, 0, len(modelNames),
			)
			for _, m := range modelNames {
				ma, ok := dd.models[m]
				if !ok || ma == nil {
					continue
				}
				entry.InputTokens += ma.inputTok
				entry.OutputTokens += ma.outputTok
				entry.CacheCreationTokens += ma.cacheCr
				entry.CacheReadTokens += ma.cacheRd
				entry.TotalCost, err = money.Add(entry.TotalCost, ma.cost)
				if err != nil {
					return DailyUsageResult{}, fmt.Errorf(
						"summing daily entry cost: %w", err)
				}
				mbd = append(mbd, ModelBreakdown{
					ModelName:           m,
					InputTokens:         ma.inputTok,
					OutputTokens:        ma.outputTok,
					CacheCreationTokens: ma.cacheCr,
					CacheReadTokens:     ma.cacheRd,
					Cost:                ma.cost,
				})
			}
			entry.ModelBreakdowns = mbd
			daily = append(daily, entry)

			totals.InputTokens += entry.InputTokens
			totals.OutputTokens += entry.OutputTokens
			totals.CacheCreationTokens += entry.CacheCreationTokens
			totals.CacheReadTokens += entry.CacheReadTokens
			totals.TotalCost, err = money.Add(totals.TotalCost, entry.TotalCost)
			if err != nil {
				return DailyUsageResult{}, fmt.Errorf(
					"summing daily usage total: %w", err)
			}
		}

		if daily == nil {
			daily = []DailyUsageEntry{}
		}
		totals.CacheSavings = totalSavings
		totals.CopilotUnpricedModels = unpriced.CreditModels()

		var aiCredits float64
		for key, b := range accum {
			aiCredits += AICreditsFromCost(key.agent, b.Cost)
		}
		if aiCredits > 0 {
			totals.CopilotAICredits = aiCredits
		}
		var sessionCounts UsageSessionCounts
		if seenSessions != nil {
			sessionCounts = NewUsageSessionCounts(seenSessions)
		}
		projects, err := db.BuildProjectIdentityMap(ctx,
			SortedKeys(projectLabels))
		if err != nil {
			return DailyUsageResult{}, err
		}
		projectRows := DailyUsageResult{Daily: daily, SessionCounts: sessionCounts}
		namesWithoutPrices := unpriced.Mark(daily)
		SanitizeDailyUsageProjectLabelsWithCatalog(&projectRows, projects)
		daily = projectRows.Daily
		sessionCounts = projectRows.SessionCounts
		pricingBlock, err := rateResolver.BuildBlock()
		if err != nil {
			return DailyUsageResult{}, fmt.Errorf(
				"building pricing block: %w", err)
		}
		return DailyUsageResult{
			SchemaVersion:  export.UsageDailySchemaVersion,
			Pricing:        &pricingBlock,
			Projects:       export.ProjectMapForWire(projects),
			Daily:          daily,
			UnpricedModels: namesWithoutPrices,
			Totals:         totals,
			SessionCounts:  sessionCounts,
		}, nil
	}

	// Breakdown path: single walk builds model/project/agent/branch maps.
	type branchMapKey struct {
		project string
		branch  string
	}
	type dayMaps struct {
		models   map[string]UsageBucket
		projects map[string]UsageBucket
		agents   map[string]UsageBucket
		machines map[string]UsageBucket
		branches map[branchMapKey]UsageBucket
	}
	days := make(map[string]*dayMaps, 64)
	for key, b := range accum {
		dm, ok := days[key.date]
		if !ok {
			dm = &dayMaps{
				models:   make(map[string]UsageBucket, 4),
				projects: make(map[string]UsageBucket, 8),
				agents:   make(map[string]UsageBucket, 4),
				machines: make(map[string]UsageBucket, 4),
				branches: make(map[branchMapKey]UsageBucket, 8),
			}
			days[key.date] = dm
		}
		if err := AddUsageBucket(dm.models, key.model, *b); err != nil {
			return DailyUsageResult{}, err
		}
		if f.Breakdowns {
			if err := AddUsageBucket(dm.projects, key.project, *b); err != nil {
				return DailyUsageResult{}, err
			}
			if err := AddUsageBucket(dm.agents, key.agent, *b); err != nil {
				return DailyUsageResult{}, err
			}
			if err := AddUsageBucket(dm.machines, key.machine, *b); err != nil {
				return DailyUsageResult{}, err
			}
		}
		if f.BranchBreakdowns && key.branchAttributed {
			if err := AddUsageBucket(dm.branches, branchMapKey{
				project: key.project,
				branch:  key.gitBranch,
			}, *b); err != nil {
				return DailyUsageResult{}, err
			}
		}
	}

	dateKeys := make([]string, 0, len(days))
	for d := range days {
		dateKeys = append(dateKeys, d)
	}
	sort.Strings(dateKeys)

	daily := make([]DailyUsageEntry, 0, len(dateKeys))
	var totals UsageTotals

	for _, date := range dateKeys {
		dm, ok := days[date]
		if !ok || dm == nil {
			continue
		}
		var entry DailyUsageEntry
		entry.Date = date

		modelNames := make([]string, 0, len(dm.models))
		for m := range dm.models {
			modelNames = append(modelNames, m)
		}
		sort.Slice(modelNames, func(i, j int) bool {
			left := dm.models[modelNames[i]]
			right := dm.models[modelNames[j]]
			ci := left.Cost
			cj := right.Cost
			if ci.Microdollars != cj.Microdollars {
				return ci.Microdollars > cj.Microdollars
			}
			return modelNames[i] < modelNames[j]
		})
		entry.ModelsUsed = modelNames
		mbd := make(
			[]ModelBreakdown, 0, len(modelNames),
		)
		for _, m := range modelNames {
			b, ok := dm.models[m]
			if !ok {
				continue
			}
			entry.InputTokens += b.InputTok
			entry.OutputTokens += b.OutputTok
			entry.CacheCreationTokens += b.CacheCr
			entry.CacheReadTokens += b.CacheRd
			entry.TotalCost, err = money.Add(entry.TotalCost, b.Cost)
			if err != nil {
				return DailyUsageResult{}, fmt.Errorf(
					"summing daily breakdown entry cost: %w", err)
			}
			mbd = append(mbd, ModelBreakdown{
				ModelName:           m,
				InputTokens:         b.InputTok,
				OutputTokens:        b.OutputTok,
				CacheCreationTokens: b.CacheCr,
				CacheReadTokens:     b.CacheRd,
				Cost:                b.Cost,
			})
		}
		entry.ModelBreakdowns = mbd

		pbd := make(
			[]ProjectBreakdown, 0, len(dm.projects),
		)
		for p, b := range dm.projects {
			pbd = append(pbd, ProjectBreakdown{
				Project:             p,
				InputTokens:         b.InputTok,
				OutputTokens:        b.OutputTok,
				CacheCreationTokens: b.CacheCr,
				CacheReadTokens:     b.CacheRd,
				Cost:                b.Cost,
			})
		}
		sort.Slice(pbd, func(i, j int) bool {
			if pbd[i].Cost.Microdollars != pbd[j].Cost.Microdollars {
				return pbd[i].Cost.Microdollars > pbd[j].Cost.Microdollars
			}
			return pbd[i].Project < pbd[j].Project
		})
		entry.ProjectBreakdowns = pbd

		abd := make(
			[]AgentBreakdown, 0, len(dm.agents),
		)
		for a, b := range dm.agents {
			abd = append(abd, AgentBreakdown{
				Agent:               a,
				InputTokens:         b.InputTok,
				OutputTokens:        b.OutputTok,
				CacheCreationTokens: b.CacheCr,
				CacheReadTokens:     b.CacheRd,
				Cost:                b.Cost,
			})
		}
		sort.Slice(abd, func(i, j int) bool {
			if abd[i].Cost.Microdollars != abd[j].Cost.Microdollars {
				return abd[i].Cost.Microdollars > abd[j].Cost.Microdollars
			}
			return abd[i].Agent < abd[j].Agent
		})
		entry.AgentBreakdowns = abd

		machineBreakdowns := make(
			[]MachineBreakdown, 0, len(dm.machines),
		)
		for machine, b := range dm.machines {
			machineBreakdowns = append(machineBreakdowns, MachineBreakdown{
				MachineName:         machine,
				InputTokens:         b.InputTok,
				OutputTokens:        b.OutputTok,
				CacheCreationTokens: b.CacheCr,
				CacheReadTokens:     b.CacheRd,
				Cost:                b.Cost,
			})
		}
		sort.Slice(machineBreakdowns, func(i, j int) bool {
			if machineBreakdowns[i].Cost.Microdollars != machineBreakdowns[j].Cost.Microdollars {
				return machineBreakdowns[i].Cost.Microdollars > machineBreakdowns[j].Cost.Microdollars
			}
			return machineBreakdowns[i].MachineName < machineBreakdowns[j].MachineName
		})
		entry.MachineBreakdowns = machineBreakdowns

		bbd := make(
			[]BranchBreakdown, 0, len(dm.branches),
		)
		for bk, b := range dm.branches {
			bbd = append(bbd, BranchBreakdown{
				Project:             bk.project,
				Branch:              bk.branch,
				InputTokens:         b.InputTok,
				OutputTokens:        b.OutputTok,
				CacheCreationTokens: b.CacheCr,
				CacheReadTokens:     b.CacheRd,
				Cost:                b.Cost,
			})
		}
		SortBranchBreakdowns(bbd)
		entry.BranchBreakdowns = bbd

		daily = append(daily, entry)

		totals.InputTokens += entry.InputTokens
		totals.OutputTokens += entry.OutputTokens
		totals.CacheCreationTokens += entry.CacheCreationTokens
		totals.CacheReadTokens += entry.CacheReadTokens
		totals.TotalCost, err = money.Add(totals.TotalCost, entry.TotalCost)
		if err != nil {
			return DailyUsageResult{}, fmt.Errorf(
				"summing daily breakdown total: %w", err)
		}
	}

	if daily == nil {
		daily = []DailyUsageEntry{}
	}

	totals.CacheSavings = totalSavings
	totals.CopilotUnpricedModels = unpriced.CreditModels()

	var aiCredits float64
	for key, b := range accum {
		aiCredits += AICreditsFromCost(key.agent, b.Cost)
	}
	if aiCredits > 0 {
		totals.CopilotAICredits = aiCredits
	}

	var sessionCounts UsageSessionCounts
	if seenSessions != nil {
		sessionCounts = NewUsageSessionCounts(seenSessions)
	}
	projects, err := db.BuildProjectIdentityMap(ctx, SortedKeys(projectLabels))
	if err != nil {
		return DailyUsageResult{}, err
	}
	projectRows := DailyUsageResult{Daily: daily, SessionCounts: sessionCounts}
	namesWithoutPrices := unpriced.Mark(daily)
	SanitizeDailyUsageProjectLabelsWithCatalog(&projectRows, projects)
	daily = projectRows.Daily
	sessionCounts = projectRows.SessionCounts
	pricingBlock, err := rateResolver.BuildBlock()
	if err != nil {
		return DailyUsageResult{}, fmt.Errorf(
			"building pricing block: %w", err)
	}
	return DailyUsageResult{
		SchemaVersion:  export.UsageDailySchemaVersion,
		Pricing:        &pricingBlock,
		Projects:       export.ProjectMapForWire(projects),
		Daily:          daily,
		UnpricedModels: namesWithoutPrices,
		Totals:         totals,
		SessionCounts:  sessionCounts,
	}, nil
}

// TopSessionEntry is one row in the "top sessions by cost" result.
type TopSessionEntry struct {
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
	Machine             string      `json:"machine,omitempty"`
	GroupKey            string      `json:"groupKey,omitempty"`
	SessionName         string      `json:"-"`
	GroupLabel          string      `json:"groupLabel,omitempty"`
	SessionID           string      `json:"sessionId"`
	DisplayName         string      `json:"displayName"`
	Agent               string      `json:"agent"`
	Project             string      `json:"project"`
	StartedAt           string      `json:"startedAt"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	TotalTokens         int         `json:"totalTokens"`
	Cost                money.Money `json:"cost"`
}

// GroupTopSessions merges grouped runs and preserves individual sessions.
func GroupTopSessions(entries []TopSessionEntry, limit int, sortBy string, tokenTypes UsageTokenTypes) ([]TopSessionEntry, error) {
	type key struct{ project, machine, group string }
	type group struct {
		TopSessionEntry
		started, labelStarted     time.Time
		sessionID, labelSessionID string
	}
	grouped := make(map[key]*group)
	out := make([]TopSessionEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.GroupKey == "" {
			out = append(out, entry)
			continue
		}
		// Unparseable timestamps count as zero time.
		started, _ := time.Parse(time.RFC3339Nano, entry.StartedAt)
		k := key{entry.Project, entry.Machine, entry.GroupKey}
		row := grouped[k]
		if row == nil {
			row = &group{
				Machine: entry.Machine, Project: entry.Project, GroupKey: entry.GroupKey, Agent: entry.Agent, StartedAt: entry.StartedAt,
				started: started, sessionID: entry.SessionID,
			}
			grouped[k] = row
		}
		if err := addTopSessionTotals(&row.TopSessionEntry, entry); err != nil {
			return nil, err
		}
		if started.After(row.started) || started.Equal(row.started) && entry.SessionID > row.sessionID {
			row.StartedAt = entry.StartedAt
			row.started, row.sessionID = started, entry.SessionID
		}
		label := parser.HermesCronJobName(entry.GroupKey, entry.SessionName)
		if label != "" && (row.GroupLabel == "" || started.After(row.labelStarted) || started.Equal(row.labelStarted) && entry.SessionID > row.labelSessionID) {
			row.GroupLabel = label
			row.labelStarted, row.labelSessionID = started, entry.SessionID
		}
	}
	for _, row := range grouped {
		row.DisplayName = row.GroupLabel
		if row.DisplayName == "" {
			row.DisplayName, _, _ = strings.Cut(row.GroupKey, ":")
		}
		out = append(out, row.TopSessionEntry)
	}
	sortTopSessions(out, sortBy, tokenTypes)
	limit = min(len(out), normalizeTopSessionsLimit(limit))
	ranked := out[:limit]
	if len(ranked) < len(out) {
		var remainder TopSessionEntry
		for _, row := range out[len(ranked):] {
			if err := addTopSessionTotals(&remainder, row); err != nil {
				return nil, err
			}
		}
		ranked = append(ranked, remainder)
	}
	return ranked, nil
}

func addTopSessionTotals(dst *TopSessionEntry, src TopSessionEntry) error {
	dst.Unpriced = dst.Unpriced || src.Unpriced
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CacheCreationTokens += src.CacheCreationTokens
	dst.CacheReadTokens += src.CacheReadTokens
	dst.TotalTokens += src.TotalTokens
	var err error
	dst.Cost, err = money.Add(dst.Cost, src.Cost)
	return err
}

// TopSessionsSortCost and TopSessionsSortTokens select top-session ranking.
const (
	TopSessionsSortCost   = "cost"
	TopSessionsSortTokens = "tokens"
)

// SortAndLimitTopSessions ranks entries by cost (default) or tokens, then
// applies the bounded limit. Ties break by session ID for stable results.
func SortAndLimitTopSessions(
	result []TopSessionEntry, limit int, sortBy string,
	tokenTypes UsageTokenTypes,
) []TopSessionEntry {
	sortTopSessions(result, sortBy, tokenTypes)
	limit = normalizeTopSessionsLimit(limit)
	if len(result) > limit {
		return result[:limit]
	}
	return result
}

func normalizeTopSessionsLimit(limit int) int {
	if limit <= 0 {
		return 20
	}
	return min(limit, 100)
}

func sortTopSessions(result []TopSessionEntry, sortBy string, tokenTypes UsageTokenTypes) {
	byTokens := strings.EqualFold(sortBy, TopSessionsSortTokens)
	sort.Slice(result, func(i, j int) bool {
		if byTokens {
			left := tokenTypes.Total(
				result[i].InputTokens,
				result[i].OutputTokens,
				result[i].CacheCreationTokens,
				result[i].CacheReadTokens,
			)
			right := tokenTypes.Total(
				result[j].InputTokens,
				result[j].OutputTokens,
				result[j].CacheCreationTokens,
				result[j].CacheReadTokens,
			)
			if left != right {
				return left > right
			}
		} else if result[i].Cost.Microdollars != result[j].Cost.Microdollars {
			return result[i].Cost.Microdollars > result[j].Cost.Microdollars
		}
		if result[i].SessionID != result[j].SessionID {
			return result[i].SessionID < result[j].SessionID
		}
		if result[i].Project != result[j].Project {
			return result[i].Project < result[j].Project
		}
		if result[i].GroupKey != result[j].GroupKey {
			return result[i].GroupKey < result[j].GroupKey
		}
		return result[i].Machine < result[j].Machine
	})
}

// getTopSessionsByCostLegacy is the wide-row test oracle for the facts path.
func (db *DB) getTopSessionsByCostLegacy(
	ctx context.Context, f UsageFilter, limit int,
) ([]TopSessionEntry, error) {
	pricing, err := db.loadPricingMap(ctx)
	if err != nil {
		return nil,
			fmt.Errorf("loading pricing: %w", err)
	}
	rateResolver := export.NewPricingResolver(pricing)

	query, args := topSessionsUsageRowQuery(f)
	// Deterministic order so the dedup "winner" (the session
	// that gets credit for a duplicate message.id + request.id
	// pair) is stable across runs: earliest timestamp wins,
	// then session_id, then message ordinal.
	query += ` ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC`

	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil,
			fmt.Errorf("querying top sessions: %w", err)
	}
	defer rows.Close()

	loc := f.Location()

	type sessAccum struct {
		unpriced          bool
		inputTokens       int
		outputTokens      int
		cacheCreateTokens int
		cacheReadTokens   int
		totalTokens       int
		cost              money.Money
		authoritativeCost *money.Money
	}

	accum := make(map[string]*sessAccum)
	// Track insertion order for stable iteration.
	var order []string

	// Dedup duplicate usage rows across fork/subagent
	// boundaries so per-session totals match the aggregate
	// totals from GetDailyUsage. Same key and ordering rules.
	seen := make(map[activity.UsageDedupToken]struct{})

	for rows.Next() {
		r, err := scanDailyUsageRow(rows)
		if err != nil {
			return nil,
				fmt.Errorf("scanning top sessions row: %w", err)
		}

		// Post-query date filter (same as GetDailyUsage).
		date := LocalDate(r.ts, loc)
		if f.From != "" && date < f.From {
			continue
		}
		if f.To != "" && date > f.To {
			continue
		}
		// Dedup AFTER the date filter, matching GetDailyUsage,
		// so out-of-range rows pulled in by the ±14h padding
		// don't claim a key and suppress the in-range duplicate.
		if !activity.KeepSessionUsageRow(seen, r.UsageIdentity()) {
			continue
		}

		inputTok, outputTok, cacheCrTok, cacheRdTok, cost, _, missing, priceErr := dailyUsageAmounts(r, rateResolver)
		if priceErr != nil {
			return nil, priceErr
		}

		sa, ok := accum[r.sessionID]
		if !ok {
			sa = &sessAccum{}
			accum[r.sessionID] = sa
			order = append(order, r.sessionID)
		}
		sa.unpriced = sa.unpriced || missing
		sa.inputTokens += inputTok
		sa.outputTokens += outputTok
		sa.cacheCreateTokens += cacheCrTok
		sa.cacheReadTokens += cacheRdTok
		sa.totalTokens += inputTok + outputTok + cacheCrTok + cacheRdTok
		sa.cost, priceErr = money.Add(sa.cost, cost)
		if priceErr != nil {
			return nil, fmt.Errorf("summing top-session cost: %w", priceErr)
		}
		if !f.HasModelFilter() &&
			r.costSource == CopilotReportedCostSource && r.cost.Valid {
			v := money.Money{Microdollars: r.cost.Int64}
			sa.authoritativeCost = &v
		}
	}
	if err := rows.Err(); err != nil {
		return nil,
			fmt.Errorf("iterating top sessions rows: %w", err)
	}
	result := make([]TopSessionEntry, 0, len(order))
	for _, id := range order {
		sa, ok := accum[id]
		if !ok || sa == nil {
			continue
		}
		result = append(result, TopSessionEntry{
			Unpriced:            sa.unpriced && sa.authoritativeCost == nil,
			SessionID:           id,
			DisplayName:         id,
			InputTokens:         sa.inputTokens,
			OutputTokens:        sa.outputTokens,
			CacheCreationTokens: sa.cacheCreateTokens,
			CacheReadTokens:     sa.cacheReadTokens,
			TotalTokens:         sa.totalTokens,
			Cost: func() money.Money {
				if sa.authoritativeCost != nil {
					return *sa.authoritativeCost
				}
				return sa.cost
			}(),
		})
	}

	result = SortAndLimitTopSessions(
		result, limit, f.TopSessionsSort, f.TopSessionsTokenTypes,
	)

	sessionIDs := make([]string, len(result))
	for i := range result {
		sessionIDs[i] = result[i].SessionID
	}
	metadata, err := db.loadTopSessionMetadata(ctx, sessionIDs)
	if err != nil {
		return nil, err
	}
	for i := range result {
		if meta, ok := metadata[result[i].SessionID]; ok {
			result[i].DisplayName = meta.displayName
			result[i].Agent = meta.agent
			result[i].Project = meta.project
			result[i].StartedAt = meta.startedAt
			result[i].Machine = meta.machine
			result[i].GroupKey = meta.groupKey
			result[i].SessionName = meta.sessionName
		}
	}

	return result, nil
}

// SessionOutputTotalForUsage returns the session output total reported by
// usage views. Sessions parsed before ClaudeSplitResponseDataVersion still
// carry duplicate snapshots of a split response in their stored total, so
// that duplicate amount is removed on read. Later sessions already store the
// response once, and so does a session marked stale for a full reparse: that
// marker keeps dataVersion-1, which is still at or above
// ClaudeSplitResponseDataVersion.
func SessionOutputTotalForUsage(
	storedOutputTokens, deduplicatedOutputTokens, dataVersion int,
) int {
	if dataVersion < ClaudeSplitResponseDataVersion {
		return max(storedOutputTokens-deduplicatedOutputTokens, 0)
	}
	return max(storedOutputTokens, 0)
}

// SessionUsage is the per-session token + cost summary returned by
// the `session usage` command. Cost is an estimate from the
// model_pricing catalog unless an agent reported cost directly
// (usage_events.cost_microdollars). Cost is non-zero only when HasCost is
// true; a partial total (some models unpriced) is never emitted.
type SessionUsage struct {
	SessionID         string      `json:"session_id"`
	Agent             string      `json:"agent"`
	Project           string      `json:"project"`
	TotalOutputTokens int         `json:"total_output_tokens"`
	PeakContextTokens int         `json:"peak_context_tokens"`
	HasTokenData      bool        `json:"has_token_data"`
	Cost              money.Money `json:"cost"`
	HasCost           bool        `json:"has_cost"`
	// CostUSD is a deprecated compatibility alias for
	// Cost.Microdollars/1e6, kept during a deprecation window for
	// consumers (such as roborev) still reading the pre-v0.39
	// cost_usd field. It is present exactly when HasCost is true and
	// always equals Cost expressed in dollars; it will be removed in
	// a future release. New consumers should read cost.microdollars.
	CostUSD        *float64          `json:"cost_usd,omitempty"`
	CostSource     export.CostSource `json:"cost_source,omitempty"`
	AICredits      float64           `json:"ai_credits,omitzero"`
	Models         []string          `json:"models"`
	UnpricedModels []string          `json:"unpriced_models,omitempty"`
	BreakdownCount int               `json:"breakdown_count"`
	// TokenBreakdownComplete records whether every included session with
	// positive token evidence contributed a canonical usage row. It is an
	// internal projection guard and is not part of the session-usage response.
	TokenBreakdownComplete bool `json:"-"`
	// SubagentCount is how many subagent descendant sessions were folded
	// into this result. It is zero (and omitted) for own-session results,
	// which is what GetSessionUsage always returns; only the
	// presentation-time combining in internal/service sets it.
	SubagentCount int                          `json:"subagent_count,omitzero"`
	Breakdown     []SessionUsageBreakdownEntry `json:"breakdown"`
	// RecordedCost compares Cost with the cost the agent recorded, over the
	// breakdown rows that carry one. Nil without a breakdown or when no row
	// has a recorded cost; see SummarizeRecordedCost.
	RecordedCost *SessionRecordedCost `json:"recorded_cost,omitempty"`
	// SessionTotal is the usage total the agent recorded for the queried
	// session as a whole, such as Claude Code's cost-state. Its
	// subagent_scope says whether it covers subagents, so compare it with
	// a result that includes them only when the scope is "included". It is
	// never part of Cost or the token totals.
	SessionTotal *SessionUsageTotal `json:"session_total,omitempty"`
	// PlanUsage is the session's plan usage and live-capture coverage
	// row, nil when it has none. Responses carry it as the separate
	// plan_usage and capture_coverage objects (see
	// SessionPlanUsage.PlanUsageView), so the token and cost fields above
	// keep their meaning.
	PlanUsage *SessionPlanUsage `json:"-"`
}

type SessionUsageBreakdownEntry struct {
	Ordinal        int    `json:"ordinal"`
	MessageOrdinal *int   `json:"message_ordinal,omitempty"`
	Source         string `json:"source"`
	Label          string `json:"label"`
	Timestamp      string `json:"timestamp"`
	Model          string `json:"model"`
	// SubagentSessionID names the subagent descendant session this row
	// came from. Empty (and omitted) for the queried session's own rows,
	// so `source` keeps its existing meaning.
	SubagentSessionID        string `json:"subagent_session_id,omitempty"`
	InputTokens              int    `json:"input_tokens"`
	OutputTokens             int    `json:"output_tokens"`
	CacheCreationInputTokens int    `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int    `json:"cache_read_input_tokens"`
	// WebSearchRequests is how many Anthropic server-side web searches
	// this row was billed for, at export.WebSearchRequestMicrodollars
	// each. Omitted when the row performed none, which is every row for
	// every provider that does not report server tool use.
	WebSearchRequests int         `json:"web_search_requests,omitzero"`
	Cost              money.Money `json:"cost"`
	HasCost           bool        `json:"has_cost"`
	// RecordedCost is the cost the agent recorded for this row, when it
	// recorded one. Cost prices the row from the catalog unless the catalog
	// has no rate for the model and RecordedCost is above zero.
	RecordedCost *money.Money `json:"recorded_cost,omitempty"`
	// RecordedCostPriced reports that RecordedCost is the row's Cost
	// because the catalog has no rate for its model.
	RecordedCostPriced bool `json:"recorded_cost_priced,omitzero"`
}

// SessionRecordedCost compares AgentsView's cost with the cost the agent
// recorded, over the breakdown rows that carry a recorded cost.
type SessionRecordedCost struct {
	// Recorded is the sum of the agent's own figures.
	Recorded money.Money `json:"recorded"`
	// Computed is AgentsView's cost for the same rows: the catalog price,
	// or the recorded cost for rows the catalog cannot price.
	Computed money.Money `json:"computed"`
	// Difference is Computed minus Recorded.
	Difference money.Money `json:"difference"`
	Rows       int         `json:"rows"`
	// FallbackRows is how many rows the recorded cost priced because the
	// catalog has no rate for their model.
	FallbackRows int `json:"fallback_rows"`
	// UnpricedRows is how many rows neither the catalog nor a recorded cost
	// above zero could price. Computed still includes their known fees.
	UnpricedRows int `json:"unpriced_rows"`
}

// SummarizeRecordedCost compares computed and recorded cost over the
// breakdown rows that carry a recorded cost. It returns nil when no row
// does.
func SummarizeRecordedCost(entries []SessionUsageBreakdownEntry) (*SessionRecordedCost, error) {
	var out *SessionRecordedCost
	for _, entry := range entries {
		if entry.RecordedCost == nil {
			continue
		}
		if out == nil {
			out = &SessionRecordedCost{}
		}
		out.Rows++
		var err error
		if out.Recorded, err = money.Add(out.Recorded, *entry.RecordedCost); err != nil {
			return nil, fmt.Errorf("summing recorded cost: %w", err)
		}
		// An unpriced row can still carry a known fee, such as web searches.
		if out.Computed, err = money.Add(out.Computed, entry.Cost); err != nil {
			return nil, fmt.Errorf("summing computed cost: %w", err)
		}
		if !entry.HasCost {
			out.UnpricedRows++
		}
		if entry.RecordedCostPriced {
			out.FallbackRows++
		}
	}
	if out != nil {
		difference, err := money.Sub(out.Computed, out.Recorded)
		if err != nil {
			return nil, fmt.Errorf("comparing recorded cost: %w", err)
		}
		out.Difference = difference
	}
	return out, nil
}

// SessionUsageBreakdownLabel renders a breakdown row's human label. It is
// shared so every backend (and the presentation-time subagent combiner)
// produces the same label for the same row.
func SessionUsageBreakdownLabel(messageOrdinal *int, source string) string {
	if messageOrdinal != nil {
		if source == "message" {
			return fmt.Sprintf("Prompt %d", *messageOrdinal+1)
		}
		return fmt.Sprintf("Step %d", *messageOrdinal+1)
	}
	if source != "" {
		return source
	}
	return "usage"
}

// sessionRowCost computes one usage row's cost and reports whether
// it was priced and whether it contributes to the estimate. A row
// contributes when it carries an explicit cost, any tokens, or any billed
// web search requests. It does an explicit map lookup so callers can
// distinguish "unpriced" from "$0".
//
// The web search fee is added on top of the token cost, and only when the
// row's cost is computed: an explicitly reported cost is authoritative for
// the whole row and is assumed to already settle its server tool use. An
// unpriced model still gets the fee, because the fee is a known amount of
// real spend regardless of what the model's token rates are; priced stays
// false so the row is still reported as an incomplete estimate.
func sessionRowCost(
	r usageScanRow, pricing *export.PricingResolver,
) (cost money.Money, priced, contributes bool, err error) {
	tokens := extractUsageRowTokens(
		r.usageSource, r.tokenUsage(),
		r.inputTokens, r.outputTokens,
		r.cacheCreationInputTokens, r.cacheReadInputTokens, r.reasoningTokens,
	)
	cost, priced, contributes, _, err = priceUsageRowTokens(
		r.providerID, r.model, r.pricingTS,
		tokens, scanRowWebSearchRequests(r),
		UsageRowIsRequestScoped(r.usageSource, r.messageOrdinal),
		r.cost, r.costStatus, pricing, nil,
	)
	return cost, priced, contributes, err
}

func sessionUsageBreakdownEntryWithWebSearchRequests(
	r usageScanRow,
	ordinal int,
	cost money.Money,
	priced bool,
	webSearches int,
) SessionUsageBreakdownEntry {
	tokens := extractUsageRowTokens(
		r.usageSource, r.tokenUsage(),
		r.inputTokens, r.outputTokens,
		r.cacheCreationInputTokens, r.cacheReadInputTokens, r.reasoningTokens,
	)
	entry := SessionUsageBreakdownEntry{
		Ordinal:                  ordinal,
		Source:                   r.usageSource,
		Label:                    sessionUsageBreakdownLabel(r),
		Timestamp:                r.ts,
		Model:                    r.model,
		InputTokens:              tokens.input,
		OutputTokens:             tokens.output,
		CacheCreationInputTokens: tokens.cacheCreation,
		CacheReadInputTokens:     tokens.cacheRead,
		WebSearchRequests:        webSearches,
		Cost:                     cost,
		HasCost:                  priced,
	}
	if r.messageOrdinal.Valid {
		messageOrdinal := int(r.messageOrdinal.Int64)
		entry.MessageOrdinal = &messageOrdinal
	}
	return entry
}

func sessionUsageBreakdownLabel(r usageScanRow) string {
	return SessionUsageBreakdownLabel(
		NullInt64Pointer(r.messageOrdinal), r.usageSource)
}

// getSessionUsageLegacy is the wide-row test oracle. It starts from GetSession
// (so metadata and session-level
// token aggregates are reported even when there are no per-message
// usage rows), then aggregates cost over the session's own usage
// rows. Dedup is intra-session only; this reports the session's own
// usage, which can diverge from the dashboard's cross-session
// credited total for fork/subagent sessions. Returns (nil, nil) when
// the session does not exist. BreakdownCount is always populated;
// per-row Breakdown entries are built only when includeBreakdown is
// true so callers that need just the totals avoid the row payload.
func (db *DB) getSessionUsageLegacy(
	ctx context.Context, sessionID string, includeBreakdown bool,
) (*SessionUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess, err := db.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, nil
	}

	query := usageRowSelect() + ` AND u.session_id = ?
		ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC,
		u.usage_source ASC,
		u.usage_dedup_key ASC`
	rows, err := db.getReader().QueryContext(ctx, query, sessionID)
	if err != nil {
		return nil, fmt.Errorf("querying session usage: %w", err)
	}
	defer rows.Close()

	var cost money.Money
	var authoritativeCost *money.Money
	var hasComputedCost, hasReportedCost bool
	contributing := false
	allPriced := true
	modelsSet := make(map[string]struct{})
	unpricedSet := make(map[string]struct{})
	breakdown := make([]SessionUsageBreakdownEntry, 0)
	breakdownCount := 0

	var usageRows []usageScanRow
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, scanErr := scanUsageRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scanning session usage row: %w", scanErr)
		}
		usageRows = append(usageRows, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session usage rows: %w", err)
	}
	// A session without usage rows has nothing to price.
	var rateResolver *export.PricingResolver
	if len(usageRows) > 0 {
		pricing, err := db.loadPricingMap(ctx)
		if err != nil {
			return nil, fmt.Errorf("loading pricing: %w", err)
		}
		rateResolver = export.NewPricingResolver(pricing)
	}
	snapshotRows := make([]activity.UsageRow, len(usageRows))
	for i, r := range usageRows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var outputTokens int
		if r.usageSource == "message" {
			_, outputTokens, _, _ = clampedUsageTokenCounters(r.tokenUsage())
		} else {
			_, outputTokens, _, _ = UsageEventRowTokens(
				r.usageSource,
				r.inputTokens, r.outputTokens,
				r.cacheCreationInputTokens, r.cacheReadInputTokens)
		}
		snapshotRows[i] = activity.UsageRow{
			SessionID:         r.sessionID,
			Timestamp:         r.ts,
			MessageOrdinal:    UsageRowMessageOrdinal(r.messageOrdinal),
			OutputTokens:      outputTokens,
			WebSearchRequests: scanRowWebSearchRequests(r),
			ClaudeMessageID:   r.claudeMessageID,
			ClaudeRequestID:   r.claudeRequestID,
		}
	}
	snapshotMask, _, snapshotWebSearchRequests, err := activity.ClaudeSnapshotSurvivorSelectionContext(ctx, snapshotRows)
	if err != nil {
		return nil, err
	}
	deduplicatedOutputTokens := 0
	if sess.DataVersion < ClaudeSplitResponseDataVersion {
		for i := range usageRows {
			if !snapshotMask[i] {
				deduplicatedOutputTokens += snapshotRows[i].OutputTokens
			}
		}
	}
	seen := make(map[activity.UsageDedupToken]struct{})
	for i, r := range usageRows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Duplicate snapshots of one Claude response are priced once. Older
		// sessions still carry those duplicates in their stored total, so
		// that total is corrected below.
		if !snapshotMask[i] {
			continue
		}
		if !activity.KeepSessionUsageRow(seen, r.UsageIdentity()) {
			continue
		}

		sessionCost, rowCostInput := extractAuthoritativeSessionCost(r.costSource, r.cost, nil)
		authoritative := sessionCost != nil
		if authoritative {
			authoritativeCost = sessionCost
		}
		tokens := extractUsageRowTokens(
			r.usageSource, r.tokenUsage(),
			r.inputTokens, r.outputTokens,
			r.cacheCreationInputTokens, r.cacheReadInputTokens, r.reasoningTokens,
		)
		c, priced, contributes, usedReported, priceErr := priceUsageRowTokens(
			r.providerID, r.model, r.pricingTS,
			tokens, snapshotWebSearchRequests[i],
			UsageRowIsRequestScoped(r.usageSource, r.messageOrdinal),
			rowCostInput, r.costStatus, rateResolver, nil,
		)
		if priceErr != nil {
			return nil, priceErr
		}
		if !contributes {
			continue
		}
		contributing = true
		modelsSet[r.model] = struct{}{}
		if !authoritative {
			if usedReported {
				hasReportedCost = true
			} else {
				hasComputedCost = true
			}
		}
		if priced {
			cost, priceErr = money.Add(cost, c)
			if priceErr != nil {
				return nil, fmt.Errorf("summing session usage cost: %w", priceErr)
			}
		} else {
			allPriced = false
			unpricedSet[r.model] = struct{}{}
		}
		breakdownCount++
		if includeBreakdown {
			entry := sessionUsageBreakdownEntryWithWebSearchRequests(
				r, breakdownCount, c, priced, snapshotWebSearchRequests[i])
			entry.RecordedCost, entry.RecordedCostPriced = RecordedRowCost(
				r.cost, r.costStatus, sql.NullInt64{Int64: c.Microdollars, Valid: usedReported})
			breakdown = append(breakdown, entry)
		}
	}
	if authoritativeCost != nil && len(breakdown) > 0 {
		weights := make([]money.Money, len(breakdown))
		for i := range breakdown {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			weights[i] = breakdown[i].Cost
		}
		costs, err := export.AllocateCostByWeightContext(
			ctx, *authoritativeCost, weights,
		)
		if err != nil {
			return nil, err
		}
		for i := range breakdown {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			breakdown[i].Cost = costs[i]
			breakdown[i].HasCost = true
		}
	}

	models, err := sortedSetKeysContext(ctx, modelsSet)
	if err != nil {
		return nil, err
	}
	out := &SessionUsage{
		SessionID: sess.ID,
		Agent:     sess.Agent,
		Project:   sess.Project,
		TotalOutputTokens: SessionOutputTotalForUsage(
			sess.TotalOutputTokens, deduplicatedOutputTokens, sess.DataVersion),
		PeakContextTokens: sess.PeakContextTokens,
		HasTokenData:      sess.HasTotalOutputTokens || sess.HasPeakContextTokens,
		Models:            models,
		HasCost:           authoritativeCost != nil || (contributing && allPriced),
		BreakdownCount:    breakdownCount,
		Breakdown:         breakdown,
	}
	if out.HasCost {
		if authoritativeCost != nil {
			out.Cost = *authoritativeCost
			out.CostSource = export.CostSourceReported
		} else {
			out.Cost = cost
			out.CostSource = export.CombinedCostSource(hasComputedCost, hasReportedCost)
		}
		out.AICredits = AICreditsFromCost(sess.Agent, out.Cost)
	}
	out.CostUSD = CostUSDFromCost(out.HasCost, out.Cost)
	out.PlanUsage, err = sessionPlanUsageWithQuerier(ctx, db.getReader(), sess.ID)
	if err != nil {
		return nil, err
	}
	out.SessionTotal, err = sessionUsageTotalWithQuerier(ctx, db.getReader(), sess.ID)
	if err != nil {
		return nil, err
	}
	if len(unpricedSet) > 0 {
		out.UnpricedModels, err = sortedSetKeysContext(ctx, unpricedSet)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func sortedSetKeysContext(
	ctx context.Context, set map[string]struct{},
) ([]string, error) {
	out := make([]string, 0, len(set))
	for k := range set {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	if err := stableSortContext(ctx, out, func(a, b string) bool { return a < b }); err != nil {
		return nil, err
	}
	return out, nil
}

// UsageSessionCounts holds distinct session counts grouped by
// project and agent over a filter range.
type UsageSessionCounts struct {
	Total     int            `json:"total"`
	ByProject map[string]int `json:"byProject"`
	ByAgent   map[string]int `json:"byAgent"`
}

type UsageSessionInfo struct {
	Project string
	Agent   string
}

func NewUsageSessionCounts(
	seen map[string]UsageSessionInfo,
) UsageSessionCounts {
	out := UsageSessionCounts{
		Total:     len(seen),
		ByProject: make(map[string]int),
		ByAgent:   make(map[string]int),
	}
	for _, info := range seen {
		out.ByProject[info.Project]++
		out.ByAgent[info.Agent]++
	}
	return out
}

// getUsageSessionCountsLegacy is the wide-row test oracle. Sessions spanning
// multiple days count
// once. Soft-deleted sessions are excluded via
// usageMessageEligibility.
//
// Like GetDailyUsage and GetTopSessionsByCost, this query pads
// the UTC bounds by +/-14h and applies a post-query LocalDate
// filter so timezone-boundary messages are counted correctly.
func (db *DB) getUsageSessionCountsLegacy(
	ctx context.Context, f UsageFilter,
) (UsageSessionCounts, error) {
	query, args := topSessionsUsageRowQuery(f)
	// Deterministic ordering so the Claude dedup winner — the
	// session that "owns" a shared message — is stable across
	// runs. Matches GetDailyUsage / GetTopSessionsByCost so all
	// three queries agree on which session gets credit.
	query += ` ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC`

	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return UsageSessionCounts{},
			fmt.Errorf("querying session counts: %w", err)
	}
	defer rows.Close()

	loc := f.Location()

	// Track which sessions pass the LocalDate filter via a
	// set of seen session IDs. Each session is counted once
	// regardless of how many qualifying messages it has.
	type sessInfo struct {
		project string
		agent   string
	}
	seen := make(map[string]sessInfo)

	// Usage dedup mirrors GetDailyUsage: if a session only
	// qualifies because of rows that duplicate an earlier
	// session's usage (fork/subagent replays), that session
	// should NOT be counted. Otherwise sessionCounts would
	// disagree with the deduped token totals.
	dedup := make(map[activity.UsageDedupToken]struct{})

	for rows.Next() {
		r, err := scanDailyUsageRow(rows)
		if err != nil {
			return UsageSessionCounts{},
				fmt.Errorf("scanning session counts: %w", err)
		}

		// Post-query date filter (same as GetDailyUsage).
		date := LocalDate(r.ts, loc)
		if f.From != "" && date < f.From {
			continue
		}
		if f.To != "" && date > f.To {
			continue
		}

		// Dedup AFTER the date filter, matching the other two
		// queries so ±14h padding rows don't claim keys.
		if !activity.KeepSessionUsageRow(dedup, r.UsageIdentity()) {
			continue
		}

		if _, ok := seen[r.sessionID]; !ok {
			seen[r.sessionID] = sessInfo{
				project: r.project,
				agent:   r.agent,
			}
		}
	}
	if err := rows.Err(); err != nil {
		return UsageSessionCounts{},
			fmt.Errorf("iterating session counts: %w", err)
	}

	out := UsageSessionCounts{
		Total:     len(seen),
		ByProject: make(map[string]int),
		ByAgent:   make(map[string]int),
	}
	for _, info := range seen {
		out.ByProject[info.project]++
		out.ByAgent[info.agent]++
	}

	return out, nil
}

// getUsageMatchingSessionCountLegacy is the wide-row test oracle for sessions
// that match the usage filter
// even when they have no token-bearing usage rows. Bounded ranges are
// resolved against the timestamps of the sessions' messages/usage_events
// rows (falling back to s.started_at for rows with no timestamp of their
// own), the same shape usageRowsSQLForBounds uses, so a session whose
// started_at/ended_at fall outside the window but whose message activity
// falls inside it is still counted.
func (db *DB) getUsageMatchingSessionCountLegacy(
	ctx context.Context, f UsageFilter,
) (int, error) {
	bounds := usageBoundsForFilter(f)

	if !bounds.bounded() {
		where, args := f.appendUsageSessionFilterClauses(usageSessionEligibility, nil)
		where, args = f.appendUsageMatchingActivityClauses(where, args)

		var count int
		err := db.getReader().QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sessions s WHERE `+where, args...).Scan(&count)
		if err != nil {
			return 0, fmt.Errorf("querying matching usage sessions: %w", err)
		}
		return count, nil
	}

	rowsSQL, args := usageMatchingSessionRowsSQLForBounds(f, bounds)
	rows, err := db.getReader().QueryContext(
		ctx, dailyUsageRowSelectFromRows(rowsSQL), args...)
	if err != nil {
		return 0, fmt.Errorf("querying matching usage sessions: %w", err)
	}
	defer rows.Close()

	loc := f.Location()
	seen := make(map[string]struct{})
	for rows.Next() {
		r, err := scanDailyUsageRow(rows)
		if err != nil {
			return 0, fmt.Errorf("scanning matching usage session: %w", err)
		}
		date := LocalDate(r.ts, loc)
		if date == "" {
			continue
		}
		if f.From != "" && date < f.From {
			continue
		}
		if f.To != "" && date > f.To {
			continue
		}
		seen[r.sessionID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterating matching usage sessions: %w", err)
	}
	return len(seen), nil
}

// MirrorPricingRows converts a rate map to effective pricing rows, copying
// bands and deriving a missing source from the fallback table.
func MirrorPricingRows(
	in map[string]export.ModelRates,
) []export.EffectivePricingRow {
	out := make([]export.EffectivePricingRow, 0, len(in))
	fallback := FallbackRateMap()
	for pattern, rates := range in {
		source := rates.Source
		if source == "" {
			source = ModelPricingSource(pattern, rates, fallback)
		}
		out = append(out, export.EffectivePricingRow{
			ModelPattern: pattern,
			Rates: export.ModelRates{
				InputPerMTok:        rates.InputPerMTok,
				OutputPerMTok:       rates.OutputPerMTok,
				CacheWritePerMTok:   rates.CacheWritePerMTok,
				CacheWrite1hPerMTok: rates.CacheWrite1hPerMTok,
				CacheReadPerMTok:    rates.CacheReadPerMTok,
				UpdatedAt:           rates.UpdatedAt,
				Source:              source,
				Bands:               append([]export.PricingBand(nil), rates.Bands...),
			},
		})
	}
	return out
}

// UnpricedUsage tracks missing rates until session totals are known.
// Drop sessions with a reported total before marking the daily rows.
type (
	UnpricedUsage  map[string]map[unpricedBucket]struct{}
	unpricedBucket struct {
		date, model, project, agent, branch string
		attributed                          bool
	}
)

func (u UnpricedUsage) Add(session, date, model, project, agent, branch string, attributed bool) {
	if u[session] == nil {
		u[session] = make(map[unpricedBucket]struct{})
	}
	u[session][unpricedBucket{date, model, project, agent, branch, attributed}] = struct{}{}
}

func (u UnpricedUsage) Mark(daily []DailyUsageEntry) []string {
	type row struct{ date, name string }
	type branch struct{ date, project, name string }
	models, projects, agents := map[row]bool{}, map[row]bool{}, map[row]bool{}
	branches := map[branch]bool{}
	names := map[string]bool{}
	for _, session := range u {
		for k := range session {
			names[k.model] = true
			models[row{k.date, k.model}] = true
			projects[row{k.date, k.project}] = true
			agents[row{k.date, k.agent}] = true
			if k.attributed {
				branches[branch{k.date, k.project, k.branch}] = true
			}
		}
	}
	for _, d := range daily {
		for i, b := range d.ModelBreakdowns {
			d.ModelBreakdowns[i].Unpriced = models[row{d.Date, b.ModelName}]
		}
		for i, b := range d.ProjectBreakdowns {
			d.ProjectBreakdowns[i].Unpriced = projects[row{d.Date, b.Project}]
		}
		for i, b := range d.AgentBreakdowns {
			d.AgentBreakdowns[i].Unpriced = agents[row{d.Date, b.Agent}]
		}
		for i, b := range d.BranchBreakdowns {
			d.BranchBreakdowns[i].Unpriced = branches[branch{d.Date, b.Project, b.Branch}]
		}
	}
	return SortedKeys(names)
}

// CreditModels returns the models without a rate among agents billed in AI
// Credits. Call it after dropping sessions with a reported total.
func (u UnpricedUsage) CreditModels() []string {
	models := make(map[string]struct{})
	for _, session := range u {
		for k := range session {
			if parser.AgentNameUsesAICredits(k.agent) {
				models[k.model] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(models))
}

// HasUsageTokens excludes cost-only rows and web-search fees.
func HasUsageTokens[T int | int64](input, output, reasoning, write, read T) bool {
	return input != 0 || output != 0 || reasoning != 0 || write != 0 || read != 0
}

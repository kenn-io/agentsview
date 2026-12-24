package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/usagefacts"
)

const pgUsageMessageEligibility = `
	m.token_usage != ''
	AND m.model != ''
	AND m.model != '<synthetic>'
	AND s.deleted_at IS NULL`

const pgUsageMessageSourceEligibility = `
	m.token_usage != ''
	AND m.model != ''
	AND m.model != '<synthetic>'`

const pgUsageMatchingMessageEligibility = `
	m.role = 'assistant'
	AND m.model != '<synthetic>'
	AND s.deleted_at IS NULL`

const pgUsageMatchingMessageSourceEligibility = `
	m.role = 'assistant'
	AND m.model != '<synthetic>'`

const pgUsageEventEligibility = `
	ue.model != ''
	AND s.deleted_at IS NULL`

const pgUsageEventSourceEligibility = `
	ue.model != ''`

const pgUsageSessionEligibility = `s.deleted_at IS NULL`

func appendPGUsageBranchFilterClauses(
	where string, pb *paramBuilder, f usagedb.UsageFilter, modelCol string, dialect db.QueryDialect,
) string {
	where = appendPGUsageSourceFilterClauses(where, pb, f, modelCol)
	return appendPGUsageSessionFilterClauses(where, pb, f, dialect)
}

func appendPGUsageSourceFilterClauses(
	where string, pb *paramBuilder, f usagedb.UsageFilter, modelCol string,
) string {
	b := db.NewQueryBuilder(db.PostgresQueryDialect(), pb.n)
	preds := usagedb.BuildUsageSourceFilter(f, b, modelCol)
	where = usagedb.AppendUsagePredicates(where, preds, "\t")
	pb.args = append(pb.args, b.Args()...)
	pb.n += len(b.Args())
	return where
}

func appendPGUsageSessionFilterClauses(
	where string, pb *paramBuilder, f usagedb.UsageFilter, dialect db.QueryDialect,
) string {
	b := db.NewQueryBuilder(dialect, pb.n)
	preds := usagedb.BuildUsageSessionFilter(f, b, "")
	where = usagedb.AppendUsagePredicates(where, preds, "\t")
	pb.args = append(pb.args, b.Args()...)
	pb.n += len(b.Args())
	return where
}

const pgUsageRowsSQLTemplate = `
SELECT
	m.session_id,
	m.ordinal AS message_ordinal,
	'message' AS usage_source,
	COALESCE(m.timestamp, s.started_at) AS ts,
	m.timestamp AS pricing_ts,
	m.model,
	m.provider_id,
	m.token_usage,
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
	COALESCE(s.ended_at, s.started_at, s.created_at) AS session_activity_at,
	COALESCE(NULLIF(COALESCE(s.display_name, s.session_name), ''), NULLIF(s.first_message, ''), NULLIF(s.project, ''), s.id) AS display_name,
	s.started_at
FROM messages m
JOIN sessions s ON m.session_id = s.id
WHERE %s

UNION ALL

SELECT
	ue.session_id,
	ue.message_ordinal,
	ue.source AS usage_source,
	COALESCE(ue.occurred_at, s.started_at) AS ts,
	ue.occurred_at AS pricing_ts,
	ue.model,
	ue.provider_id,
	'' AS token_usage,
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
	COALESCE(s.ended_at, s.started_at, s.created_at) AS session_activity_at,
	COALESCE(NULLIF(COALESCE(s.display_name, s.session_name), ''), NULLIF(s.first_message, ''), NULLIF(s.project, ''), s.id) AS display_name,
	s.started_at
FROM usage_events ue
JOIN sessions s ON s.id = ue.session_id
WHERE %s`

func pgUsageRowsSQLWithWhere(
	messageWhere, usageEventWhere string,
) string {
	return fmt.Sprintf(
		pgUsageRowsSQLTemplate,
		messageWhere,
		usageEventWhere,
	)
}

const pgDailyUsageMessageRowsSQLTemplate = `
SELECT
	m.session_id,
	m.ordinal AS message_ordinal,
	'message' AS usage_source,
	COALESCE(m.timestamp, s.started_at) AS ts,
	m.timestamp AS pricing_ts,
	m.model,
	m.provider_id,
	m.token_usage,
	COALESCE(m.usage_output_tokens, 0) AS usage_output_tokens,
	COALESCE(m.usage_web_search_requests, 0) AS usage_web_search_requests,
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
	s.git_branch%s
FROM %s m
JOIN sessions s ON m.session_id = s.id
WHERE %s`

const pgDailyUsageEventRowsSQLTemplate = `
SELECT
	ue.session_id,
	ue.message_ordinal,
	ue.source AS usage_source,
	COALESCE(ue.occurred_at, s.started_at) AS ts,
	ue.occurred_at AS pricing_ts,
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
	s.git_branch%s
FROM %s ue
JOIN sessions s ON s.id = ue.session_id
WHERE %s`

func pgDailyUsageRowsSQLWithWhere(messageWhere, usageEventWhere string) string {
	return pgDailyUsageRowsSQLWithColumns(messageWhere, usageEventWhere, "", "")
}

func pgDailyUsageRowsSQLWithColumns(messageWhere, usageEventWhere, messageColumns, eventColumns string) string {
	return fmt.Sprintf(pgDailyUsageMessageRowsSQLTemplate, messageColumns, "messages", messageWhere) + "\n\nUNION ALL\n\n" +
		fmt.Sprintf(pgDailyUsageEventRowsSQLTemplate, eventColumns, "usage_events", usageEventWhere)
}

func pgDailyUsageRowsSQLWithTimestampCTEs(
	messageTimestampWhere, eventTimestampWhere string,
	messageTimestampJoinWhere, eventTimestampJoinWhere string,
	messageFallbackWhere, eventFallbackWhere string,
) string {
	return `
WITH
message_timestamp_rows AS MATERIALIZED (
	SELECT
		m.session_id,
		m.ordinal,
		m.timestamp,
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
	SELECT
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
	WHERE ` + eventTimestampWhere + `
)
` + fmt.Sprintf(
		pgDailyUsageMessageRowsSQLTemplate,
		"",
		"message_timestamp_rows",
		messageTimestampJoinWhere,
	) + `

UNION ALL

` + fmt.Sprintf(
		pgDailyUsageEventRowsSQLTemplate,
		"",
		"usage_event_timestamp_rows",
		eventTimestampJoinWhere,
	) + `

UNION ALL

` + fmt.Sprintf(
		pgDailyUsageMessageRowsSQLTemplate,
		"",
		"messages",
		messageFallbackWhere,
	) + `

UNION ALL

` + fmt.Sprintf(
		pgDailyUsageEventRowsSQLTemplate,
		"",
		"usage_events",
		eventFallbackWhere,
	)
}

type pgUsageScanRow struct {
	sessionID                string
	messageOrdinal           sql.NullInt64
	usageSource              string
	ts                       sql.NullTime
	pricingTS                sql.NullTime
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
	isAutomated              bool
	sessionActivityAt        sql.NullTime
	displayName              string
	startedAt                sql.NullTime
}

func (r pgUsageScanRow) UsageIdentity() activity.UsageIdentity {
	return activity.UsageIdentity{
		UsageSource: r.usageSource, Agent: r.agent,
		ClaudeMessageID: r.claudeMessageID,
		ClaudeRequestID: r.claudeRequestID,
		SourceUUID:      r.sourceUUID, UsageDedupKey: r.usageDedupKey,
	}
}

type pgDailyUsageScanRow struct {
	sessionID                string
	messageOrdinal           sql.NullInt64
	usageSource              string
	ts                       sql.NullTime
	pricingTS                sql.NullTime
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

func (r pgDailyUsageScanRow) UsageIdentity() activity.UsageIdentity {
	return activity.UsageIdentity{
		UsageSource: r.usageSource, Agent: r.agent,
		ClaudeMessageID: r.claudeMessageID,
		ClaudeRequestID: r.claudeRequestID,
		SourceUUID:      r.sourceUUID, UsageDedupKey: r.usageDedupKey,
	}
}

type pgTopSessionMetadata struct {
	machine     string
	groupKey    string
	sessionName string
	displayName string
	agent       string
	project     string
	startedAt   string
}

func pgUsageRowSelectFromRows(rowsSQL string) string {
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
	u.display_name,
	u.started_at
FROM (` + rowsSQL + `) u
WHERE 1=1`
}

func pgUsageRowSelect() string {
	return pgUsageRowSelectFromRows(pgUsageRowsSQLWithWhere(
		pgUsageMessageEligibility,
		pgUsageEventEligibility,
	))
}

func pgDailyUsageRowSelectFromRows(rowsSQL string) string {
	return pgDailyUsageRowSelectFromRowsWithMachine(rowsSQL, false)
}

func pgDailyUsageRowSelectFromRowsWithMachine(
	rowsSQL string, includeMachine bool,
) string {
	return pgDailyUsageRowSelectFromRowsWithSession(
		rowsSQL, includeMachine, "u.session_id", false, false, "")
}

func pgDailyUsageRowSelectFromRowsWithSession(
	rowsSQL string, includeMachine bool, sessionColumn string,
	reloadSessionMetadata, includeSessionGroups bool, extraColumns string,
) string {
	projectColumn := "u.project"
	agentColumn := "u.agent"
	machineColumnExpr := "u.machine"
	webSearchColumn := "u.usage_web_search_requests"
	metadataJoin := ""
	if reloadSessionMetadata {
		metadataJoin = `
LEFT JOIN sessions attributed
	ON attributed.id = u.snapshot_attribution_session_id`
		projectColumn = "CASE WHEN attributed.id IS NULL THEN u.project ELSE attributed.project END"
		agentColumn = "CASE WHEN attributed.id IS NULL THEN u.agent ELSE attributed.agent END"
		machineColumnExpr = "CASE WHEN attributed.id IS NULL THEN u.machine ELSE attributed.machine END"
		webSearchColumn = "u.snapshot_web_search_requests"
	}
	machineColumn := ""
	if includeMachine {
		machineColumn = ",\n\t" + machineColumnExpr
	}
	sessionMetadataColumns := ""
	if includeSessionGroups {
		sessionMetadataColumns = `,
	COALESCE(attributed.machine, '') AS group_machine,
	COALESCE(attributed.group_key, '') AS group_key,
	COALESCE(attributed.session_name, '') AS session_name,
	attributed.started_at AS group_started_at`
	}
	return `
SELECT
	` + sessionColumn + ` AS session_id,
	u.message_ordinal,
	u.usage_source,
	u.ts,
	u.pricing_ts,
	u.model,
	u.provider_id,
	u.token_usage,
	` + webSearchColumn + ` AS web_search_requests,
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
	` + projectColumn + ` AS project,
	` + agentColumn + ` AS agent` + machineColumn + sessionMetadataColumns + extraColumns + `
FROM (` + rowsSQL + `) u` + metadataJoin + `
WHERE 1=1`
}

type pgUsageBounds struct {
	from string
	to   string
}

func (b pgUsageBounds) bounded() bool {
	return b.from != "" || b.to != ""
}

func pgUsageBoundsForFilter(
	pb *paramBuilder, f usagedb.UsageFilter,
) pgUsageBounds {
	var b pgUsageBounds
	if f.From != "" {
		padded := usagedb.PaddedUTCBound(f.From+"T00:00:00Z", -14)
		b.from = pb.add(padded)
	}
	if f.To != "" {
		padded := usagedb.PaddedUTCBound(f.To+"T23:59:59Z", 14)
		b.to = pb.add(padded)
	}
	return b
}

func appendPGUsageColumnBounds(
	where, col string, b pgUsageBounds,
) string {
	if b.from != "" {
		where += "\n\tAND " + col + " >= " + b.from + "::timestamptz"
	}
	if b.to != "" {
		where += "\n\tAND " + col + " <= " + b.to + "::timestamptz"
	}
	return where
}

func pgDailyUsageRowsSQLForBounds(
	pb *paramBuilder, f usagedb.UsageFilter, b pgUsageBounds, dialect db.QueryDialect,
) string {
	if !b.bounded() {
		messageWhere := appendPGUsageBranchFilterClauses(
			pgUsageMessageEligibility, pb, f, "m.model", dialect,
		)
		eventWhere := appendPGUsageBranchFilterClauses(
			pgUsageEventEligibility, pb, f, "ue.model", dialect,
		)
		return pgDailyUsageRowsSQLWithWhere(messageWhere, eventWhere)
	}

	return pgBoundedDailyUsageRowsSQL(
		pb, f, b, pgUsageMessageSourceEligibility, pgUsageMessageEligibility, dialect,
	)
}

// pgBoundedDailyUsageRowsSQL builds the bounded-branch CTE row source
// shared by pgDailyUsageRowsSQLForBounds (token-eligible rows) and
// pgMatchingUsageRowsSQLForBounds (relaxed matching rows). The two
// callers differ only in the message eligibility predicates.
func pgBoundedDailyUsageRowsSQL(
	pb *paramBuilder, f usagedb.UsageFilter, b pgUsageBounds,
	messageSourceEligibility, messageEligibility string, dialect db.QueryDialect,
) string {
	messageTimestampSourceWhere := messageSourceEligibility +
		"\n\tAND m.timestamp IS NOT NULL"
	messageTimestampSourceWhere = appendPGUsageSourceFilterClauses(
		messageTimestampSourceWhere, pb, f, "m.model")
	messageTimestampSourceWhere = appendPGUsageColumnBounds(
		messageTimestampSourceWhere, "m.timestamp", b)

	eventTimestampSourceWhere := pgUsageEventSourceEligibility +
		"\n\tAND ue.occurred_at IS NOT NULL"
	eventTimestampSourceWhere = appendPGUsageSourceFilterClauses(
		eventTimestampSourceWhere, pb, f, "ue.model")
	eventTimestampSourceWhere = appendPGUsageColumnBounds(
		eventTimestampSourceWhere, "ue.occurred_at", b)

	messageTimestampJoinWhere := appendPGUsageSessionFilterClauses(
		pgUsageSessionEligibility, pb, f, dialect,
	)
	eventTimestampJoinWhere := appendPGUsageSessionFilterClauses(
		pgUsageSessionEligibility, pb, f, dialect,
	)

	messageFallbackWhere := messageEligibility +
		"\n\tAND m.timestamp IS NULL"
	messageFallbackWhere = appendPGUsageBranchFilterClauses(
		messageFallbackWhere, pb, f, "m.model", dialect,
	)
	messageFallbackWhere = appendPGUsageColumnBounds(
		messageFallbackWhere, "s.started_at", b)
	eventFallbackWhere := pgUsageEventEligibility +
		"\n\tAND ue.occurred_at IS NULL"
	eventFallbackWhere = appendPGUsageBranchFilterClauses(
		eventFallbackWhere, pb, f, "ue.model", dialect,
	)
	eventFallbackWhere = appendPGUsageColumnBounds(
		eventFallbackWhere, "s.started_at", b)

	return pgDailyUsageRowsSQLWithTimestampCTEs(
		messageTimestampSourceWhere,
		eventTimestampSourceWhere,
		messageTimestampJoinWhere,
		eventTimestampJoinWhere,
		messageFallbackWhere,
		eventFallbackWhere,
	)
}

// pgMatchingUsageRowsSQLForBounds is pgDailyUsageRowsSQLForBounds's
// bounded branch built from the relaxed pgUsageMatchingMessageEligibility
// predicates, so GetUsageMatchingSessionCount only relaxes the token-usage
// and model-presence requirements and keeps the same per-row
// Model/ExcludeModel filtering as the normal bounded path.
func pgMatchingUsageRowsSQLForBounds(
	pb *paramBuilder, f usagedb.UsageFilter, b pgUsageBounds, dialect db.QueryDialect,
) string {
	return pgBoundedDailyUsageRowsSQL(
		pb, f, b,
		pgUsageMatchingMessageSourceEligibility, pgUsageMatchingMessageEligibility, dialect,
	)
}

func pgUsageRowQuery(pb *paramBuilder, f usagedb.UsageFilter, dialect db.QueryDialect) string {
	bounds := pgUsageBoundsForFilter(pb, f)
	return pgDailyUsageRowSelectFromRows(pgDailyUsageRowsSQLForBounds(
		pb, f, bounds, dialect,
	))
}

const pgDailyCursorUsageRowsSQLTemplate = `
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
	cu.agent,
	'' AS machine,
	'' AS git_branch
FROM %s cu
WHERE %s AND %s
`

func pgCursorUsageRowsSQLForBounds(
	pb *paramBuilder, f usagedb.UsageFilter, b pgUsageBounds,
) (string, bool) {
	hasTermFilter := f.Termination != "" && f.Termination != "all"
	// Account usage rows carry no project or git branch and bypass the session
	// filter, so any filter they cannot satisfy (project, machine, branch)
	// must exclude them entirely rather than let them leak into totals.
	if f.RequiresSessionScope() || hasTermFilter {
		return "", false
	}
	where := "1=1"
	var agentClauses []string
	for _, filter := range []struct{ values, op string }{
		{f.Agent, "IN"}, {f.ExcludeAgent, "NOT IN"},
	} {
		values := db.CSVFilterValues(filter.values)
		if len(values) == 0 {
			continue
		}
		placeholders := make([]string, len(values))
		for i, value := range values {
			placeholders[i] = pb.add(value)
		}
		agentClauses = append(agentClauses, "\n\tAND cu.agent "+filter.op+" ("+strings.Join(placeholders, ",")+")")
	}
	where += strings.Join(agentClauses, "")
	scope := db.NormalizeAutomatedScope(f.AutomatedScope, f.ExcludeAutomated)
	if pred := db.PostgresQueryDialect().AutomatedScopePredicate(scope, "cu.is_headless"); pred != "" {
		where += "\n\tAND " + pred
	}
	where = appendPGUsageSourceFilterClauses(
		where, pb, f, "COALESCE(NULLIF(cu.model, ''), '<unknown>')",
	)
	where = appendPGUsageColumnBounds(
		where, "cu.occurred_at", b,
	)
	legacyBounds := appendPGUsageColumnBounds("", "occurred_at", b)
	legacy := fmt.Sprintf(pgDailyCursorUsageRowsSQLTemplate, "cursor_usage_events", where, usagedb.CursorUsageMirrorPredicate(legacyBounds))
	conversations := fmt.Sprintf(pgDailyCursorUsageRowsSQLTemplate, "cursor_usage_conversations", where, "1=1")
	return legacy + " UNION ALL " + conversations, true
}

func pgDailyUsageRowQuery(pb *paramBuilder, f usagedb.UsageFilter, hasCursorTable bool, dialect db.QueryDialect) string {
	bounds := pgUsageBoundsForFilter(pb, f)
	rowsSQL := pgDailyUsageRowsSQLForBounds(
		pb, pgUsageSnapshotInputFilter(f), bounds, dialect,
	)
	if hasCursorTable {
		cursorRowsSQL, ok := pgCursorUsageRowsSQLForBounds(pb, f, bounds)
		if ok {
			rowsSQL += "\n\nUNION ALL\n\n" + cursorRowsSQL
		}
	}
	rowsSQL, filterWhere := pgSnapshotRankedDailyUsageRowsSQL(pb, rowsSQL, f, dialect)
	branchColumn := ""
	if f.BranchBreakdowns {
		branchColumn = pgDailyUsageAttributedBranchColumn
	}
	return pgDailyUsageRowSelectFromRowsWithSession(
		rowsSQL, f.Breakdowns, "u.snapshot_attribution_session_id", true, false, branchColumn,
	) + "\nAND (" + filterWhere + ")"
}

// pgDailyUsageAttributedBranchColumn charges a deduplicated Claude snapshot to
// the branch of the session that owns it, like project, agent, and machine.
const pgDailyUsageAttributedBranchColumn = `,
	CASE WHEN attributed.id IS NULL THEN u.git_branch ELSE attributed.git_branch END AS git_branch`

func pgTopSessionsUsageRowQuery(pb *paramBuilder, f usagedb.UsageFilter, includeSessionGroups bool, dialect db.QueryDialect) string {
	bounds := pgUsageBoundsForFilter(pb, f)
	rowsSQL := pgDailyUsageRowsSQLForBounds(
		pb, pgUsageSnapshotInputFilter(f), bounds, dialect,
	)
	rowsSQL, filterWhere := pgSnapshotRankedDailyUsageRowsSQL(pb, rowsSQL, f, dialect)
	return pgDailyUsageRowSelectFromRowsWithSession(rowsSQL, false, "u.snapshot_attribution_session_id", true, includeSessionGroups, "") + "\nAND (" + filterWhere + ")"
}

func pgUsageSnapshotInputFilter(f usagedb.UsageFilter) usagedb.UsageFilter {
	return usagedb.UsageFilter{From: f.From, To: f.To, Timezone: f.Timezone}
}

// pgExactUsageUTCWindow returns the first instant of f's first local day and
// of the day after its last, in UTC. db.FrictionDayBounds resolves a skipped
// or repeated local midnight to the first instant of that date, so a day
// before a skipped midnight keeps its last hour. An unparseable date leaves
// that end of the window open; the padded bounds still apply.
func pgExactUsageUTCWindow(f usagedb.UsageFilter) (from, to time.Time) {
	loc := f.Location()
	if f.From != "" {
		if start, _, err := db.FrictionDayBounds(f.From, loc); err == nil {
			from = start.UTC()
		}
	}
	if f.To != "" {
		if _, end, err := db.FrictionDayBounds(f.To, loc); err == nil {
			to = end.UTC()
		}
	}
	return from, to
}

// appendPGExactUsageWindow restricts where to rows whose ts column falls on
// a local day of f's window; see pgExactUsageUTCWindow.
func appendPGExactUsageWindow(where, ts string, pb *paramBuilder, f usagedb.UsageFilter) string {
	from, to := pgExactUsageUTCWindow(f)
	if !from.IsZero() {
		where += "\n\t\t\tAND " + ts + " >= " + pb.add(from) + "::timestamptz"
	}
	if !to.IsZero() {
		where += "\n\t\t\tAND " + ts + " < " + pb.add(to) + "::timestamptz"
	}
	return where
}

func pgSnapshotOutputTokensSQL() string {
	return fmt.Sprintf(`CASE
				WHEN u.claude_message_id = '' THEN 0
				ELSE CASE
					WHEN u.usage_source = 'message' THEN u.usage_output_tokens
					WHEN u.usage_source = 'session'
						THEN GREATEST(u.output_tokens, 0)
					ELSE LEAST(GREATEST(u.output_tokens, 0), %[1]d)
				END
			END`, db.MaxPlausibleTokens)
}

// pgSnapshotRankedDailyUsageRowsSQL keeps one output snapshot and the maximum
// billed web-search count per Claude message/request identity. Snapshots
// without a message ID bypass the window.
func pgSnapshotRankedDailyUsageRowsSQL(
	pb *paramBuilder, rowsSQL string, f usagedb.UsageFilter, dialect db.QueryDialect,
) (string, string) {
	where := appendPGExactUsageWindow("TRUE", "u.ts", pb, f)
	filterWhere := appendPGUsageSourceFilterClauses(
		"TRUE", pb, f, "u.model")
	filterWhere = appendPGUsageSessionFilterClauses(filterWhere, pb, f, dialect)
	filterWhere = "u.snapshot_attribution_session_id = '' OR (" +
		strings.ReplaceAll(filterWhere, "s.", "attributed.") + ")"
	outputTokens := pgSnapshotOutputTokensSQL()
	webSearchRequests := "u.usage_web_search_requests"
	return fmt.Sprintf(`
		WITH usage_snapshot_window AS (
			SELECT u.*, %[1]s AS snapshot_output_tokens,
				%[4]s AS snapshot_row_web_search_requests
			FROM (%[2]s) u
			WHERE %[3]s
		),
		usage_snapshot_ranked AS (
			SELECT session_id AS ranked_session_id,
				message_ordinal AS ranked_message_ordinal,
				FIRST_VALUE(session_id) OVER (
					PARTITION BY claude_message_id, claude_request_id
					ORDER BY ts ASC NULLS LAST, session_id ASC,
						COALESCE(message_ordinal, -1) ASC
				) AS snapshot_attribution_session_id,
				ROW_NUMBER() OVER (
					PARTITION BY claude_message_id, claude_request_id
					ORDER BY snapshot_output_tokens DESC, ts DESC NULLS LAST,
						session_id DESC, COALESCE(message_ordinal, -1) DESC
				) AS snapshot_rank,
				MAX(snapshot_row_web_search_requests) OVER (
					PARTITION BY claude_message_id, claude_request_id
				) AS snapshot_web_search_requests
			FROM usage_snapshot_window
			WHERE claude_message_id != ''
		),
		usage_snapshot_survivors AS (
			SELECT w.*, r.snapshot_attribution_session_id, r.snapshot_rank,
				r.snapshot_web_search_requests
			FROM usage_snapshot_window w
			JOIN usage_snapshot_ranked r
				ON r.ranked_session_id = w.session_id
				AND r.ranked_message_ordinal = w.message_ordinal
			WHERE w.claude_message_id != '' AND r.snapshot_rank = 1
			UNION ALL
			SELECT usage_snapshot_window.*,
				session_id AS snapshot_attribution_session_id,
				1 AS snapshot_rank,
				snapshot_row_web_search_requests AS snapshot_web_search_requests
			FROM usage_snapshot_window
			WHERE claude_message_id = ''
		)
		SELECT survivor.*
		FROM usage_snapshot_survivors survivor`,
		outputTokens, rowsSQL, where, webSearchRequests), filterWhere
}

func scanPGUsageRow(rows *sql.Rows) (pgUsageScanRow, error) {
	var r pgUsageScanRow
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
		&r.displayName,
		&r.startedAt,
	)
	if err == nil && r.usageSource == "message" {
		r.cost, r.costStatus = usagedb.MessageRecordedCost(r.tokenJSON)
	}
	return r, err
}

func scanPGDailyUsageRow(rows *sql.Rows) (pgDailyUsageScanRow, error) {
	return scanPGDailyUsageRowWithMachine(rows, false)
}

func scanPGDailyUsageRowWithMachine(
	rows *sql.Rows, includeMachine bool, extra ...any,
) (pgDailyUsageScanRow, error) {
	var r pgDailyUsageScanRow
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
	if includeMachine {
		dest = append(dest, &r.machine)
	}
	err := rows.Scan(append(dest, extra...)...)
	if err == nil && r.usageSource == "message" {
		r.cost, r.costStatus = usagedb.MessageRecordedCost(r.tokenJSON)
	}
	return r, err
}

func pgTokenJSONCount(usage gjson.Result, key string) int {
	return db.ClampPlausibleTokens(usage.Get(key).Int())
}

// pgUsageRowWebSearchRequests returns how many billed Anthropic
// server-side web searches a usage row reports. It mirrors
// db.usageRowWebSearchRequests: only per-message rows carry a usage blob,
// and a negative or absent counter reads as none.
func pgUsageRowWebSearchRequests(usageSource, tokenJSON string) int {
	if usageSource != "message" {
		return 0
	}
	requests := gjson.Get(
		tokenJSON, "server_tool_use.web_search_requests").Int()
	if requests <= 0 {
		return 0
	}
	return int(requests)
}

func pgDailyUsageRowWebSearchRequests(r pgDailyUsageScanRow) int {
	if r.webSearchRequests.Valid {
		return max(int(r.webSearchRequests.Int64), 0)
	}
	return pgUsageRowWebSearchRequests(r.usageSource, r.tokenJSON)
}

// pgUsageLookupModel mirrors internal/db usage pricing: runtime aliases
// resolve to their fixed or timestamp-selected canonical model.
func pgUsageLookupModel(model string, ts sql.NullTime) string {
	var timestamp time.Time
	if ts.Valid {
		timestamp = ts.Time
	}
	if canonical := pricingpkg.CanonicalModelForDate(model, timestamp); canonical != "" {
		return canonical
	}
	return model
}

// pgCatalogPricesAt returns a usagedb.ReportedCostForPricing probe for a
// PostgreSQL usage row.
func pgCatalogPricesAt(
	pricing *export.PricingResolver, model string, pricingTS sql.NullTime,
) func() bool {
	return func() bool {
		_, lookup := pricing.ResolveAt(
			model, pgUsageLookupModel(model, pricingTS),
			pgUsagePricingTimestamp(pricingTS))
		return lookup.OK
	}
}

func pgUsagePricingTimestamp(ts sql.NullTime) time.Time {
	if !ts.Valid {
		return time.Time{}
	}
	return ts.Time
}

func pgDailyUsageAmounts(
	r pgDailyUsageScanRow, pricing *export.PricingResolver,
) (
	inputTok, outputTok, cacheCrTok, cacheRdTok int,
	cost, savings money.Money,
	unpriced bool, err error,
) {
	fact := pgDailyUsageRowFact(r)
	inputTok, outputTok, cacheCrTok, cacheRdTok = int(fact.InputTokens), int(fact.OutputTokens), int(fact.CacheCreationTokens), int(fact.CacheReadTokens)
	reasoningTok, cacheCr1hTok := int(fact.ReasoningTokens), int(fact.CacheCreation1hTokens)
	hasTokens := usagedb.HasUsageTokens(inputTok, outputTok, reasoningTok, cacheCrTok, cacheRdTok)

	pricedModel, lookup := pricing.ResolveAt(
		r.model, pgUsageLookupModel(r.model, r.pricingTS),
		pgUsagePricingTimestamp(r.pricingTS),
	)
	rates := lookup.Rates
	requestScoped := fact.RequestScoped
	reported := r.cost
	if r.costSource == usagedb.CopilotReportedCostSource {
		reported = sql.NullInt64{}
	}
	reported = usagedb.ReportedCostForPricing(reported, r.costStatus,
		func() bool { return lookup.OK })
	if reported.Valid {
		cost = money.Money{Microdollars: r.cost.Int64}
		pricing.RecordResolvedReported(r.model, pricedModel, lookup)
	} else {
		_, lookup, err = pricing.ResolveBilledAt(
			r.providerID, r.model, pgUsageLookupModel(r.model, r.pricingTS),
			pgUsagePricingTimestamp(r.pricingTS))
		if err != nil {
			return 0, 0, 0, 0, money.Money{}, money.Money{}, false, err
		}
		rates = lookup.Rates
		cost, err = rates.CostForTokensScoped(
			requestScoped,
			inputTok, outputTok, reasoningTok, cacheCrTok, cacheCr1hTok,
			cacheRdTok)
		if err != nil {
			return 0, 0, 0, 0, money.Money{}, money.Money{}, false,
				fmt.Errorf("pricing pg usage row for model %q: %w", r.model, err)
		}
		// Anthropic bills server-side web search per request on top of
		// tokens; see db.sessionRowCost for why a reported cost skips it.
		cost, err = export.AddWebSearchFee(
			cost, int(fact.WebSearchRequests))
		if err != nil {
			return 0, 0, 0, 0, money.Money{}, money.Money{}, false,
				fmt.Errorf("pricing pg usage row for model %q: %w", r.model, err)
		}
		if r.cost.Valid && r.costSource != usagedb.CopilotReportedCostSource &&
			inputTok == 0 && outputTok == 0 && reasoningTok == 0 &&
			cacheCrTok == 0 && cacheRdTok == 0 && pgDailyUsageRowWebSearchRequests(r) == 0 {
			// A cost-only row whose recorded cost lost to the catalog is not
			// a priced request.
			pricing.RecordResolvedComputed(r.model, pricedModel, lookup)
		} else {
			usagedb.RecordComputedUsagePricing(
				pricing, r.model, pricedModel, lookup, requestScoped,
				inputTok, cacheCrTok, cacheRdTok,
			)
		}
	}
	selectedRates := rates
	if requestScoped {
		selectedRates = rates.RatesForTokens(inputTok, cacheCrTok, cacheRdTok)
	}
	savingsRates := selectedRates
	if reported.Valid && (cacheCrTok != 0 || cacheRdTok != 0) {
		_, savingsLookup, err := pricing.ResolveBilledAt(
			r.providerID, r.model, pgUsageLookupModel(r.model, r.pricingTS),
			pgUsagePricingTimestamp(r.pricingTS))
		if err != nil {
			return 0, 0, 0, 0, money.Money{}, money.Money{}, false,
				fmt.Errorf("pricing pg reported usage cache savings for model %q: %w", r.model, err)
		}
		savingsRates = savingsLookup.Rates
		if requestScoped {
			savingsRates = savingsRates.RatesForTokens(inputTok, cacheCrTok, cacheRdTok)
		}
	}
	readRate, err := money.Sub(
		savingsRates.InputPerMTok, savingsRates.CacheReadPerMTok)
	if err != nil {
		return 0, 0, 0, 0, money.Money{}, money.Money{}, false,
			fmt.Errorf("deriving pg cache read rate for model %q: %w", r.model, err)
	}
	creationRate, err := money.Sub(
		savingsRates.InputPerMTok, savingsRates.CacheWritePerMTok)
	if err != nil {
		return 0, 0, 0, 0, money.Money{}, money.Money{}, false,
			fmt.Errorf("deriving pg cache creation rate for model %q: %w", r.model, err)
	}
	creation1hRate, err := money.Sub(
		savingsRates.InputPerMTok, savingsRates.EffectiveCacheWrite1hPerMTok())
	if err != nil {
		return 0, 0, 0, 0, money.Money{}, money.Money{}, false,
			fmt.Errorf("deriving pg 1h cache creation rate for model %q: %w", r.model, err)
	}
	savings, err = money.SignedCostPerMillion([]money.RatedTokens{
		{Tokens: int64(cacheRdTok), Rate: readRate},
		{Tokens: int64(cacheCrTok - cacheCr1hTok), Rate: creationRate},
		{Tokens: int64(cacheCr1hTok), Rate: creation1hRate},
	})
	if err != nil {
		return 0, 0, 0, 0, money.Money{}, money.Money{}, false,
			fmt.Errorf("pricing pg cache savings for model %q: %w", r.model, err)
	}
	return inputTok, outputTok, cacheCrTok, cacheRdTok, cost, savings, !reported.Valid && !lookup.OK && hasTokens, nil
}

func pgDailyUsageRowFact(r pgDailyUsageScanRow) usagefacts.Fact {
	input, output, write, read, reasoning := pgDailyUsageRowTokens(r)
	return usagefacts.Fact{
		InputTokens: int64(input), OutputTokens: int64(output), ReasoningTokens: int64(reasoning),
		CacheCreationTokens: int64(write), CacheReadTokens: int64(read),
		CacheCreation1hTokens: int64(pgUsageRowCacheCreation1hTokens(r.usageSource, r.tokenJSON, write)),
		WebSearchRequests:     int64(pgDailyUsageRowWebSearchRequests(r)),
		RequestScoped:         usagedb.UsageRowIsRequestScoped(r.usageSource, r.messageOrdinal),
	}
}

func pgDailyUsageRowTokens(
	r pgDailyUsageScanRow,
) (inputTok, outputTok, cacheCrTok, cacheRdTok, reasoningTok int) {
	reasoningTok = r.reasoningTokens
	if r.usageSource == "message" {
		usage := gjson.Parse(r.tokenJSON)
		inputTok = pgTokenJSONCount(usage, "input_tokens")
		outputTok = pgTokenJSONCount(usage, "output_tokens")
		cacheCrTok = pgTokenJSONCount(
			usage, "cache_creation_input_tokens")
		cacheRdTok = pgTokenJSONCount(usage, "cache_read_input_tokens")
		reasoningTok = pgTokenJSONCount(usage, "reasoning_tokens")
	} else if r.sessionID == "" {
		// Account billing counters may aggregate many requests.
		inputTok, outputTok = max(r.inputTokens, 0), max(r.outputTokens, 0)
		cacheCrTok, cacheRdTok = max(r.cacheCreationInputTokens, 0), max(r.cacheReadInputTokens, 0)
	} else {
		inputTok, outputTok, cacheCrTok, cacheRdTok = usagedb.UsageEventRowTokens(
			r.usageSource,
			r.inputTokens, r.outputTokens,
			r.cacheCreationInputTokens, r.cacheReadInputTokens)
	}
	return
}

// pgUsageRowCacheCreation1hTokens returns the clamped 1h-TTL subset of a
// message row's cache-write tokens from the nested cache_creation
// breakdown. Usage events never carry the breakdown. It mirrors
// db.clampedCacheCreation1hTokens: the flat counter stays authoritative,
// so the subset never exceeds it.
func pgUsageRowCacheCreation1hTokens(
	usageSource, tokenJSON string, cacheCrTok int,
) int {
	if usageSource != "message" {
		return 0
	}
	cr1h := pgTokenJSONCount(
		gjson.Parse(tokenJSON),
		"cache_creation.ephemeral_1h_input_tokens")
	return min(cr1h, cacheCrTok)
}

func pgSessionRowCost(
	r pgUsageScanRow, pricing *export.PricingResolver,
) (cost money.Money, priced, contributes bool, err error) {
	return pgSessionRowCostWithWebSearchRequests(
		r, pgUsageRowWebSearchRequests(r.usageSource, r.tokenJSON), pricing)
}

func pgSessionRowCostWithWebSearchRequests(
	r pgUsageScanRow, webSearches int, pricing *export.PricingResolver,
) (cost money.Money, priced, contributes bool, err error) {
	var inTok, outTok, crTok, rdTok int
	reasoningTok := r.reasoningTokens
	if r.usageSource == "message" {
		usage := gjson.Parse(r.tokenJSON)
		inTok = pgTokenJSONCount(usage, "input_tokens")
		outTok = pgTokenJSONCount(usage, "output_tokens")
		crTok = pgTokenJSONCount(usage, "cache_creation_input_tokens")
		rdTok = pgTokenJSONCount(usage, "cache_read_input_tokens")
		reasoningTok = pgTokenJSONCount(usage, "reasoning_tokens")
	} else {
		inTok, outTok, crTok, rdTok = usagedb.UsageEventRowTokens(
			r.usageSource,
			r.inputTokens, r.outputTokens,
			r.cacheCreationInputTokens, r.cacheReadInputTokens)
	}
	cr1hTok := pgUsageRowCacheCreation1hTokens(
		r.usageSource, r.tokenJSON, crTok)
	pricedModel, lookup := pricing.ResolveAt(
		r.model, pgUsageLookupModel(r.model, r.pricingTS),
		pgUsagePricingTimestamp(r.pricingTS),
	)
	if r.cost.Valid {
		pricing.RecordResolvedReported(r.model, pricedModel, lookup)
		return money.Money{Microdollars: r.cost.Int64}, true, true, nil
	}
	if !activity.UsageDataContributes(
		false, inTok, outTok, reasoningTok, crTok, rdTok, webSearches,
	) {
		return money.Money{}, true, false, nil
	}
	if !lookup.OK {
		pricing.RecordResolvedComputed(r.model, pricedModel, lookup)
		fee, feeErr := export.WebSearchFee(webSearches)
		if feeErr != nil {
			return money.Money{}, false, false, feeErr
		}
		return fee, false, true, nil
	}
	pricedModel, lookup, err = pricing.ResolveBilledAt(
		r.providerID, r.model, pgUsageLookupModel(r.model, r.pricingTS),
		pgUsagePricingTimestamp(r.pricingTS))
	if err != nil {
		return money.Money{}, false, false, err
	}
	requestScoped := usagedb.UsageRowIsRequestScoped(r.usageSource, r.messageOrdinal)
	cost, err = lookup.Rates.CostForTokensScoped(
		requestScoped,
		inTok, outTok, reasoningTok, crTok, cr1hTok, rdTok)
	if err != nil {
		return money.Money{}, false, false,
			fmt.Errorf("pricing pg session usage for model %q: %w", r.model, err)
	}
	cost, err = export.AddWebSearchFee(cost, webSearches)
	if err != nil {
		return money.Money{}, false, false,
			fmt.Errorf("pricing pg session usage for model %q: %w", r.model, err)
	}
	usagedb.RecordComputedUsagePricing(
		pricing, r.model, pricedModel, lookup,
		requestScoped, inTok, crTok, rdTok)
	return cost, true, true, nil
}

func pgSessionUsageBreakdownEntry(
	r pgUsageScanRow,
	ordinal int,
	cost money.Money,
	priced bool,
) usagedb.SessionUsageBreakdownEntry {
	return pgSessionUsageBreakdownEntryWithWebSearchRequests(
		r, ordinal, cost, priced,
		pgUsageRowWebSearchRequests(r.usageSource, r.tokenJSON))
}

func pgSessionUsageBreakdownEntryWithWebSearchRequests(
	r pgUsageScanRow,
	ordinal int,
	cost money.Money,
	priced bool,
	webSearches int,
) usagedb.SessionUsageBreakdownEntry {
	var inTok, outTok, crTok, rdTok int
	if r.usageSource == "message" {
		usage := gjson.Parse(r.tokenJSON)
		inTok = pgTokenJSONCount(usage, "input_tokens")
		outTok = pgTokenJSONCount(usage, "output_tokens")
		crTok = pgTokenJSONCount(usage, "cache_creation_input_tokens")
		rdTok = pgTokenJSONCount(usage, "cache_read_input_tokens")
	} else {
		inTok, outTok, crTok, rdTok = usagedb.UsageEventRowTokens(
			r.usageSource,
			r.inputTokens, r.outputTokens,
			r.cacheCreationInputTokens, r.cacheReadInputTokens)
	}
	entry := usagedb.SessionUsageBreakdownEntry{
		Ordinal:                  ordinal,
		Source:                   r.usageSource,
		Label:                    pgSessionUsageBreakdownLabel(r),
		Timestamp:                startedAtString(r.ts),
		Model:                    r.model,
		InputTokens:              inTok,
		OutputTokens:             outTok,
		CacheCreationInputTokens: crTok,
		CacheReadInputTokens:     rdTok,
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

func pgSessionUsageBreakdownLabel(r pgUsageScanRow) string {
	return usagedb.SessionUsageBreakdownLabel(
		db.NullInt64Pointer(r.messageOrdinal), r.usageSource)
}

func usageDate(ts sql.NullTime, loc *time.Location) string {
	if !ts.Valid {
		return ""
	}
	return ts.Time.In(loc).Format("2006-01-02")
}

func startedAtString(ts sql.NullTime) string {
	if !ts.Valid {
		return ""
	}
	return FormatISO8601(ts.Time)
}

func (s *Store) loadPGTopSessionMetadata(
	ctx context.Context, sessionIDs []string,
) (map[string]pgTopSessionMetadata, error) {
	out := make(map[string]pgTopSessionMetadata, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}

	pb := &paramBuilder{}
	placeholders := make([]string, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		placeholders = append(placeholders, pb.add(id))
	}
	query := `
SELECT
	id,
	COALESCE(NULLIF(COALESCE(display_name, session_name), ''), NULLIF(first_message, ''), NULLIF(project, ''), id) AS display_name,
	agent,
	project,
	started_at,
	machine,
	group_key,
	COALESCE(session_name, '')
FROM sessions
WHERE id IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("querying pg top session metadata: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		var meta pgTopSessionMetadata
		var startedAt sql.NullTime
		if err := rows.Scan(
			&id,
			&meta.displayName,
			&meta.agent,
			&meta.project,
			&startedAt,
			&meta.machine,
			&meta.groupKey,
			&meta.sessionName,
		); err != nil {
			return nil,
				fmt.Errorf("scanning pg top session metadata: %w", err)
		}
		meta.startedAt = startedAtString(startedAt)
		out[id] = meta
	}
	if err := rows.Err(); err != nil {
		return nil,
			fmt.Errorf("iterating pg top session metadata: %w", err)
	}
	return out, nil
}

// GetSessionUsage returns one session's token totals and cost
// estimate from the PostgreSQL session store. BreakdownCount is
// always populated; per-row Breakdown entries are built only when
// includeBreakdown is true.
func (s *Store) GetSessionUsage(
	ctx context.Context, sessionID string, includeBreakdown bool,
) (*usagedb.SessionUsage, error) {
	// All four reads need only sessionID. A missing or failed session still
	// wins over the other results.
	var (
		sess                                *db.Session
		usageRows                           []pgUsageScanRow
		planUsage                           *db.SessionPlanUsage
		sessionTotal                        *db.SessionUsageTotal
		sessErr, rowsErr, planErr, totalErr error
	)
	s.runIndependentReads(
		func() { sess, sessErr = s.GetSession(ctx, sessionID) },
		func() { usageRows, rowsErr = s.querySessionUsageRows(ctx, sessionID) },
		func() { planUsage, planErr = s.GetSessionPlanUsage(ctx, sessionID) },
		func() { sessionTotal, totalErr = s.GetSessionUsageTotal(ctx, sessionID) },
	)
	if sessErr != nil {
		return nil, sessErr
	}
	if sess == nil {
		return nil, nil
	}
	if rowsErr != nil {
		return nil, rowsErr
	}
	// A session without usage rows has nothing to price, so it skips the
	// pricing catalog read, which costs more than the reads above.
	var rateResolver *export.PricingResolver
	if len(usageRows) > 0 {
		pricing, err := s.loadPricingMap(ctx)
		if err != nil {
			return nil, fmt.Errorf("loading pg pricing: %w", err)
		}
		rateResolver = export.NewPricingResolver(pricing)
	}

	var cost money.Money
	var authoritativeCost *money.Money
	var hasComputedCost, hasReportedCost bool
	contributing := false
	allPriced := true
	modelsSet := make(map[string]struct{})
	unpricedSet := make(map[string]struct{})
	breakdown := make([]usagedb.SessionUsageBreakdownEntry, 0)
	breakdownCount := 0

	snapshotRows := make([]activity.UsageRow, len(usageRows))
	for i, r := range usageRows {
		var outputTokens int
		if r.usageSource == "message" {
			outputTokens = pgTokenJSONCount(
				gjson.Parse(r.tokenJSON), "output_tokens")
		} else {
			_, outputTokens, _, _ = usagedb.UsageEventRowTokens(
				r.usageSource,
				r.inputTokens, r.outputTokens,
				r.cacheCreationInputTokens, r.cacheReadInputTokens)
		}
		snapshotRows[i] = activity.UsageRow{
			SessionID:      r.sessionID,
			Timestamp:      startedAtString(r.ts),
			MessageOrdinal: db.UsageRowMessageOrdinal(r.messageOrdinal),
			OutputTokens:   outputTokens,
			WebSearchRequests: pgUsageRowWebSearchRequests(
				r.usageSource, r.tokenJSON),
			ClaudeMessageID: r.claudeMessageID,
			ClaudeRequestID: r.claudeRequestID,
		}
	}
	snapshotMask, _, snapshotWebSearchRequests, err := activity.ClaudeSnapshotSurvivorSelectionContext(ctx, snapshotRows)
	if err != nil {
		return nil, err
	}
	deduplicatedOutputTokens := 0
	seen := make(map[activity.UsageDedupToken]struct{})
	for i, r := range usageRows {
		if !snapshotMask[i] {
			if sess.DataVersion < db.ClaudeSplitResponseDataVersion {
				deduplicatedOutputTokens += snapshotRows[i].OutputTokens
			}
			continue
		}
		if !activity.KeepSessionUsageRow(seen, r.UsageIdentity()) {
			continue
		}

		costRow := r
		authoritative := r.costSource == usagedb.CopilotReportedCostSource && r.cost.Valid
		if authoritative {
			v := money.Money{Microdollars: r.cost.Int64}
			authoritativeCost = &v
			costRow.cost = sql.NullInt64{}
		}
		costRow.cost = usagedb.ReportedCostForPricing(costRow.cost, costRow.costStatus,
			pgCatalogPricesAt(rateResolver, costRow.model, costRow.pricingTS))
		c, priced, contributes, priceErr := pgSessionRowCostWithWebSearchRequests(
			costRow, snapshotWebSearchRequests[i], rateResolver)
		if priceErr != nil {
			return nil, priceErr
		}
		if !contributes {
			continue
		}
		contributing = true
		modelsSet[r.model] = struct{}{}
		if !authoritative {
			if costRow.cost.Valid {
				hasReportedCost = true
			} else {
				hasComputedCost = true
			}
		}
		if priced {
			cost, priceErr = money.Add(cost, c)
			if priceErr != nil {
				return nil, fmt.Errorf("summing pg session usage cost: %w", priceErr)
			}
		} else {
			allPriced = false
			unpricedSet[r.model] = struct{}{}
		}
		breakdownCount++
		if includeBreakdown {
			entry := pgSessionUsageBreakdownEntryWithWebSearchRequests(
				r, breakdownCount, c, priced, snapshotWebSearchRequests[i])
			entry.RecordedCost, entry.RecordedCostPriced = usagedb.RecordedRowCost(
				r.cost, r.costStatus, costRow.cost)
			breakdown = append(breakdown, entry)
		}
	}
	if authoritativeCost != nil && len(breakdown) > 0 {
		weights := make([]money.Money, len(breakdown))
		for i := range breakdown {
			weights[i] = breakdown[i].Cost
		}
		costs, err := export.AllocateCostByWeightContext(ctx, *authoritativeCost, weights)
		if err != nil {
			return nil, err
		}
		for i := range breakdown {
			breakdown[i].Cost = costs[i]
			breakdown[i].HasCost = true
		}
	}

	out := &usagedb.SessionUsage{
		SessionID: sess.ID,
		Agent:     sess.Agent,
		Project:   sess.Project,
		TotalOutputTokens: usagedb.SessionOutputTotalForUsage(
			sess.TotalOutputTokens, deduplicatedOutputTokens, sess.DataVersion),
		PeakContextTokens: sess.PeakContextTokens,
		HasTokenData: sess.HasTotalOutputTokens ||
			sess.HasPeakContextTokens,
		Models:         db.SortedKeys(modelsSet),
		HasCost:        authoritativeCost != nil || (contributing && allPriced),
		BreakdownCount: breakdownCount,
		Breakdown:      breakdown,
	}
	if out.HasCost {
		if authoritativeCost != nil {
			out.Cost = *authoritativeCost
			out.CostSource = export.CostSourceReported
		} else {
			out.Cost = cost
			out.CostSource = export.CombinedCostSource(hasComputedCost, hasReportedCost)
		}
		out.AICredits = usagedb.AICreditsFromCost(sess.Agent, out.Cost)
	}
	out.CostUSD = usagedb.CostUSDFromCost(out.HasCost, out.Cost)
	if len(unpricedSet) > 0 {
		out.UnpricedModels = db.SortedKeys(unpricedSet)
	}
	if planErr != nil {
		return nil, planErr
	}
	out.PlanUsage = planUsage
	if totalErr != nil {
		return nil, totalErr
	}
	out.SessionTotal = sessionTotal
	return out, nil
}

// querySessionUsageRows reads one session's usage rows in rollup order.
func (s *Store) querySessionUsageRows(
	ctx context.Context, sessionID string,
) ([]pgUsageScanRow, error) {
	pb := &paramBuilder{}
	query := pgUsageRowSelect() + " AND u.session_id = " +
		pb.add(sessionID) + ` ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC,
		u.usage_source ASC,
		u.usage_dedup_key ASC`
	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("querying pg session usage: %w", err)
	}
	defer rows.Close()
	var usageRows []pgUsageScanRow
	for rows.Next() {
		r, scanErr := scanPGUsageRow(rows)
		if scanErr != nil {
			return nil,
				fmt.Errorf("scanning pg session usage row: %w", scanErr)
		}
		usageRows = append(usageRows, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating pg session usage rows: %w", err)
	}
	return usageRows, nil
}

// GetDailyUsage returns token usage and cost aggregated by day.
func (s *Store) GetDailyUsage(
	ctx context.Context, f usagedb.UsageFilter,
) (usagedb.DailyUsageResult, error) {
	if err := s.checkUsageCountersReady(); err != nil {
		return usagedb.DailyUsageResult{}, err
	}
	slot := usagedb.UsageSlot(f, true)
	var version string
	load := s.readDailyUsage
	deferred := s.deferUsage(ctx, f)
	if deferred {
		defer s.usageCache.HoldWarm()()
		load = s.readDirectDailyUsage
	} else {
		version = s.keptUsageVersion(ctx, slot)
	}
	if deferred || version == standbyUsageMarker {
		full := f
		full.SkipSessionCounts = false
		result, handled, err := snapshotRetained(ctx, s, slot, &s.runtimeState().dailyUsage, &s.runtimeState().standbyDaily, func(ctx context.Context, view *Store, _ string) (usagedb.DailyUsageResult, error) {
			return view.readDailyUsage(ctx, full)
		})
		if handled {
			result = result.Clone()
			if f.SkipSessionCounts {
				result.SessionCounts = usagedb.UsageSessionCounts{}
			}
			return result, err
		}
		if !deferred {
			return s.readDailyUsage(ctx, f)
		}
	}
	if deferred {
		version = s.directUsageVersion(ctx, slot)
	}
	if version == "" {
		return load(ctx, f)
	}
	return usagedb.DailyUsage(ctx, &s.runtimeState().dailyUsage, slot, version, f, func(ctx context.Context, full usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
		s.forgetPricingLoad()
		return load(ctx, full)
	})
}

type pgDailyUsageKey struct {
	date       string
	project    string
	agent      string
	machine    string
	model      string
	providerID string
	// gitBranch stays empty unless branch breakdowns are requested, so other
	// reads keep one bucket per (date, project, agent, machine, model).
	// branchAttributed separates a session with no recorded branch from
	// account rows, which have no session to attribute.
	gitBranch        string
	branchAttributed bool
}
type pgDailyUsageBucket struct {
	inputTok  int
	outputTok int
	cacheCr   int
	cacheRd   int
	cost      money.Money
}
type pgDailyUsageSessionCost struct {
	estimated     map[pgDailyUsageKey]money.Money
	authoritative *money.Money
}

func (s *Store) readDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	cached, release, handled, err := cachedUsage(ctx, s.usageCache, func(cache *usagedb.UsageCacheReader) (usagedb.DailyUsageResult, error) {
		return cache.GetDailyUsage(ctx, f)
	})
	if handled {
		return cached, err
	}
	defer release()
	if s.runtimeState().usageIdentityDenied.Load() {
		full := f
		full.SkipSessionCounts = false
		result, handled, err := snapshotRetained(ctx, s, usagedb.UsageSlot(f, true), &s.runtimeState().dailyUsage, &s.runtimeState().standbyDaily, func(ctx context.Context, view *Store, _ string) (usagedb.DailyUsageResult, error) {
			return view.readDailyUsage(ctx, full)
		})
		if handled {
			result = result.Clone()
			if f.SkipSessionCounts {
				result.SessionCounts = usagedb.UsageSessionCounts{}
			}
			return result, err
		}
	}
	return s.readDirectDailyUsage(ctx, f)
}

func (s *Store) readDirectDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	loc := f.Location()

	pricing, err := s.loadPricingMap(ctx)
	if err != nil {
		return usagedb.DailyUsageResult{},
			fmt.Errorf("loading pg pricing: %w", err)
	}
	rateResolver := export.NewPricingResolver(pricing)

	pb := &paramBuilder{}
	query := pgDailyUsageRowQuery(pb, f, pgHasTable(ctx, s.pg, "cursor_usage_events"), s.sessionDialect())
	query += ` ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC`

	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return usagedb.DailyUsageResult{},
			fmt.Errorf("querying daily usage: %w", err)
	}
	defer rows.Close()

	accum := make(map[pgDailyUsageKey]*pgDailyUsageBucket)
	unpriced := usagedb.UnpricedUsage{}
	sessionCosts := make(map[string]pgDailyUsageSessionCost)
	useAuthoritativeCost := !f.HasModelFilter()
	seen := make(map[activity.UsageDedupToken]int)
	type dimensionPair struct{ project, model string }
	dimensions := make(map[dimensionPair]int)
	dimensionValues := make([]dimensionPair, 0)
	sides := usagedb.NewUsagePairwiseSides()
	var seenSessions map[string]usagedb.UsageSessionInfo
	if !f.SkipSessionCounts {
		seenSessions = make(map[string]usagedb.UsageSessionInfo)
	}
	projectLabels := make(map[string]struct{})
	var totalSavings money.Money

	for rows.Next() {
		var r pgDailyUsageScanRow
		var scanErr error
		if f.BranchBreakdowns {
			var gitBranch string
			r, scanErr = scanPGDailyUsageRowWithMachine(rows, f.Breakdowns, &gitBranch)
			r.gitBranch = gitBranch
		} else {
			r, scanErr = scanPGDailyUsageRowWithMachine(rows, f.Breakdowns)
		}
		if scanErr != nil {
			return usagedb.DailyUsageResult{},
				fmt.Errorf("scanning daily usage row: %w", scanErr)
		}

		date := usageDate(r.ts, loc)
		if f.From != "" && date < f.From {
			continue
		}
		if f.To != "" && date > f.To {
			continue
		}
		if token, ok := activity.SessionUsageDedupTokenForRow(r.UsageIdentity()); ok {
			if first, duplicate := seen[token]; duplicate {
				if f.Breakdowns {
					sides.MarkDifference(r.model, r.project, dimensionValues[first].model, dimensionValues[first].project)
				}
				continue
			}
			index := 0
			if f.Breakdowns {
				pair := dimensionPair{r.project, r.model}
				var exists bool
				index, exists = dimensions[pair]
				if !exists {
					index = len(dimensionValues)
					dimensions[pair] = index
					dimensionValues = append(dimensionValues, pair)
				}
			}
			seen[token] = index
		}

		if seenSessions != nil && r.sessionID != "" {
			if _, ok := seenSessions[r.sessionID]; !ok {
				seenSessions[r.sessionID] = usagedb.UsageSessionInfo{
					Project: r.project,
					Agent:   r.agent,
				}
			}
		}
		if r.project != "" {
			projectLabels[r.project] = struct{}{}
		}

		inputTok, outputTok, cacheCrTok, cacheRdTok, cost, savings, missing, priceErr := pgDailyUsageAmounts(r, rateResolver)
		if priceErr != nil {
			return usagedb.DailyUsageResult{}, priceErr
		}
		totalSavings, priceErr = money.Add(totalSavings, savings)
		if priceErr != nil {
			return usagedb.DailyUsageResult{}, fmt.Errorf(
				"summing pg daily usage cache savings: %w", priceErr)
		}

		key := pgDailyUsageKey{
			date: date, project: r.project,
			agent: r.agent, machine: r.machine, model: r.model,
			providerID: r.providerID,
		}
		if f.BranchBreakdowns && r.sessionID != "" {
			key.gitBranch = r.gitBranch
			key.branchAttributed = true
		}
		b, ok := accum[key]
		if !ok {
			b = &pgDailyUsageBucket{}
			accum[key] = b
		}
		b.inputTok += inputTok
		b.outputTok += outputTok
		b.cacheCr += cacheCrTok
		b.cacheRd += cacheRdTok

		if missing {
			sides.AddUnpriced(unpriced, r.sessionID, key.date, key.model, key.project, key.agent, key.gitBranch, key.branchAttributed)
		}
		sc := sessionCosts[r.sessionID]
		if sc.estimated == nil {
			sc.estimated = make(map[pgDailyUsageKey]money.Money)
		}
		sc.estimated[key], priceErr = money.Add(sc.estimated[key], cost)
		if priceErr != nil {
			return usagedb.DailyUsageResult{}, fmt.Errorf(
				"summing pg daily usage session cost: %w", priceErr)
		}
		if useAuthoritativeCost &&
			r.costSource == usagedb.CopilotReportedCostSource && r.cost.Valid {
			v := money.Money{Microdollars: r.cost.Int64}
			sc.authoritative = &v
			rateResolver.RecordUnattributedReported()
		}
		sessionCosts[r.sessionID] = sc
	}
	if err := rows.Err(); err != nil {
		return usagedb.DailyUsageResult{},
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
			keys := make([]pgDailyUsageKey, 0, len(sc.estimated))
			for key := range sc.estimated {
				keys = append(keys, key)
			}
			sort.Slice(keys, func(i, j int) bool {
				a, b := keys[i], keys[j]
				if a.date != b.date {
					return a.date < b.date
				}
				if a.project != b.project {
					return a.project < b.project
				}
				if a.agent != b.agent {
					return a.agent < b.agent
				}
				if a.machine != b.machine {
					return a.machine < b.machine
				}
				if a.providerID != b.providerID {
					return a.providerID < b.providerID
				}
				if a.model != b.model {
					return a.model < b.model
				}
				if a.gitBranch != b.gitBranch {
					return a.gitBranch < b.gitBranch
				}
				return !a.branchAttributed && b.branchAttributed
			})
			weights := make([]money.Money, len(keys))
			for i, key := range keys {
				weights[i] = sc.estimated[key]
			}
			costs, err := export.AllocateCostByWeightContext(ctx, *sc.authoritative, weights)
			if err != nil {
				return usagedb.DailyUsageResult{}, err
			}
			for i, key := range keys {
				b := accum[key]
				if b == nil {
					b = &pgDailyUsageBucket{}
					accum[key] = b
				}
				b.cost, err = money.Add(b.cost, costs[i])
				if err != nil {
					return usagedb.DailyUsageResult{}, fmt.Errorf(
						"summing allocated pg daily usage cost: %w", err)
				}
			}
		} else {
			for key, cost := range sc.estimated {
				b := accum[key]
				if b == nil {
					b = &pgDailyUsageBucket{}
					accum[key] = b
				}
				b.cost, err = money.Add(b.cost, cost)
				if err != nil {
					return usagedb.DailyUsageResult{}, fmt.Errorf(
						"summing estimated pg daily usage cost: %w", err)
				}
			}
		}
	}

	if !f.Breakdowns && !f.BranchBreakdowns {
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
			ma.inputTok += b.inputTok
			ma.outputTok += b.outputTok
			ma.cacheCr += b.cacheCr
			ma.cacheRd += b.cacheRd
			ma.cost, err = money.Add(ma.cost, b.cost)
			if err != nil {
				return usagedb.DailyUsageResult{}, fmt.Errorf(
					"summing pg daily model cost: %w", err)
			}
		}

		type dayData struct{ models map[string]*modelAccum }
		days := make(map[string]*dayData)
		for key, ma := range dm {
			dd, ok := days[key.date]
			if !ok {
				dd = &dayData{models: make(map[string]*modelAccum)}
				days[key.date] = dd
			}
			dd.models[key.model] = ma
		}

		dateKeys := make([]string, 0, len(days))
		for d := range days {
			dateKeys = append(dateKeys, d)
		}
		sort.Strings(dateKeys)

		daily := make([]usagedb.DailyUsageEntry, 0, len(dateKeys))
		var totals usagedb.UsageTotals
		for _, date := range dateKeys {
			dd := days[date]
			if dd == nil {
				continue
			}
			var entry usagedb.DailyUsageEntry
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
				if left.cost.Microdollars != right.cost.Microdollars {
					return left.cost.Microdollars > right.cost.Microdollars
				}
				return modelNames[i] < modelNames[j]
			})
			entry.ModelsUsed = modelNames
			mbd := make([]usagedb.ModelBreakdown, 0, len(modelNames))
			for _, m := range modelNames {
				ma := dd.models[m]
				if ma == nil {
					continue
				}
				entry.InputTokens += ma.inputTok
				entry.OutputTokens += ma.outputTok
				entry.CacheCreationTokens += ma.cacheCr
				entry.CacheReadTokens += ma.cacheRd
				entry.TotalCost, err = money.Add(entry.TotalCost, ma.cost)
				if err != nil {
					return usagedb.DailyUsageResult{}, fmt.Errorf(
						"summing pg daily entry cost: %w", err)
				}
				mbd = append(mbd, usagedb.ModelBreakdown{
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
				return usagedb.DailyUsageResult{}, fmt.Errorf(
					"summing pg daily usage total: %w", err)
			}
		}
		if daily == nil {
			daily = []usagedb.DailyUsageEntry{}
		}
		totals.CopilotUnpricedModels = unpriced.CreditModels()
		totals.CacheSavings = totalSavings

		var aiCredits float64
		for key, b := range accum {
			aiCredits += usagedb.AICreditsFromCost(key.agent, b.cost)
		}
		if aiCredits > 0 {
			totals.CopilotAICredits = aiCredits
		}

		var sessionCounts usagedb.UsageSessionCounts
		if seenSessions != nil {
			sessionCounts = usagedb.NewUsageSessionCounts(seenSessions)
		}
		projects, err := s.BuildProjectIdentityMap(ctx,
			db.SortedKeys(projectLabels))
		if err != nil {
			return usagedb.DailyUsageResult{}, err
		}
		projectRows := usagedb.DailyUsageResult{Daily: daily, SessionCounts: sessionCounts}
		namesWithoutPrices := unpriced.Mark(daily)
		usagedb.SanitizeDailyUsageProjectLabelsWithCatalog(&projectRows, projects)
		daily = projectRows.Daily
		sessionCounts = projectRows.SessionCounts
		pricingBlock, err := rateResolver.BuildBlock()
		if err != nil {
			return usagedb.DailyUsageResult{}, fmt.Errorf(
				"building pricing block: %w", err)
		}
		return usagedb.DailyUsageResult{
			SchemaVersion:  export.UsageDailySchemaVersion,
			Pricing:        &pricingBlock,
			Projects:       export.ProjectMapForWire(projects),
			Daily:          daily,
			UnpricedModels: namesWithoutPrices,
			Totals:         totals,
			SessionCounts:  sessionCounts,
		}, nil
	}

	type dayMaps struct {
		models   map[string]pgDailyUsageBucket
		projects map[string]pgDailyUsageBucket
		agents   map[string]pgDailyUsageBucket
		machines map[string]pgDailyUsageBucket
		branches map[[2]string]pgDailyUsageBucket // keyed by (project, branch)
	}
	addBucket := func(cur pgDailyUsageBucket, b *pgDailyUsageBucket, dimension string) (pgDailyUsageBucket, error) {
		cur.inputTok += b.inputTok
		cur.outputTok += b.outputTok
		cur.cacheCr += b.cacheCr
		cur.cacheRd += b.cacheRd
		var err error
		cur.cost, err = money.Add(cur.cost, b.cost)
		if err != nil {
			return cur, fmt.Errorf("summing pg %s breakdown cost: %w", dimension, err)
		}
		return cur, nil
	}
	days := make(map[string]*dayMaps, 64)
	for key, b := range accum {
		dm, ok := days[key.date]
		if !ok {
			dm = &dayMaps{
				models:   make(map[string]pgDailyUsageBucket, 4),
				projects: make(map[string]pgDailyUsageBucket, 8),
				agents:   make(map[string]pgDailyUsageBucket, 4),
				machines: make(map[string]pgDailyUsageBucket, 4),
				branches: make(map[[2]string]pgDailyUsageBucket),
			}
			days[key.date] = dm
		}
		if dm.models[key.model], err = addBucket(dm.models[key.model], b, "model"); err != nil {
			return usagedb.DailyUsageResult{}, err
		}
		// A branch-only read keeps project, agent, and machine lists empty,
		// matching the cached read path in internal/db.
		if f.Breakdowns {
			if dm.projects[key.project], err = addBucket(dm.projects[key.project], b, "project"); err != nil {
				return usagedb.DailyUsageResult{}, err
			}
			if dm.agents[key.agent], err = addBucket(dm.agents[key.agent], b, "agent"); err != nil {
				return usagedb.DailyUsageResult{}, err
			}
			if dm.machines[key.machine], err = addBucket(dm.machines[key.machine], b, "machine"); err != nil {
				return usagedb.DailyUsageResult{}, err
			}
		}
		if f.BranchBreakdowns && key.branchAttributed {
			branch := [2]string{key.project, key.gitBranch}
			if dm.branches[branch], err = addBucket(dm.branches[branch], b, "branch"); err != nil {
				return usagedb.DailyUsageResult{}, err
			}
		}
	}

	dateKeys := make([]string, 0, len(days))
	for d := range days {
		dateKeys = append(dateKeys, d)
	}
	sort.Strings(dateKeys)

	daily := make([]usagedb.DailyUsageEntry, 0, len(dateKeys))
	var totals usagedb.UsageTotals
	for _, date := range dateKeys {
		dm := days[date]
		if dm == nil {
			continue
		}
		var entry usagedb.DailyUsageEntry
		entry.Date = date

		modelNames := make([]string, 0, len(dm.models))
		for m := range dm.models {
			modelNames = append(modelNames, m)
		}
		sort.Slice(modelNames, func(i, j int) bool {
			left := dm.models[modelNames[i]]
			right := dm.models[modelNames[j]]
			if left.cost.Microdollars != right.cost.Microdollars {
				return left.cost.Microdollars > right.cost.Microdollars
			}
			return modelNames[i] < modelNames[j]
		})
		entry.ModelsUsed = modelNames
		mbd := make([]usagedb.ModelBreakdown, 0, len(modelNames))
		for _, m := range modelNames {
			b := dm.models[m]
			entry.InputTokens += b.inputTok
			entry.OutputTokens += b.outputTok
			entry.CacheCreationTokens += b.cacheCr
			entry.CacheReadTokens += b.cacheRd
			entry.TotalCost, err = money.Add(entry.TotalCost, b.cost)
			if err != nil {
				return usagedb.DailyUsageResult{}, fmt.Errorf(
					"summing pg breakdown entry cost: %w", err)
			}
			mbd = append(mbd, usagedb.ModelBreakdown{
				ModelName:           m,
				InputTokens:         b.inputTok,
				OutputTokens:        b.outputTok,
				CacheCreationTokens: b.cacheCr,
				CacheReadTokens:     b.cacheRd,
				Cost:                b.cost,
			})
		}
		entry.ModelBreakdowns = mbd

		pbd := make([]usagedb.ProjectBreakdown, 0, len(dm.projects))
		for p, b := range dm.projects {
			pbd = append(pbd, usagedb.ProjectBreakdown{
				Project:             p,
				InputTokens:         b.inputTok,
				OutputTokens:        b.outputTok,
				CacheCreationTokens: b.cacheCr,
				CacheReadTokens:     b.cacheRd,
				Cost:                b.cost,
			})
		}
		sort.Slice(pbd, func(i, j int) bool {
			if pbd[i].Cost.Microdollars != pbd[j].Cost.Microdollars {
				return pbd[i].Cost.Microdollars > pbd[j].Cost.Microdollars
			}
			return pbd[i].Project < pbd[j].Project
		})
		entry.ProjectBreakdowns = pbd

		abd := make([]usagedb.AgentBreakdown, 0, len(dm.agents))
		for a, b := range dm.agents {
			abd = append(abd, usagedb.AgentBreakdown{
				Agent:               a,
				InputTokens:         b.inputTok,
				OutputTokens:        b.outputTok,
				CacheCreationTokens: b.cacheCr,
				CacheReadTokens:     b.cacheRd,
				Cost:                b.cost,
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
			[]usagedb.MachineBreakdown, 0, len(dm.machines),
		)
		for machine, b := range dm.machines {
			machineBreakdowns = append(machineBreakdowns, usagedb.MachineBreakdown{
				MachineName:         machine,
				InputTokens:         b.inputTok,
				OutputTokens:        b.outputTok,
				CacheCreationTokens: b.cacheCr,
				CacheReadTokens:     b.cacheRd,
				Cost:                b.cost,
			})
		}
		sort.Slice(machineBreakdowns, func(i, j int) bool {
			if machineBreakdowns[i].Cost.Microdollars != machineBreakdowns[j].Cost.Microdollars {
				return machineBreakdowns[i].Cost.Microdollars > machineBreakdowns[j].Cost.Microdollars
			}
			return machineBreakdowns[i].MachineName < machineBreakdowns[j].MachineName
		})
		entry.MachineBreakdowns = machineBreakdowns

		branchBreakdowns := make([]usagedb.BranchBreakdown, 0, len(dm.branches))
		for branch, b := range dm.branches {
			branchBreakdowns = append(branchBreakdowns, usagedb.BranchBreakdown{
				Project:             branch[0],
				Branch:              branch[1],
				InputTokens:         b.inputTok,
				OutputTokens:        b.outputTok,
				CacheCreationTokens: b.cacheCr,
				CacheReadTokens:     b.cacheRd,
				Cost:                b.cost,
			})
		}
		usagedb.SortBranchBreakdowns(branchBreakdowns)
		entry.BranchBreakdowns = branchBreakdowns

		daily = append(daily, entry)
		totals.InputTokens += entry.InputTokens
		totals.OutputTokens += entry.OutputTokens
		totals.CacheCreationTokens += entry.CacheCreationTokens
		totals.CacheReadTokens += entry.CacheReadTokens
		totals.TotalCost, err = money.Add(totals.TotalCost, entry.TotalCost)
		if err != nil {
			return usagedb.DailyUsageResult{}, fmt.Errorf(
				"summing pg breakdown total: %w", err)
		}
	}

	if daily == nil {
		daily = []usagedb.DailyUsageEntry{}
	}
	totals.CopilotUnpricedModels = unpriced.CreditModels()
	totals.CacheSavings = totalSavings

	var aiCredits float64
	for key, b := range accum {
		aiCredits += usagedb.AICreditsFromCost(key.agent, b.cost)
	}
	if aiCredits > 0 {
		totals.CopilotAICredits = aiCredits
	}

	var sessionCounts usagedb.UsageSessionCounts
	if seenSessions != nil {
		sessionCounts = usagedb.NewUsageSessionCounts(seenSessions)
	}
	projects, err := s.BuildProjectIdentityMap(ctx,
		db.SortedKeys(projectLabels))
	if err != nil {
		return usagedb.DailyUsageResult{}, err
	}
	projectRows := usagedb.DailyUsageResult{Daily: daily, SessionCounts: sessionCounts}
	namesWithoutPrices := unpriced.Mark(daily)
	usagedb.SanitizeDailyUsageProjectLabelsWithCatalog(&projectRows, projects)
	daily = projectRows.Daily
	sessionCounts = projectRows.SessionCounts
	pricingBlock, err := rateResolver.BuildBlock()
	if err != nil {
		return usagedb.DailyUsageResult{}, fmt.Errorf(
			"building pricing block: %w", err)
	}
	result := usagedb.DailyUsageResult{
		SchemaVersion:  export.UsageDailySchemaVersion,
		Pricing:        &pricingBlock,
		Projects:       export.ProjectMapForWire(projects),
		Daily:          daily,
		UnpricedModels: namesWithoutPrices,
		Totals:         totals,
		SessionCounts:  sessionCounts,
	}
	result.Pairwise = pgDailyPairwiseSides(accum, sessionCosts, sessionIDs, sides)
	if result.Bytes() > kept.DefaultMaxBytes {
		result.Pairwise = nil
	}
	return result, nil
}

// GetTopSessionsByCost returns sessions ranked by total cost.
func (s *Store) GetTopSessionsByCost(
	ctx context.Context, f usagedb.UsageFilter, limit int,
) ([]usagedb.TopSessionEntry, error) {
	if err := s.checkUsageCountersReady(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	slot := usagedb.UsageSlot(f, false)
	if slot != "" {
		slot += fmt.Sprintf("|%t", f.TopSessionsByGroup)
	}
	var version string
	deferred := s.deferUsage(ctx, f)
	if deferred {
		defer s.usageCache.HoldWarm()()
	} else {
		version = s.keptUsageVersion(ctx, slot)
	}
	if deferred || version == standbyUsageMarker {
		standbySlot := ""
		if slot != "" {
			standbySlot = fmt.Sprintf("standby|%s|%s|%d|%d", slot, f.TopSessionsSort, f.TopSessionsTokenTypes, limit)
		}
		result, handled, err := snapshotRetained(ctx, s, standbySlot, &s.runtimeState().topUsage, &s.runtimeState().standbyTop, func(ctx context.Context, view *Store, _ string) ([]usagedb.TopSessionEntry, error) {
			out, err := view.readTopSessions(ctx, f)
			if err != nil {
				return nil, err
			}
			return view.finishTopSessions(ctx, f, limit, out)
		})
		if handled {
			return slices.Clone(result), err
		}
		if !deferred {
			version = ""
		}
	}
	if deferred {
		version = s.directUsageVersion(ctx, slot)
	} else {
		cached, release, handled, err := cachedUsage(ctx, s.usageCache, func(cache *usagedb.UsageCacheReader) ([]usagedb.TopSessionEntry, error) {
			return s.cachedTopSessions(ctx, cache, f, limit, slot, version)
		})
		if handled {
			return cached, err
		}
		defer release()
		if s.runtimeState().usageIdentityDenied.Load() {
			snapshotSlot := ""
			if slot != "" {
				snapshotSlot = fmt.Sprintf("snapshot|%s|%s|%d|%d", slot, f.TopSessionsSort, f.TopSessionsTokenTypes, limit)
			}
			result, handled, err := snapshotRetained(ctx, s, snapshotSlot, &s.runtimeState().topUsage, &s.runtimeState().standbyTop, func(ctx context.Context, view *Store, _ string) ([]usagedb.TopSessionEntry, error) {
				out, err := view.readTopSessions(ctx, f)
				if err != nil {
					return nil, err
				}
				return view.finishTopSessions(ctx, f, limit, out)
			})
			if handled {
				return slices.Clone(result), err
			}
		}
	}
	out, err := s.runtimeState().topUsage.Do(ctx, slot, version, func(ctx context.Context) ([]usagedb.TopSessionEntry, error) {
		if slot != "" && version != "" {
			s.forgetPricingLoad()
		}
		return s.readTopSessions(ctx, f)
	})
	if err != nil {
		return nil, err
	}
	return s.finishTopSessions(ctx, f, limit, out)
}

func (s *Store) finishTopSessions(ctx context.Context, f usagedb.UsageFilter, limit int, out []usagedb.TopSessionEntry) ([]usagedb.TopSessionEntry, error) {
	result := slices.Clone(out)
	var err error
	if f.TopSessionsByGroup {
		result, err = usagedb.GroupTopSessions(result, limit, f.TopSessionsSort, f.TopSessionsTokenTypes)
		if err != nil {
			return nil, err
		}
	} else {
		result = usagedb.SortAndLimitTopSessions(result, limit, f.TopSessionsSort, f.TopSessionsTokenTypes)
	}

	sessionIDs := make([]string, 0, len(result))
	for _, entry := range result {
		if entry.SessionID != "" {
			sessionIDs = append(sessionIDs, entry.SessionID)
		}
	}
	metadata, err := s.loadPGTopSessionMetadata(ctx, sessionIDs)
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

// cachedTopSessions keeps ranked cache reads beside direct ones, so an
// unchanged repeat visit skips the cache capture. The cache ranks and limits,
// so its slot adds the controls that the direct slot applies after the read.
func (s *Store) cachedTopSessions(
	ctx context.Context, cache *usagedb.UsageCacheReader, f usagedb.UsageFilter, limit int, slot, version string,
) ([]usagedb.TopSessionEntry, error) {
	if slot != "" {
		slot = fmt.Sprintf("cache|%s|%s|%d|%d", slot, f.TopSessionsSort, f.TopSessionsTokenTypes, limit)
	}
	out, err := s.runtimeState().topUsage.Do(ctx, slot, version, func(ctx context.Context) ([]usagedb.TopSessionEntry, error) {
		result, err := cache.GetTopSessionsByCost(ctx, f, limit)
		for i := range result {
			if timestamp, parseErr := time.Parse(time.RFC3339Nano, result[i].StartedAt); parseErr == nil {
				result[i].StartedAt = startedAtString(sql.NullTime{Time: timestamp, Valid: true})
			}
		}
		return result, err
	})
	return slices.Clone(out), err
}

func (s *Store) readTopSessions(ctx context.Context, f usagedb.UsageFilter) ([]usagedb.TopSessionEntry, error) {
	pricing, err := s.loadPricingMap(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading pg pricing: %w", err)
	}
	rateResolver := export.NewPricingResolver(pricing)

	pb := &paramBuilder{}
	query := pgTopSessionsUsageRowQuery(pb, f, f.TopSessionsByGroup, s.sessionDialect())
	query += ` ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC`

	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("querying top sessions: %w", err)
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
		entry             usagedb.TopSessionEntry
	}

	accum := make(map[string]*sessAccum)
	var order []string
	seen := make(map[activity.UsageDedupToken]struct{})

	for rows.Next() {
		var entry usagedb.TopSessionEntry
		var startedAt sql.NullTime
		var groupColumns []any
		if f.TopSessionsByGroup {
			groupColumns = []any{&entry.Machine, &entry.GroupKey, &entry.SessionName, &startedAt}
		}
		r, err := scanPGDailyUsageRowWithMachine(rows, false, groupColumns...)
		entry.Project, entry.Agent = r.project, r.agent
		entry.StartedAt = startedAtString(startedAt)
		if err != nil {
			return nil,
				fmt.Errorf("scanning top sessions row: %w", err)
		}

		date := usageDate(r.ts, loc)
		if f.From != "" && date < f.From {
			continue
		}
		if f.To != "" && date > f.To {
			continue
		}
		if !activity.KeepSessionUsageRow(seen, r.UsageIdentity()) {
			continue
		}

		inputTok, outputTok, cacheCrTok, cacheRdTok, cost, _, missing, priceErr := pgDailyUsageAmounts(r, rateResolver)
		if priceErr != nil {
			return nil, priceErr
		}

		sa, ok := accum[r.sessionID]
		if !ok {
			sa = &sessAccum{entry: entry}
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
			return nil, fmt.Errorf("summing pg top-session cost: %w", priceErr)
		}
		if !f.HasModelFilter() &&
			r.costSource == usagedb.CopilotReportedCostSource && r.cost.Valid {
			v := money.Money{Microdollars: r.cost.Int64}
			sa.authoritativeCost = &v
		}
	}
	if err := rows.Err(); err != nil {
		return nil,
			fmt.Errorf("iterating top sessions rows: %w", err)
	}
	result := make([]usagedb.TopSessionEntry, 0, len(order))
	for _, id := range order {
		sa := accum[id]
		if sa == nil {
			continue
		}
		result = append(result, usagedb.TopSessionEntry{
			Unpriced:  sa.unpriced && sa.authoritativeCost == nil,
			SessionID: id, DisplayName: id,
			Project: sa.entry.Project, Agent: sa.entry.Agent,
			GroupKey: sa.entry.GroupKey, SessionName: sa.entry.SessionName, Machine: sa.entry.Machine,
			StartedAt:           sa.entry.StartedAt,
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

	return result, nil
}

// GetUsageSessionCounts returns distinct session counts grouped by project and agent.
func (s *Store) GetUsageSessionCounts(
	ctx context.Context, f usagedb.UsageFilter,
) (usagedb.UsageSessionCounts, error) {
	cached, release, handled, err := cachedUsage(ctx, s.usageCache, func(cache *usagedb.UsageCacheReader) (usagedb.UsageSessionCounts, error) {
		return cache.GetUsageSessionCounts(ctx, f)
	})
	if handled {
		return cached, err
	}
	defer release()
	pb := &paramBuilder{}
	query := pgTopSessionsUsageRowQuery(pb, f, false, s.sessionDialect())
	query += ` ORDER BY u.ts ASC, u.session_id ASC,
		COALESCE(u.message_ordinal, -1) ASC`

	rows, err := s.pg.QueryContext(ctx, query, pb.args...)
	if err != nil {
		return usagedb.UsageSessionCounts{},
			fmt.Errorf("querying session counts: %w", err)
	}
	defer rows.Close()

	loc := f.Location()
	type sessInfo struct {
		project string
		agent   string
	}

	seen := make(map[string]sessInfo)
	dedup := make(map[activity.UsageDedupToken]struct{})

	for rows.Next() {
		r, err := scanPGDailyUsageRow(rows)
		if err != nil {
			return usagedb.UsageSessionCounts{},
				fmt.Errorf("scanning session counts: %w", err)
		}

		date := usageDate(r.ts, loc)
		if f.From != "" && date < f.From {
			continue
		}
		if f.To != "" && date > f.To {
			continue
		}

		if !activity.KeepSessionUsageRow(dedup, r.UsageIdentity()) {
			continue
		}

		if _, ok := seen[r.sessionID]; !ok {
			seen[r.sessionID] = sessInfo{project: r.project, agent: r.agent}
		}
	}
	if err := rows.Err(); err != nil {
		return usagedb.UsageSessionCounts{},
			fmt.Errorf("iterating session counts: %w", err)
	}

	out := usagedb.UsageSessionCounts{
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

// appendPGUsageMatchingActivityClauses requires the session to have at
// least one row that GetUsageMatchingSessionCount's bounded branch would
// count, mirroring appendUsageMatchingActivityClauses in internal/db so
// bounded and unbounded requests agree on which sessions match.
func appendPGUsageMatchingActivityClauses(
	where string, pb *paramBuilder, f usagedb.UsageFilter,
) string {
	messageWhere := appendPGUsageSourceFilterClauses(
		pgUsageMatchingMessageSourceEligibility, pb, f, "m.model",
	)
	eventWhere := appendPGUsageSourceFilterClauses(
		pgUsageEventSourceEligibility, pb, f, "ue.model",
	)

	return where + `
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
}

// GetUsageMatchingSessionCount counts sessions that match the usage filter
// even when they have no token-bearing usage rows. Bounded ranges are
// resolved against the timestamps of the sessions' messages/usage_events
// rows (falling back to s.started_at for rows with no timestamp of their
// own), the same shape pgDailyUsageRowsSQLForBounds uses, so a session
// whose started_at/ended_at fall outside the window but whose message
// activity falls inside it is still counted.
func (s *Store) GetUsageMatchingSessionCount(
	ctx context.Context, f usagedb.UsageFilter,
) (int, error) {
	cached, release, handled, err := cachedUsage(ctx, s.usageCache, func(cache *usagedb.UsageCacheReader) (int, error) { return cache.GetUsageMatchingSessionCount(ctx, f) })
	if handled {
		return cached, err
	}
	defer release()
	pb := &paramBuilder{}

	if f.From == "" && f.To == "" {
		where := appendPGUsageSessionFilterClauses(pgUsageSessionEligibility, pb, f, s.sessionDialect())
		where = appendPGUsageMatchingActivityClauses(where, pb, f)

		var count int
		err := s.pg.QueryRowContext(ctx, `
SELECT COUNT(*)
FROM sessions s
WHERE `+where, pb.args...).Scan(&count)
		if err != nil {
			return 0, fmt.Errorf("querying matching usage sessions: %w", err)
		}
		return count, nil
	}

	bounds := pgUsageBoundsForFilter(pb, f)
	rowsSQL := pgMatchingUsageRowsSQLForBounds(pb, f, bounds, s.sessionDialect())
	// The padded bounds above keep every row whose local date can fall in
	// the window. The exact instants of the window's first and last local
	// days keep the rows whose local date does, as the top-sessions read
	// does, so the count needs no rows outside the database.
	where := appendPGExactUsageWindow("u.ts IS NOT NULL", "u.ts", pb, f)
	var count int
	if err := s.pg.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT u.session_id)
FROM (`+rowsSQL+`) u
WHERE `+where, pb.args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("querying matching usage sessions: %w", err)
	}
	return count, nil
}

// pgDailyPairwiseSides folds the ranking's existing buckets, preserving its
// allocated project costs and the pre-allocation estimates model filters use.
func pgDailyPairwiseSides(accum map[pgDailyUsageKey]*pgDailyUsageBucket, costs map[string]pgDailyUsageSessionCost, sessionIDs []string, sides *usagedb.UsagePairwiseSides) *usagedb.UsagePairwiseSides {
	for key, b := range accum {
		totals := usagedb.UsageTotals{InputTokens: b.inputTok, OutputTokens: b.outputTok, CacheCreationTokens: b.cacheCr, CacheReadTokens: b.cacheRd}
		totals.TotalCost = b.cost
		sides.AddBucket(key.model, key.project, totals)
	}
	for _, sessionID := range sessionIDs {
		for key, estimated := range costs[sessionID].estimated {
			sides.AddEstimate(key.model, estimated)
			sides.AddMembership(key.model, key.project, sessionID)
		}
	}
	return sides
}

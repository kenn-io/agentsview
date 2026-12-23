package readbase

import (
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

func AnalyticsSummaryAgentsSQL(where string, args []any, dialect db.QueryDialect) (string, []any) {
	return `
		WITH filtered AS (
			SELECT s.agent, s.message_count
			FROM sessions s
			WHERE ` + where + `
		)
		SELECT agent, ` + dialect.SignedAggregate("COUNT(*)") + `, ` + dialect.SignedAggregate("SUM(message_count)") + `
		FROM filtered
		GROUP BY agent`, args
}

func AnalyticsHeatmapSQL(where string, args []any, localDate string, localDateArgs []any, metric string, dialect db.QueryDialect) (string, []any) {
	valueExpr := "SUM(s.message_count)"
	switch metric {
	case "sessions":
		valueExpr = "COUNT(*)"
	case "output_tokens":
		where += " AND s.has_total_output_tokens = " + dialect.TrueLiteral()
		valueExpr = "SUM(s.total_output_tokens)"
	}
	queryArgs := append([]any{}, localDateArgs...)
	queryArgs = append(queryArgs, args...)
	return `
		SELECT ` + localDate + ` AS local_date, ` + dialect.SignedAggregate(valueExpr) + ` AS value
		FROM sessions s
		WHERE ` + where + `
		GROUP BY local_date
		ORDER BY local_date`, queryArgs
}

func AnalyticsActivityAgentsSQL(where string, args []any, localDate string, localDateArgs []any, bucketExpr, messageFilter string, modelArgs []any, dialect db.QueryDialect) (string, []any) {
	queryArgs := append([]any{}, localDateArgs...)
	queryArgs = append(queryArgs, args...)
	queryArgs = append(queryArgs, modelArgs...)
	return `
		WITH filtered_sessions AS (
			SELECT s.id, s.agent, ` + localDate + ` AS local_date
			FROM sessions s
			WHERE ` + where + `
		)
		SELECT ` + bucketExpr + ` AS bucket, fs.agent, ` + dialect.SignedAggregate("COUNT(*)") + ` AS messages
		FROM filtered_sessions fs
		JOIN messages m ON m.session_id = fs.id
		` + messageFilter + `
		GROUP BY bucket, fs.agent
		ORDER BY bucket, fs.agent`, queryArgs
}

func analyticsModelsSQL(idSet string) string {
	return `
			SELECT DISTINCT model
			FROM messages
			WHERE session_id IN ` + idSet + `
				AND model <> ''`
}

func analyticsModelTimesSQL(idSet string) string {
	return `
			SELECT model, timestamp
			FROM messages
			WHERE session_id IN ` + idSet + `
				AND model <> ''`
}

func analyticsSignalMessagesSQL(ids []string) (string, []any) {
	ph, args := db.InPlaceholders(ids)
	return `SELECT session_id, ordinal, role, content,
			timestamp, is_system, has_tool_use, source_subtype
		FROM messages
		WHERE session_id IN ` + ph + `
		ORDER BY session_id, ordinal`, args
}

func AnalyticsWhere(f db.AnalyticsFilter, dateCol, tablePrefix string, includeDate bool, timestampParam, localDate string, localDateArgs []any, dialect db.QueryDialect) (string, []any) {
	var dates []string
	var args []any
	if includeDate {
		from, to := PaddedDateBounds(f.From, f.To)
		if f.From != "" {
			dates = append(dates, dateCol+" >= "+timestampParam)
			args = append(args, from)
		}
		if f.To != "" {
			dates = append(dates, dateCol+" <= "+timestampParam)
			args = append(args, to)
		}
		if f.From != "" {
			dates = append(dates, localDate+" >= ?")
			args = append(args, append(localDateArgs, f.From)...)
		}
		if f.To != "" {
			dates = append(dates, localDate+" <= ?")
			args = append(args, append(localDateArgs, f.To)...)
		}
	}

	b := db.NewQueryBuilder(dialect, 0)
	if f.ActiveSince != "" {
		if parsed, ok := ParseAnalyticsTime(f.ActiveSince); ok {
			f.ActiveSince = parsed.Format(time.RFC3339)
		}
	}
	where := db.BuildAnalyticsWhere(f, b, tablePrefix, "", dates)
	args = append(args, b.Args()...)
	return where, args
}

func AnalyticsMessageWindowPred(col, from, to, timestampParam string) (string, []any) {
	var preds []string
	var args []any
	if from != "" {
		preds = append(preds, col+" >= "+timestampParam)
		args = append(args, from)
	}
	if to != "" {
		preds = append(preds, col+" < "+timestampParam)
		args = append(args, to)
	}
	if len(preds) == 0 {
		return "", nil
	}
	return "(" + col + " IS NULL OR (" + strings.Join(preds, " AND ") + "))", args
}

// ClickHouse lengthUTF8 returns UInt64; match the signed content_length column.
const ClickHouseVelocityCharsSQL = `CASE WHEN role = 'assistant' THEN
	content_length - toInt64(length(content) - lengthUTF8(content)) -
	if(content_length = toInt64(length(content) + length(thinking_text)),
		toInt64(length(thinking_text) - lengthUTF8(thinking_text)), 0)
	ELSE content_length END`

func analyticsCandidateMessagesSQL(ph string, includeContent bool, lengthExpr string) string {
	contentExpr := "''"
	if includeContent {
		contentExpr = "content"
	}
	return `
			SELECT session_id, ordinal, role, source_subtype, is_system, model,
				has_thinking, has_tool_use, timestamp,
				output_tokens, has_output_tokens, ` + lengthExpr + `, ` + contentExpr + `
			FROM messages
			WHERE session_id IN ` + ph + `
			ORDER BY session_id, ordinal`
}

// AnalyticsTrendsSQL selects trend candidate messages from the sessions
// sessionPred selects. ordered keeps rows grouped by session in ordinal
// order, which the scope reducer needs when a model filter is set.
// wholeSession prefixes each row with its session ID.
func AnalyticsTrendsSQL(
	f db.AnalyticsFilter, windowPred func(string, string, string) (string, []any),
	systemPrefix string, dialect db.QueryDialect,
	sessionPred string, sessionPredArgs []any, ordered, wholeSession bool,
) (string, []any) {
	dialogueContent := "CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END"
	content := dialogueContent
	where := "s.deleted_at IS NULL AND " + sessionPred
	var args []any
	from, to := AnalyticsWindowBounds(f)
	inWindow, windowArgs := windowPred("COALESCE(m.timestamp, s.started_at, s.created_at)", from, to)
	if inWindow != "" && len(f.MessageScopeFilter().Models) > 0 {
		content = "CASE WHEN " + inWindow + " THEN " + content + " ELSE '' END"
		args = append(args, windowArgs...)
	}
	args = append(args, sessionPredArgs...)
	sessionWindow, sessionArgs := TrendSessionWindowSQL(f, windowPred, "", nil)
	where += sessionWindow
	args = append(args, sessionArgs...)
	if inWindow != "" {
		rowWindow := inWindow
		if len(f.MessageScopeFilter().Models) > 0 {
			rowWindow = "(" + inWindow + " OR m.role = 'assistant')"
		}
		where += " AND " + rowWindow
		args = append(args, windowArgs...)
	}
	tail := ""
	if ordered {
		tail = `
		ORDER BY m.session_id, m.ordinal`
	}
	columns := content + `, COALESCE(m.timestamp, s.started_at, s.created_at)`
	if wholeSession {
		columns = `m.session_id, ` + dialogueContent + `, COALESCE(m.timestamp, s.started_at, s.created_at)`
	} else if len(f.MessageScopeFilter().Models) > 0 {
		columns = `m.session_id, m.ordinal, m.role, m.is_system,
			m.model, ` + content + `, m.timestamp, s.started_at, s.created_at`
	}
	return `
		SELECT ` + columns + `
		FROM messages m
		JOIN sessions s ON s.id = m.session_id
		WHERE ` + where + `
			AND m.role IN ('user', 'assistant')
			AND m.is_system = ` + dialect.FalseLiteral() + `
			AND ` + systemPrefix + tail, args
}

const AnalyticsSessionColumns = `id, project, machine, agent, first_message,
			COALESCE(display_name, session_name) AS display_name,
			started_at, ended_at, created_at, message_count,
			user_message_count, total_output_tokens,
			has_total_output_tokens, is_automated,
			termination_status, health_score, health_grade, outcome,
			outcome_confidence, tool_failure_signal_count,
			tool_retry_count, edit_churn_count, compaction_count,
			mid_task_compaction_count, context_pressure_max,
			quality_signal_version, short_prompt_count,
			unstructured_start, missing_success_criteria_count,
			missing_verification_count, duplicate_prompt_count,
			no_code_context_count, runaway_tool_loop_count`

func AnalyticsCSVPredicate(col, raw string, dialect db.QueryDialect) (string, []any) {
	b := db.NewQueryBuilder(dialect, 0)
	pred := b.ValuesPredicate(col, db.CSVFilterValues(raw), true)
	return pred, b.Args()
}

func AnalyticsMessageFilterClause(col, raw string, dialect db.QueryDialect) string {
	pred, _ := AnalyticsCSVPredicate(col, raw, dialect)
	if pred == "" {
		return ""
	}
	return "WHERE " + pred
}

func AnalyticsAndClause(pred string) string {
	if pred == "" {
		return ""
	}
	return " AND " + pred
}

// TrendSessionWindowSQL selects sessions that start or have a message in the
// padded window. A non-empty set limits the message scan to those sessions.
func TrendSessionWindowSQL(f db.AnalyticsFilter, windowPred func(string, string, string) (string, []any), set string, setArgs []any) (string, []any) {
	from, to := AnalyticsWindowBounds(f)
	window, args := windowPred("COALESCE(s.started_at, s.created_at)", from, to)
	if window == "" {
		return "", nil
	}
	message, messageArgs := windowPred("wm.timestamp", from, to)
	if set != "" {
		message = "wm.session_id IN " + set + " AND " + message
		args = append(args, setArgs...)
	}
	return " AND (" + window + " OR s.id IN (SELECT wm.session_id FROM messages wm WHERE wm.timestamp IS NOT NULL AND " + message + "))", append(args, messageArgs...)
}

package clickhouse

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"

	"go.kenn.io/agentsview/internal/db"
)

// chRollupDirtyUnit names a summed (session_id, bucket_key) unit in
// usage_rollup whose deduplication identity also appears in the read's delta
// or cursor rows, so the read ranks that unit from prepared_usage instead.
type chRollupDirtyUnit struct {
	sessionID string
	bucketKey int64
}

// chUsageRollupRead is a usage read's use of one rollup partition.
type chUsageRollupRead struct {
	key string
	// delta and replaced report that the state has changed sessions, whose
	// rows the usage_delta_rows external table holds, and sessions whose
	// stored rows a read skips, which usage_replaced_sessions lists.
	delta, replaced bool
	// fromBucket and toBucket bound the buckets whose rows can fall in the
	// read's padded range; hasFrom and hasTo report that the range has the
	// bound.
	fromBucket, toBucket int64
	hasFrom, hasTo       bool
	// cursorChecked records whether cursorUsageRowsInBounds already ran for
	// this read so dailyUsageCTE does not repeat it.
	cursorChecked bool
	includeCursor bool
	// cursorSQL selects the cursor usage rows the read ranks, if any, with
	// cursorArgs.
	cursorSQL  string
	cursorArgs []any
	// dirtyResolved reports that dirtyUnits has already been resolved against
	// usage_rollup's identity rows before the main query. When true and
	// dirtyUnits is empty, the main query omits both the prepared_usage scan
	// and the dirty-unit exclusion subquery.
	dirtyResolved bool
	dirtyUnits    []chRollupDirtyUnit
}

// chDeltaDedupEvents returns the unique non-"row:" deduplication event
// identities carried by deltaRows, matching chUsageDedupGroupSQL. Row-local
// identities are excluded because usage_rollup never stores them as identity
// rows (chUsageRollupIdentitiesSQL).
func chDeltaDedupEvents(rows [][]any) []string {
	if len(rows) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rows))
	events := make([]string, 0, len(rows))
	for _, row := range rows {
		var event string
		claudeMsgID, _ := row[8].(string)
		if claudeMsgID != "" {
			claudeReqID, _ := row[9].(string)
			event = "claude:" + claudeMsgID + ":" + claudeReqID
		} else {
			source, _ := row[4].(string)
			agent, _ := row[7].(string)
			sourceUUID, _ := row[10].(string)
			if source == "message" && agent != "" && sourceUUID != "" {
				event = "source:" + agent + ":" + sourceUUID
			} else if dedupKey, _ := row[11].(string); dedupKey != "" {
				event = "usage:" + dedupKey
			}
		}
		if event == "" {
			continue
		}
		if _, dup := seen[event]; dup {
			continue
		}
		seen[event] = struct{}{}
		events = append(events, event)
	}
	return events
}

// resolveUsageRollupDirty resolves the summed (session_id, bucket_key) units
// in usage_rollup whose identity collides with the read's delta or cursor rows
// in a single pre-query, avoiding repeated 1.4M-row identity scans and
// empty prepared_usage scans inside the main query. It returns ok=false when
// usage_rollup was dropped concurrently.
func (s *Store) resolveUsageRollupDirty(
	ctx context.Context, r *chUsageRollupRead, state preparedUsageState, f db.UsageFilter, checkCursor bool,
) (bool, error) {
	r.dirtyResolved = true
	if checkCursor {
		includeCursor, err := s.cursorUsageRowsInBounds(ctx, f)
		if err != nil {
			return false, err
		}
		r.cursorChecked = true
		r.includeCursor = includeCursor
		if includeCursor {
			if cursorSQL, cursorArgs, ok := chCursorUsageRowsSQLForBounds(f, chUsageBoundsForFilter(f)); ok {
				r.cursorSQL, r.cursorArgs = cursorSQL, cursorArgs
			}
		}
	}
	var events []string
	if r.delta {
		events = chDeltaDedupEvents(state.deltaRows)
	}
	if len(events) == 0 && r.cursorSQL == "" {
		return true, nil
	}

	queryCtx := ctx
	var sources []string
	var sourceArgs []any
	if len(events) > 0 {
		table, err := ext.NewTable("usage_delta_events", ext.Column("event", "String"))
		if err != nil {
			return false, fmt.Errorf("creating usage_delta_events table: %w", err)
		}
		for _, event := range events {
			if err := table.Append(event); err != nil {
				return false, fmt.Errorf("adding usage_delta_events row: %w", err)
			}
		}
		queryCtx = chdriver.Context(ctx, chdriver.WithExternalTable(table))
		sources = append(sources, "SELECT sipHash64(event) FROM usage_delta_events")
	}
	if r.cursorSQL != "" {
		sources = append(sources, "SELECT sipHash64("+chUsageDedupGroupSQL+") FROM ("+r.cursorSQL+")")
		sourceArgs = append(sourceArgs, r.cursorArgs...)
	}

	where := "rollup_key = ? AND row_kind = 'identity'"
	args := []any{r.key}
	if r.hasFrom {
		where += " AND bucket_key >= ?"
		args = append(args, r.fromBucket)
	}
	if r.hasTo {
		where += " AND bucket_key <= ?"
		args = append(args, r.toBucket)
	}
	where += " AND sort_key IN (" + strings.Join(sources, " UNION ALL ") + ")"
	args = append(args, sourceArgs...)

	rows, err := s.queryContext(queryCtx, "SELECT DISTINCT session_id, bucket_key FROM "+usageRollupTable+" WHERE "+where, args...)
	if isMissingTableError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("resolving clickhouse usage rollup dirty units: %w", err)
	}
	defer rows.Close()

	var replaced map[string]struct{}
	if rep := state.replaced(); len(rep) > 0 {
		replaced = make(map[string]struct{}, len(rep))
		for _, id := range rep {
			replaced[id] = struct{}{}
		}
	}
	var units []chRollupDirtyUnit
	for rows.Next() {
		var u chRollupDirtyUnit
		if err := rows.Scan(&u.sessionID, &u.bucketKey); err != nil {
			return false, fmt.Errorf("scanning clickhouse usage rollup dirty unit: %w", err)
		}
		if _, skip := replaced[u.sessionID]; skip {
			continue
		}
		units = append(units, u)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterating clickhouse usage rollup dirty units: %w", err)
	}
	r.dirtyUnits = units
	return true, nil
}

// withUsageRollupTables returns the context carrying the external tables a
// rollup read needs: state's delta/replaced tables plus usage_dirty_units when
// resolved dirty units exist.
func withUsageRollupTables(
	ctx context.Context, state preparedUsageState, rollup *chUsageRollupRead,
) (context.Context, error) {
	tables, err := usageDeltaTables(state)
	if err != nil {
		return nil, err
	}
	if len(rollup.dirtyUnits) > 0 {
		dirtyTable, err := ext.NewTable("usage_dirty_units",
			ext.Column("session_id", "String"),
			ext.Column("bucket_key", "Int64"),
		)
		if err != nil {
			return nil, fmt.Errorf("creating usage_dirty_units table: %w", err)
		}
		for _, u := range rollup.dirtyUnits {
			if err := dirtyTable.Append(u.sessionID, u.bucketKey); err != nil {
				return nil, fmt.Errorf("adding usage_dirty_units row: %w", err)
			}
		}
		tables = append(tables, dirtyTable)
	}
	if len(tables) == 0 {
		return ctx, nil
	}
	return chdriver.Context(ctx, chdriver.WithExternalTable(tables...)), nil
}

// chDirtyBucketBoundsSQL renders primary-key ts_key bounds on prepared_usage
// covering every bucket in units so ClickHouse prunes to only the granules
// holding those buckets.
func chDirtyBucketBoundsSQL(units []chRollupDirtyUnit) (string, []any) {
	buckets := make([]int64, 0, len(units))
	for _, u := range units {
		buckets = append(buckets, u.bucketKey)
	}
	slices.Sort(buckets)
	buckets = slices.Compact(buckets)
	const maxExactBuckets = 32
	if len(buckets) <= maxExactBuckets {
		clauses := make([]string, len(buckets))
		args := make([]any, 0, 2*len(buckets))
		for i, b := range buckets {
			clauses[i] = "(" + chPreparedUsageKeyColumn + " >= fromUnixTimestamp64Micro(?) AND " +
				chPreparedUsageKeyColumn + " < fromUnixTimestamp64Micro(?))"
			args = append(args, b*1_000_000, (b+chUsageRollupBucketSeconds)*1_000_000)
		}
		return "(" + strings.Join(clauses, " OR ") + ")", args
	}
	return chPreparedUsageKeyColumn + " >= fromUnixTimestamp64Micro(?) AND " +
			chPreparedUsageKeyColumn + " < fromUnixTimestamp64Micro(?)",
		[]any{buckets[0] * 1_000_000, (buckets[len(buckets)-1] + chUsageRollupBucketSeconds) * 1_000_000}
}

// dirtySQL selects the summed units an event of the read's own rows also
// names: a delta row's or a cursor row's. Those units are ranked from
// prepared_usage instead. It is "" when the read has no such rows.
func (r *chUsageRollupRead) dirtySQL() (string, []any) {
	if r.dirtyResolved {
		if len(r.dirtyUnits) == 0 {
			return "", nil
		}
		return "SELECT session_id, bucket_key FROM usage_dirty_units", nil
	}
	var sources []string
	var args []any
	if r.delta {
		sources = append(sources, "SELECT "+chUsageDedupGroupSQL+" AS rollup_event FROM usage_delta_rows")
	}
	if r.cursorSQL != "" {
		sources = append(sources, "SELECT "+chUsageDedupGroupSQL+" AS rollup_event FROM ("+r.cursorSQL+")")
		args = append(args, r.cursorArgs...)
	}
	if len(sources) == 0 {
		return "", nil
	}
	return `SELECT session_id, bucket_key FROM ` + usageRollupTable + `
			WHERE rollup_key = ? AND row_kind = 'identity'
				AND sort_key IN (SELECT sipHash64(rollup_event) FROM (` + strings.Join(sources, " UNION ALL ") + `))`,
		append([]any{r.key}, args...)
}

// skipSQL renders the condition that a rollup row of the session column and
// bucket column is not one the read replaces with live rows.
func (r *chUsageRollupRead) skipSQL(sessionColumn, bucketColumn string) (string, []any) {
	where := ""
	if r.replaced {
		where += " AND " + sessionColumn + " NOT IN (SELECT id FROM usage_replaced_sessions)"
	}
	dirty, args := r.dirtySQL()
	if dirty != "" {
		where += " AND (" + sessionColumn + ", " + bucketColumn + ") NOT IN (" + dirty + ")"
	}
	return where, args
}

// sourceSQL renders, in place of chPreparedUsageSourceSQL, the prepared rows
// the read ranks: the exception rows, every row of the summed units the
// read's own rows name, and the delta rows. where names prepared columns
// without a prefix. A state with raw hosts never reads a rollup.
func (r *chUsageRollupRead) sourceSQL(state preparedUsageState, where string, whereArgs []any) (string, []any) {
	// Exception units hold no summed event, so no row of the read names one.
	// Filter on the full (row_kind, sort_key, bucket_key) ORDER BY prefix so
	// ClickHouse prunes exception granules to the read's date range.
	excWhere := "rollup_key = ? AND row_kind = 'exception' AND sort_key = 0"
	args := []any{r.key}
	if r.hasFrom || r.hasTo {
		excWhere += " AND NOT ts_null"
	}
	if r.hasFrom {
		excWhere += " AND bucket_key >= ?"
		args = append(args, r.fromBucket)
	}
	if r.hasTo {
		excWhere += " AND bucket_key <= ?"
		args = append(args, r.toBucket)
	}
	query := "SELECT " + chPreparedUsageRowColumns + " FROM " + usageRollupTable +
		" WHERE " + excWhere + " AND " + where
	args = append(args, whereArgs...)
	if r.replaced {
		query += " AND session_id NOT IN (SELECT id FROM usage_replaced_sessions)"
	}
	if dirty, dirtyArgs := r.dirtySQL(); dirty != "" {
		query += "\n\t\tUNION ALL\n\t\tSELECT " + chPreparedUsageRowColumns + " FROM prepared_usage WHERE " + where
		args = append(args, whereArgs...)
		if r.dirtyResolved && len(r.dirtyUnits) > 0 {
			bucketWhere, bucketArgs := chDirtyBucketBoundsSQL(r.dirtyUnits)
			query += " AND " + bucketWhere
			args = append(args, bucketArgs...)
		}
		if r.replaced {
			query += " AND session_id NOT IN (SELECT id FROM usage_replaced_sessions)"
		}
		query += " AND (session_id, " + chUsageRollupBucketSQL(chPreparedUsageKeyColumn) + ") IN (" + dirty + ")"
		args = append(args, dirtyArgs...)
	}
	if len(state.changed) > 0 {
		query += "\n\t\tUNION ALL\n\t\tSELECT " + chPreparedUsageRowColumns + " FROM usage_delta_rows WHERE " + where
		args = append(args, whereArgs...)
	}
	return query, args
}

// chUsageRollupSumsSQL selects the rollup's groups a read under f takes, as
// usage pieces: the summed groups of live sessions that pass f's session and
// model filters, dated in f's zone and range, except those the read ranks
// itself.
func chUsageRollupSumsSQL(r *chUsageRollupRead, f db.UsageFilter, evidence bool) (string, []any) {
	localDate, localDateArg := chUsageLocalDateOf(f, "r.ts_null", "toDateTime64(r.bucket_key, 0, 'UTC')")
	machine := "''"
	sessionSelect := "s.id AS id, s.project AS project, s.agent AS agent"
	if f.Breakdowns {
		machine = "a.machine"
		sessionSelect += ", s.machine AS machine"
	}
	evidenceSelect := ""
	if evidence {
		// A summed event has one session and, unless it is a Claude request,
		// one model, so it gives no evidence.
		evidenceSelect = `,
				CAST([] AS Array(String)) AS piece_inexact_models,
				CAST([] AS Array(String)) AS piece_inexact_projects`
	}
	args := []any{localDateArg}
	sessionWhere, sessionArgs := appendChUsageSessionFilterClauses("s.deleted_at IS NULL", nil, f, "")
	args = append(args, sessionArgs...)
	where := "r.rollup_key = ? AND r.row_kind = 'aggregate' AND r.sort_key = 0"
	args = append(args, r.key)
	if r.hasFrom || r.hasTo {
		// The range's timestamp bounds leave rows without a timestamp out.
		where += " AND NOT r.ts_null"
	}
	if r.hasFrom {
		where += " AND r.bucket_key >= ?"
		args = append(args, r.fromBucket)
	}
	if r.hasTo {
		where += " AND r.bucket_key <= ?"
		args = append(args, r.toBucket)
	}
	where, args = appendChUsageSourceFilterClauses(where, args, "r.model", f)
	skip, skipArgs := r.skipSQL("r.session_id", "r.bucket_key")
	where += skip
	args = append(args, skipArgs...)
	datePred := "1"
	if f.From != "" {
		datePred += " AND local_date >= ?"
		args = append(args, f.From)
	}
	if f.To != "" {
		datePred += " AND local_date <= ?"
		args = append(args, f.To)
	}
	return `SELECT * FROM (
			SELECT r.session_id AS session_id, ` + localDate + ` AS local_date,
				a.project AS project, a.agent AS agent, ` + machine + ` AS group_machine,
				r.model AS model, r.provider_id AS provider_id,
				r.r_explicit_key AS explicit_key, r.r_group_kind AS group_kind,
				r.r_group_context AS group_context, r.r_group_band AS group_band,
				r.r_events AS piece_events, r.r_input_tokens AS piece_input,
				r.r_output_tokens AS piece_output, r.r_cache_create AS piece_cache_create,
				r.r_cache_read AS piece_cache_read, r.r_token_cost AS piece_token_cost,
				r.r_savings AS piece_savings, r.r_explicit_cost AS piece_explicit_cost,
				r.r_web_search AS piece_web_search, r.r_price_error AS piece_price_error,
				r.price_model AS piece_price_model, r.source AS piece_source,
				r.message_ordinal AS piece_message_ordinal, r.ts AS piece_ts,
				r.pricing_ts AS piece_pricing_ts, r.cache_create_1h_norm AS piece_cache_create_1h,
				r.r_billable_input AS piece_billable_input, r.r_billable_output AS piece_billable_output,
				r.r_billable_reasoning AS piece_billable_reasoning,
				r.r_billable_cache_create AS piece_billable_cache_create,
				r.r_billable_cache_create_1h AS piece_billable_cache_create_1h,
				r.r_billable_cache_read AS piece_billable_cache_read,
				r.r_reported_cost_rows AS piece_reported_cost_rows,
				r.r_authoritative_cost AS piece_authoritative_cost,
				r.r_authoritative_cost_rows AS piece_authoritative_cost_rows,
				r.recorded_cost_microdollars AS piece_recorded_cost,
				r.usage_dedup_key AS piece_usage_dedup_key` + evidenceSelect + `
			FROM ` + usageRollupTable + ` r
			INNER JOIN (
				SELECT ` + sessionSelect + `
				FROM sessions s WHERE ` + sessionWhere + `
			) a ON a.id = r.session_id
			WHERE ` + where + `
		) WHERE ` + datePred, args
}

// chUsageRollupDeferredGroupsSQL renders, after usage_classified, the daily
// usage group query for rollup reads without cursor rows, pairwise evidence,
// or session filters. Because project, agent, and machine are functionally
// determined by session_id, both GROUP BY stages hash 8 columns instead of 11
// and join sessions once at the end on the already-aggregated rows.
func chUsageRollupDeferredGroupsSQL(r *chUsageRollupRead, f db.UsageFilter, top bool) (string, []any) {
	localDate, localDateArg := chUsageLocalDateOf(f, "r.ts_null", "toDateTime64(r.bucket_key, 0, 'UTC')")
	args := []any{localDateArg, r.key}
	where := "r.rollup_key = ? AND r.row_kind = 'aggregate' AND r.sort_key = 0"
	if r.hasFrom || r.hasTo {
		where += " AND NOT r.ts_null"
	}
	if r.hasFrom {
		where += " AND r.bucket_key >= ?"
		args = append(args, r.fromBucket)
	}
	if r.hasTo {
		where += " AND r.bucket_key <= ?"
		args = append(args, r.toBucket)
	}
	where, args = appendChUsageSourceFilterClauses(where, args, "r.model", f)
	skip, skipArgs := r.skipSQL("r.session_id", "r.bucket_key")
	where += skip
	args = append(args, skipArgs...)
	datePred := "1"
	if f.From != "" {
		datePred += " AND local_date >= ?"
		args = append(args, f.From)
	}
	if f.To != "" {
		datePred += " AND local_date <= ?"
		args = append(args, f.To)
	}
	machineSelect := "''"
	sessionSelect := "s.id AS id, s.project AS project, s.agent AS agent"
	if f.Breakdowns {
		machineSelect = "a.machine"
		sessionSelect += ", s.machine AS machine"
	}
	orderSQL := `ORDER BY g.session_id ASC, g.local_date ASC, project ASC, agent ASC, group_machine ASC,
			g.row_ts ASC, COALESCE(g.row_message_ordinal, -1) ASC, g.row_source ASC,
			g.row_usage_dedup_key ASC, g.model ASC, g.row_price_model ASC`
	if top {
		orderSQL = `ORDER BY g.session_id ASC, g.row_ts ASC, COALESCE(g.row_message_ordinal, -1) ASC,
			g.row_source ASC, g.row_usage_dedup_key ASC, g.model ASC, g.row_price_model ASC`
	}
	return `,
		usage_pieces AS (
			SELECT session_id, local_date, model, provider_id,
				` + chUsageGroupKeySelect + `,
				toInt64(count()) AS piece_events,
				sum(input_tokens_norm) AS piece_input, sum(output_tokens_norm) AS piece_output,
				sum(cache_create_norm) AS piece_cache_create, sum(cache_read_norm) AS piece_cache_read,
				sum(toInt128(p_token_cost)) AS piece_token_cost, sum(toInt128(p_savings)) AS piece_savings,
				sum(toInt128(explicit_cost)) AS piece_explicit_cost,
				sum(billable_web_search_requests) AS piece_web_search,
				` + chUsageGroupPriceErrorSQL + ` AS piece_price_error,
				any(price_model) AS piece_price_model, any(source) AS piece_source,
				any(message_ordinal) AS piece_message_ordinal, any(ts) AS piece_ts,
				any(pricing_ts) AS piece_pricing_ts, any(cache_create_1h_norm) AS piece_cache_create_1h,
				any(billable_input_tokens) AS piece_billable_input,
				any(billable_output_tokens) AS piece_billable_output,
				any(billable_reasoning_tokens) AS piece_billable_reasoning,
				any(billable_cache_creation_tokens) AS piece_billable_cache_create,
				any(billable_cache_creation_1h_tokens) AS piece_billable_cache_create_1h,
				any(billable_cache_read_tokens) AS piece_billable_cache_read,
				toInt64(any(reported_cost_rows)) AS piece_reported_cost_rows,
				any(authoritative_cost) AS piece_authoritative_cost,
				toInt64(any(authoritative_cost_rows)) AS piece_authoritative_cost_rows,
				any(recorded_cost_microdollars) AS piece_recorded_cost,
				any(usage_dedup_key) AS piece_usage_dedup_key
			FROM usage_classified
			GROUP BY session_id, local_date, model, provider_id,
				explicit_key, group_kind, group_context, group_band
			UNION ALL
			SELECT * FROM (
				SELECT r.session_id AS session_id, ` + localDate + ` AS local_date,
					r.model AS model, r.provider_id AS provider_id,
					r.r_explicit_key AS explicit_key, r.r_group_kind AS group_kind,
					r.r_group_context AS group_context, r.r_group_band AS group_band,
					r.r_events AS piece_events, r.r_input_tokens AS piece_input,
					r.r_output_tokens AS piece_output, r.r_cache_create AS piece_cache_create,
					r.r_cache_read AS piece_cache_read, r.r_token_cost AS piece_token_cost,
					r.r_savings AS piece_savings, r.r_explicit_cost AS piece_explicit_cost,
					r.r_web_search AS piece_web_search, r.r_price_error AS piece_price_error,
					r.price_model AS piece_price_model, r.source AS piece_source,
					r.message_ordinal AS piece_message_ordinal, r.ts AS piece_ts,
					r.pricing_ts AS piece_pricing_ts, r.cache_create_1h_norm AS piece_cache_create_1h,
					r.r_billable_input AS piece_billable_input, r.r_billable_output AS piece_billable_output,
					r.r_billable_reasoning AS piece_billable_reasoning,
					r.r_billable_cache_create AS piece_billable_cache_create,
					r.r_billable_cache_create_1h AS piece_billable_cache_create_1h,
					r.r_billable_cache_read AS piece_billable_cache_read,
					r.r_reported_cost_rows AS piece_reported_cost_rows,
					r.r_authoritative_cost AS piece_authoritative_cost,
					r.r_authoritative_cost_rows AS piece_authoritative_cost_rows,
					r.recorded_cost_microdollars AS piece_recorded_cost,
					r.usage_dedup_key AS piece_usage_dedup_key
				FROM ` + usageRollupTable + ` r
				WHERE ` + where + `
			) WHERE ` + datePred + `
		),
		usage_grouped AS (
			SELECT session_id, local_date, model, provider_id,
				explicit_key, group_kind, group_context, group_band,
				sum(piece_events) AS g_events, sum(piece_input) AS g_input,
				sum(piece_output) AS g_output, sum(piece_cache_create) AS g_cache_create,
				sum(piece_cache_read) AS g_cache_read,
				toInt64(sum(piece_token_cost)) AS g_token_cost,
				toInt64(sum(piece_savings)) AS g_savings,
				toInt64(sum(piece_explicit_cost)) AS g_explicit_cost,
				sum(piece_web_search) AS g_web_search,
				max(piece_price_error) AS g_price_error,
				arrayExists(total -> total < toInt128('-9223372036854775808')
					OR total > toInt128('9223372036854775807'),
					[sum(piece_token_cost), sum(piece_savings), sum(piece_explicit_cost)]) AS g_overflow,
				any(piece_price_model) AS row_price_model, any(piece_source) AS row_source,
				any(piece_message_ordinal) AS row_message_ordinal,
				any(piece_ts) AS row_ts, any(piece_pricing_ts) AS row_pricing_ts,
				any(piece_cache_create_1h) AS row_cache_create_1h,
				any(piece_billable_input) AS row_billable_input,
				any(piece_billable_output) AS row_billable_output,
				any(piece_billable_reasoning) AS row_billable_reasoning,
				any(piece_billable_cache_create) AS row_billable_cache_create,
				any(piece_billable_cache_create_1h) AS row_billable_cache_create_1h,
				any(piece_billable_cache_read) AS row_billable_cache_read,
				any(piece_reported_cost_rows) AS row_reported_cost_rows,
				any(piece_authoritative_cost) AS row_authoritative_cost,
				any(piece_authoritative_cost_rows) AS row_authoritative_cost_rows,
				any(piece_recorded_cost) AS row_recorded_cost,
				any(piece_usage_dedup_key) AS row_usage_dedup_key
			FROM usage_pieces
			GROUP BY session_id, local_date, model, provider_id,
				explicit_key, group_kind, group_context, group_band
		)
		SELECT g.session_id, g.local_date, a.project AS project, a.agent AS agent,
			` + machineSelect + ` AS group_machine, g.model, g.provider_id,
			g.explicit_key, g.group_kind, g.group_context, g.group_band,
			g.g_events, g.g_input, g.g_output, g.g_cache_create, g.g_cache_read,
			g.g_token_cost, g.g_savings, g.g_explicit_cost, g.g_web_search,
			g.g_price_error, g.g_overflow,
			g.row_price_model, g.row_source, g.row_message_ordinal,
			g.row_ts, g.row_pricing_ts, g.row_cache_create_1h,
			g.row_billable_input, g.row_billable_output, g.row_billable_reasoning,
			g.row_billable_cache_create, g.row_billable_cache_create_1h, g.row_billable_cache_read,
			g.row_reported_cost_rows, g.row_authoritative_cost, g.row_authoritative_cost_rows,
			g.row_recorded_cost
		FROM usage_grouped g
		INNER JOIN (
			SELECT ` + sessionSelect + `
			FROM sessions s WHERE s.deleted_at IS NULL
		) a ON a.id = g.session_id
		` + orderSQL, args
}

// chUsageRollupGroupsSQL renders, after usage_classified, the daily usage
// group query of a rollup read: the groups of the ranked rows and the
// rollup's sums, as pieces, merged into the groups the query without the
// rollup returns.
func chUsageRollupGroupsSQL(r *chUsageRollupRead, f db.UsageFilter, top, evidence bool) (string, []any) {
	sumsSQL, args := chUsageRollupSumsSQL(r, f, evidence)
	liveEvidence, mergedEvidence := "", ""
	if evidence {
		liveEvidence = `,
				groupUniqArrayArray(inexact_models) AS piece_inexact_models,
				groupUniqArrayArray(inexact_projects) AS piece_inexact_projects`
		mergedEvidence = ", groupUniqArrayArray(piece_inexact_models), groupUniqArrayArray(piece_inexact_projects)"
	}
	return `,
		usage_pieces AS (
			SELECT session_id, local_date, project, agent, group_machine, model, provider_id,
				` + chUsageGroupKeySelect + `,
				toInt64(count()) AS piece_events,
				sum(input_tokens_norm) AS piece_input, sum(output_tokens_norm) AS piece_output,
				sum(cache_create_norm) AS piece_cache_create, sum(cache_read_norm) AS piece_cache_read,
				sum(toInt128(p_token_cost)) AS piece_token_cost, sum(toInt128(p_savings)) AS piece_savings,
				sum(toInt128(explicit_cost)) AS piece_explicit_cost,
				sum(billable_web_search_requests) AS piece_web_search,
				` + chUsageGroupPriceErrorSQL + ` AS piece_price_error,
				any(price_model) AS piece_price_model, any(source) AS piece_source,
				any(message_ordinal) AS piece_message_ordinal, any(ts) AS piece_ts,
				any(pricing_ts) AS piece_pricing_ts, any(cache_create_1h_norm) AS piece_cache_create_1h,
				any(billable_input_tokens) AS piece_billable_input,
				any(billable_output_tokens) AS piece_billable_output,
				any(billable_reasoning_tokens) AS piece_billable_reasoning,
				any(billable_cache_creation_tokens) AS piece_billable_cache_create,
				any(billable_cache_creation_1h_tokens) AS piece_billable_cache_create_1h,
				any(billable_cache_read_tokens) AS piece_billable_cache_read,
				toInt64(any(reported_cost_rows)) AS piece_reported_cost_rows,
				any(authoritative_cost) AS piece_authoritative_cost,
				toInt64(any(authoritative_cost_rows)) AS piece_authoritative_cost_rows,
				any(recorded_cost_microdollars) AS piece_recorded_cost,
				any(usage_dedup_key) AS piece_usage_dedup_key` + liveEvidence + `
			FROM usage_classified
			GROUP BY session_id, local_date, project, agent, group_machine, model, provider_id,
				explicit_key, group_kind, group_context, group_band
			UNION ALL
			` + sumsSQL + `
		)
		SELECT session_id, local_date, project, agent, group_machine, model, provider_id,
			explicit_key, group_kind, group_context, group_band,
			sum(piece_events), sum(piece_input), sum(piece_output),
			sum(piece_cache_create), sum(piece_cache_read),
			toInt64(sum(piece_token_cost)), toInt64(sum(piece_savings)),
			toInt64(sum(piece_explicit_cost)), sum(piece_web_search),
			max(piece_price_error),
			arrayExists(total -> total < toInt128('-9223372036854775808')
				OR total > toInt128('9223372036854775807'),
				[sum(piece_token_cost), sum(piece_savings), sum(piece_explicit_cost)]),
			any(piece_price_model) AS row_price_model, any(piece_source) AS row_source,
			any(piece_message_ordinal) AS row_message_ordinal,
			any(piece_ts) AS row_ts, any(piece_pricing_ts),
			any(piece_cache_create_1h),
			any(piece_billable_input), any(piece_billable_output),
			any(piece_billable_reasoning), any(piece_billable_cache_create),
			any(piece_billable_cache_create_1h), any(piece_billable_cache_read),
			any(piece_reported_cost_rows),
			any(piece_authoritative_cost), any(piece_authoritative_cost_rows),
			any(piece_recorded_cost)` + mergedEvidence + `
		FROM usage_pieces
		GROUP BY session_id, local_date, project, agent, group_machine, model, provider_id,
			explicit_key, group_kind, group_context, group_band
		` + chUsageGroupOrder(top, "any(piece_usage_dedup_key)"), args
}

// usageRollupCache keeps what reads learn about one immutable rollup
// partition: the (model, price_model) pairs of its summed groups and, per
// zone, whether every summed bucket falls on one local date there.
type usageRollupCache struct {
	sync.Mutex
	key   string
	pairs map[[2]string]bool
	zones map[string]bool
}

// usageRollupRead decides whether a read under f can use the rollup of the
// state's prepared rows, and returns its use when it can. priced reports
// that the read prices its groups, which the rollup did under the prepared
// rows' digest, with no custom rates.
func (s *Store) usageRollupRead(
	ctx context.Context, state preparedUsageState, f db.UsageFilter,
	pricingDigest string, customModels [][2]string, priced bool,
) (*chUsageRollupRead, error) {
	if !state.ready || len(state.raw) > 0 {
		return nil, nil
	}
	if priced && (state.pricingDigest == "" || state.pricingDigest != pricingDigest) {
		return nil, nil
	}
	key := usageRollupKey(state.stamp)
	if key == "" {
		return nil, nil
	}
	r := &chUsageRollupRead{key: key, delta: len(state.changed) > 0, replaced: len(state.replaced()) > 0}
	// A bound that is not a time leaves the read to the prepared rows,
	// which apply it as they always have.
	unix := func(bound string) (int64, bool) {
		t, err := time.Parse(time.RFC3339, bound)
		return t.Unix(), err == nil
	}
	bounds := chUsageBoundsForFilter(f)
	if bounds.from != "" {
		from, ok := unix(bounds.from)
		if !ok {
			return nil, nil
		}
		// A bucket holds rows up to 15 minutes after its start.
		r.hasFrom, r.fromBucket = true, from-chUsageRollupBucketSeconds+1
	}
	if bounds.to != "" {
		to, ok := unix(bounds.to)
		if !ok {
			return nil, nil
		}
		r.hasTo, r.toBucket = true, to
	}
	pairs, ok, err := s.usageRollupPairs(ctx, key)
	if err != nil || !ok {
		return nil, err
	}
	if priced {
		for _, pair := range customModels {
			if pairs[pair] {
				return nil, nil
			}
		}
	}
	aligned, err := s.usageRollupZoneAligned(ctx, key, f)
	if err != nil || !aligned {
		return nil, err
	}
	return r, nil
}

// usageRollupPairs returns the (model, price_model) pairs of the partition
// key's summed groups that Go does not see whole. ok is false when the
// partition does not exist.
func (s *Store) usageRollupPairs(ctx context.Context, key string) (map[[2]string]bool, bool, error) {
	c := &s.usageRollups
	c.Lock()
	if c.key == key && c.pairs != nil {
		pairs := c.pairs
		c.Unlock()
		return pairs, true, nil
	}
	c.Unlock()
	var rows uint64
	var found [][]string
	err := s.queryRowContext(ctx, `SELECT count(),
			arrayMap(pair -> [pair.1, pair.2],
				groupUniqArrayIf((model, price_model), row_kind = 'aggregate' AND r_explicit_key = ''))
		FROM `+usageRollupTable+` WHERE rollup_key = ?`, key).Scan(&rows, &found)
	if isMissingTableError(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading usage rollup models: %w", err)
	}
	if rows == 0 {
		return nil, false, nil
	}
	pairs := make(map[[2]string]bool, len(found))
	for _, pair := range found {
		pairs[[2]string{pair[0], pair[1]}] = true
	}
	c.Lock()
	if c.key != key {
		c.key, c.zones = key, map[string]bool{}
	}
	c.pairs = pairs
	c.Unlock()
	return pairs, true, nil
}

// usageRollupZoneAligned reports whether every summed bucket of the
// partition key falls on one local date in f's zone: the zone's offset is a
// multiple of 15 minutes and does not change within the bucket. A read
// without a zone dates rows at one fixed offset.
func (s *Store) usageRollupZoneAligned(ctx context.Context, key string, f db.UsageFilter) (bool, error) {
	if f.Timezone == "" {
		return chUsageFixedOffset(f)%chUsageRollupBucketSeconds == 0, nil
	}
	c := &s.usageRollups
	c.Lock()
	if c.key == key {
		if aligned, ok := c.zones[f.Timezone]; ok {
			c.Unlock()
			return aligned, nil
		}
	}
	c.Unlock()
	var misaligned uint64
	err := s.queryRowContext(ctx, `SELECT count() FROM (
			SELECT DISTINCT bucket_key FROM `+usageRollupTable+`
			WHERE rollup_key = ? AND row_kind = 'aggregate' AND sort_key = 0 AND NOT ts_null
		)
		WHERE timeZoneOffset(toDateTime64(bucket_key, 0, ?)) != timeZoneOffset(toDateTime64(bucket_key + ?, 0, ?))
			OR timeZoneOffset(toDateTime64(bucket_key, 0, ?)) % ? != 0`,
		key, f.Timezone, chUsageRollupBucketSeconds-1, f.Timezone, f.Timezone, chUsageRollupBucketSeconds,
	).Scan(&misaligned)
	if isMissingTableError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking usage rollup dates in %s: %w", f.Timezone, err)
	}
	aligned := misaligned == 0
	c.Lock()
	if c.key == key {
		c.zones[f.Timezone] = aligned
	}
	c.Unlock()
	return aligned, nil
}

// visitRollupDailyUsageGroups reads the daily usage groups with the rollup
// when the read can use it and passes them to visit, reporting whether it
// did. It reads every group before visiting any: a push may drop the
// partition while the query starts, and the read then serves the groups
// without the rollup instead.
func (s *Store) visitRollupDailyUsageGroups(
	ctx context.Context, state preparedUsageState, f db.UsageFilter,
	pricingDigest string, customModels [][2]string, top bool,
	visit func(chDailyUsageGroupRow) error,
) (bool, error) {
	rollup, err := s.usageRollupRead(ctx, state, f, pricingDigest, customModels, true)
	if err != nil || rollup == nil {
		return false, err
	}
	ok, err := s.resolveUsageRollupDirty(ctx, rollup, state, f, !top)
	if err != nil || !ok {
		return false, err
	}
	rollupReadCtx, err := withUsageRollupTables(ctx, state, rollup)
	if err != nil {
		return false, err
	}
	query, args, err := s.dailyUsageGroupSQL(ctx, state, f, pricingDigest, customModels, top, rollup)
	if err != nil {
		return false, err
	}
	var groups []chDailyUsageGroupRow
	err = s.scanDailyUsageGroups(rollupReadCtx, query, args, f.PairwiseSides && !top, func(r chDailyUsageGroupRow) error {
		groups = append(groups, r)
		return nil
	})
	if isMissingTableError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	present, err := usageRollupPresent(ctx, s.conn, rollup.key)
	if err != nil || !present {
		return false, err
	}
	for _, r := range groups {
		if err := visit(r); err != nil {
			return true, err
		}
	}
	return true, nil
}

// rollupUsageSessionRows reads the sessions with usage under f with the
// rollup when the read can use it, reporting whether it did; see
// visitRollupDailyUsageGroups.
func (s *Store) rollupUsageSessionRows(
	ctx context.Context, state preparedUsageState, f db.UsageFilter,
) ([]chUsageSessionRow, bool, error) {
	rollup, err := s.usageRollupRead(ctx, state, f, "", nil, false)
	if err != nil || rollup == nil {
		return nil, false, err
	}
	ok, err := s.resolveUsageRollupDirty(ctx, rollup, state, f, false)
	if err != nil || !ok {
		return nil, false, err
	}
	rollupReadCtx, err := withUsageRollupTables(ctx, state, rollup)
	if err != nil {
		return nil, false, err
	}
	source := usageCTEWith(state, f, "", rollup)
	sumsSQL, sumsArgs := chUsageRollupSumsSQL(rollup, f, false)
	counted, err := s.scanUsageSessionRows(rollupReadCtx, source.cte+`
		SELECT DISTINCT session_id, project, agent
		FROM (
			SELECT session_id, project, agent FROM usage_localized WHERE session_id != ''
			UNION ALL
			SELECT session_id, project, agent FROM (`+sumsSQL+`)
		)
		ORDER BY session_id`, append(source.args, sumsArgs...))
	if isMissingTableError(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	present, err := usageRollupPresent(ctx, s.conn, rollup.key)
	if err != nil || !present {
		return nil, false, err
	}
	return counted, true, nil
}

// scanUsageSessionRows runs a usage session count query.
func (s *Store) scanUsageSessionRows(ctx context.Context, query string, args []any) ([]chUsageSessionRow, error) {
	rows, err := s.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying clickhouse usage session counts: %w", err)
	}
	defer rows.Close()
	var counted []chUsageSessionRow
	for rows.Next() {
		var r chUsageSessionRow
		if err := rows.Scan(&r.sessionID, &r.project, &r.agent); err != nil {
			return nil, fmt.Errorf("scanning clickhouse usage session count: %w", err)
		}
		counted = append(counted, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating clickhouse usage session counts: %w", err)
	}
	return counted, nil
}

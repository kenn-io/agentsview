package clickhouse

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/readbase"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// activityUsageSource is the SQL of the usage rows an Activity report reads,
// in the columns of chPreparedUsageColumns, with its arguments, the
// settings it needs, and the prepared usage state whose external tables it
// names.
type activityUsageSource struct {
	sql      string
	args     []any
	settings string
	state    preparedUsageState
}

// activityUsageSourceFor returns the usage rows in the inclusive range
// bounds: prepared rows when state is ready, else the rows of the raw usage
// tables. A raw read takes every candidate row and the Claude message rows
// of every session; the query only needs the latter for the Claude pairs
// candidates hold.
func activityUsageSourceFor(state preparedUsageState, lowerBound, upperBound string) activityUsageSource {
	if state.ready {
		rangeSQL, rangeArgs := chPreparedActivityRangeSQL(lowerBound, upperBound)
		sourceSQL, sourceArgs := chPreparedUsageSourceColumnsSQL(state, chPreparedUsageColumns, rangeSQL, rangeArgs)
		return activityUsageSource{
			sql: sourceSQL, args: sourceArgs,
			state: state,
		}
	}
	messageBound := " AND COALESCE(m.timestamp, s.started_at) >= " + chTimestampSQL +
		" AND COALESCE(m.timestamp, s.started_at) <= " + chTimestampSQL
	eventBound := " AND COALESCE(ue.occurred_at, s.started_at) >= " + chTimestampSQL +
		" AND COALESCE(ue.occurred_at, s.started_at) <= " + chTimestampSQL
	timestampBound := "(m.timestamp IS NULL OR (m.timestamp >= " + chTimestampSQL +
		" AND m.timestamp <= " + chTimestampSQL + "))"
	query := clickUsageNormalizedQuery(
		timestampBound+" AND "+chUsageStoredMessageEligibility+`
			AND (s.id IN (SELECT id FROM activity_usage_candidates) OR m.claude_message_id != '')`+messageBound,
		chUsageEventEligibility+" AND s.id IN (SELECT id FROM activity_usage_candidates)"+eventBound,
	)
	var args []any
	for range 3 {
		args = append(args, lowerBound, upperBound)
	}
	return activityUsageSource{
		sql: query, args: args,
		// Exact index filtering also reads overlapping newer parts before
		// FINAL. A timestamp correction must not resurrect an older
		// matching version.
		settings: "optimize_move_to_prewhere_if_final = 0, use_skip_indexes_if_final_exact_mode = 1",
	}
}

// keptActivityUsageSums returns the usage of readActivityUsageSums, reusing the sums
// of an earlier report over the same candidates, buckets, and pricing until
// a push changes the mirror's parts. A range in progress moves its effective
// end with every request; its sums still answer while no source row lies
// between the end they were read to and the new one.
func (s *Store) keptActivityUsageSums(
	ctx context.Context, source activityUsageSource, candidates chSessionSet, ids []string,
	lowerBound, upperBound string, q activity.Query, pricing *export.PricingResolver, pricingDigest string,
) ([]activity.UsageRow, error) {
	startUS, endUS := readbase.ActivityUsageSpan(q)
	if startUS >= endUS {
		return []activity.UsageRow{}, nil
	}
	// The parts are those of the request's snapshot, taken before any read,
	// so a push that lands during the read makes the next request miss.
	version, err := s.partsFingerprint(ctx)
	if err != nil {
		return nil, err
	}
	// The range, zone, and bucket decide the bucket windows.
	slot := fmt.Sprintf("%s|%s|%d|%d|%s|%+v|%s|%s", lowerBound, upperBound, q.RangeStart.UnixNano(), q.RangeEnd.UnixNano(),
		q.Loc, q.Bucket, pricingDigest, chSessionIDsDigest(ids))
	if kept, ok := s.activityUsageSums.Get(slot, version); ok && kept[0].Covers(endUS) {
		return readbase.AssembleActivityUsage(pricing, kept[0].Schedule, kept[0].Groups)
	}
	sums, err := s.readActivityUsageSums(ctx, source, candidates, q, pricing, startUS, endUS)
	if err != nil {
		return nil, err
	}
	s.activityUsageSums.Put(slot, version, []*readbase.ActivityUsageSums{sums})
	return readbase.AssembleActivityUsage(pricing, sums.Schedule, sums.Groups)
}

// readActivityUsageSums selects, prices, and sums in SQL the usage
// survivors of an Activity report over the candidate sessions in [startUS,
// endUS). It applies the rules of activity.SelectUsageSurvivorsForSessions
// to the rows a report reads:
//
//   - A row counts when its timestamp lies in the report range and before
//     its effective end.
//   - Each Claude response keeps its snapshot with the most output, then
//     the latest, then the one in the later session, then the first in
//     report order. The snapshot counts for the session of the response's
//     earliest row, with the most web searches any snapshot reported, and
//     drops out when that session is not a candidate. Rows of other
//     sessions take part only as message rows.
//   - Of the survivors that carry one dedup token (see
//     activity.UsageDedupToken), the first in report order counts.
//
// Each survivor is priced as clickActivityUsagePrice prices one row, at the
// rates in effect at its pricing timestamp, and the survivors are summed per
// session, model, and bucket window. A session that may carry a Copilot
// session cost returns its survivors one by one, in report order, for
// activity.AllocateUsageCosts to apportion.
// activityUsagePresence records which survivor branches and raw-session rules
// have eligible rows in the report span, computed in the same scan as
// activityUsageRateKeys so clickActivityUsageSQL can omit dead branches,
// unused raw-order columns, and tie hashing for unkeyed rows.
type activityUsagePresence struct {
	kind0             bool
	kind1Plain        bool
	kind1Colon        bool
	kind2             bool
	kind3             bool
	sessionCost       bool
	claudeSessionCost bool
}

func (p activityUsagePresence) any() bool {
	return p.kind0 || p.kind1Plain || p.kind1Colon || p.kind2 || p.kind3
}

func (s *Store) readActivityUsageSums(
	ctx context.Context, source activityUsageSource, candidates chSessionSet,
	q activity.Query, pricing *export.PricingResolver, startUS, endUS int64,
) (*readbase.ActivityUsageSums, error) {
	keys, nextUS, presence, err := s.activityUsageRateKeys(ctx, source, candidates, startUS, endUS)
	if err != nil {
		return nil, err
	}
	if !presence.any() {
		s.activityUsageQueries.Add(1)
		return &readbase.ActivityUsageSums{EndUS: endUS, NextUS: nextUS}, nil
	}
	bucketStarts := readbase.ActivityUsageBucketStarts(q)
	schedule, groups, err := readbase.PriceActivityUsageGroups(pricing, keys, startUS, endUS,
		func(schedule readbase.UsageRateSchedule) ([]readbase.ActivityUsageGroup, error) {
			return s.readActivityUsageGroups(ctx, source, candidates, presence, schedule, bucketStarts, startUS, endUS)
		})
	if err != nil {
		return nil, err
	}
	return &readbase.ActivityUsageSums{Schedule: schedule, Groups: groups, EndUS: endUS, NextUS: nextUS}, nil
}

// activityUsageRateKeys reads the models and providers of the source rows,
// the first source row at or after endUS, and which survivor branches have
// eligible rows in [startUS, endUS).
func (s *Store) activityUsageRateKeys(
	ctx context.Context, source activityUsageSource, candidates chSessionSet, startUS, endUS int64,
) ([]readbase.UsageRateKey, int64, activityUsagePresence, error) {
	readCtx, err := activityUsageReadContext(ctx, source, nil)
	if err != nil {
		return nil, 0, activityUsagePresence{}, err
	}
	copilot := chSQLString(db.CopilotReportedCostSource)
	query := `WITH activity_usage_candidates AS (` + candidates.body + `)
		SELECT model, provider_id,
			min(if(ts IS NOT NULL AND ts_us >= ?, ts_us, toInt64(` + strconv.FormatInt(math.MaxInt64, 10) + `))),
			max(toUInt8(in_range AND NOT is_claude AND NOT is_kind2 AND usage_dedup_key = '')),
			max(toUInt8(in_range AND is_claude AND NOT is_colon)),
			max(toUInt8(in_range AND is_claude AND is_colon)),
			max(toUInt8(in_range AND NOT is_claude AND is_kind2)),
			max(toUInt8(in_range AND NOT is_claude AND NOT is_kind2 AND usage_dedup_key != '')),
			max(toUInt8(in_range AND is_session_cost)),
			max(toUInt8(in_range AND is_claude AND is_session_cost))
		FROM (
			SELECT model, provider_id, ts,
				toUnixTimestamp64Micro(assumeNotNull(ts)) AS ts_us,
				claude_message_id != '' AS is_claude,
				claude_message_id != '' AND (position(claude_message_id, ':') > 0 OR position(claude_request_id, ':') > 0) AS is_colon,
				agent != '' AND source_uuid != '' AS is_kind2,
				usage_dedup_key,
				cost_source = ` + copilot + ` AND cost_microdollars IS NOT NULL AS is_session_cost,
				ts IS NOT NULL AND ts_us >= ? AND ts_us < ? AS in_range
			FROM (` + source.sql + `)
		) GROUP BY model, provider_id`
	if source.settings != "" {
		query += " SETTINGS " + source.settings
	}
	args := slices.Concat(candidates.args, []any{endUS, startUS, endUS}, source.args)
	rows, err := s.bulk.Query(readCtx, query, args...)
	if err != nil {
		return nil, 0, activityUsagePresence{}, fmt.Errorf("querying clickhouse activity usage models: %w", err)
	}
	defer rows.Close()
	var keys []readbase.UsageRateKey
	nextUS := int64(math.MaxInt64)
	var presence activityUsagePresence
	for rows.Next() {
		var key readbase.UsageRateKey
		var next int64
		var k0, k1Plain, k1Colon, k2, k3, sessCost, claudeSessCost uint8
		if err := rows.Scan(&key.Model, &key.ProviderID, &next, &k0, &k1Plain, &k1Colon, &k2, &k3, &sessCost, &claudeSessCost); err != nil {
			return nil, 0, activityUsagePresence{}, fmt.Errorf("scanning clickhouse activity usage models: %w", err)
		}
		keys = append(keys, key)
		nextUS = min(nextUS, next)
		presence.kind0 = presence.kind0 || k0 != 0
		presence.kind1Plain = presence.kind1Plain || k1Plain != 0
		presence.kind1Colon = presence.kind1Colon || k1Colon != 0
		presence.kind2 = presence.kind2 || k2 != 0
		presence.kind3 = presence.kind3 || k3 != 0
		presence.sessionCost = presence.sessionCost || sessCost != 0
		presence.claudeSessionCost = presence.claudeSessionCost || claudeSessCost != 0
	}
	if err := rows.Err(); err != nil {
		return nil, 0, activityUsagePresence{}, fmt.Errorf("iterating clickhouse activity usage models: %w", err)
	}
	slices.SortFunc(keys, readbase.CompareUsageRateKeys)
	return keys, nextUS, presence, nil
}

// activityUsageReadContext attaches the source's external tables and extra
// to the context a read runs under.
func activityUsageReadContext(ctx context.Context, source activityUsageSource, extra []*ext.Table) (context.Context, error) {
	// A query consumes the tables it sends, so each read builds its own.
	tables, err := usageDeltaTables(source.state)
	if err != nil {
		return nil, err
	}
	tables = append(tables, extra...)
	if len(tables) == 0 {
		return ctx, nil
	}
	return chdriver.Context(ctx, chdriver.WithExternalTable(tables...)), nil
}

// readActivityUsageGroups runs the usage query under schedule.
func (s *Store) readActivityUsageGroups(
	ctx context.Context, source activityUsageSource, candidates chSessionSet, presence activityUsagePresence,
	schedule readbase.UsageRateSchedule, bucketStarts []int64, startUS, endUS int64,
) ([]readbase.ActivityUsageGroup, error) {
	tables, err := activityUsageScheduleTables(schedule, bucketStarts)
	if err != nil {
		return nil, err
	}
	readCtx, err := activityUsageReadContext(ctx, source, tables)
	if err != nil {
		return nil, err
	}
	query, args := clickActivityUsageSQL(source, candidates, presence, startUS, endUS)
	s.activityUsageQueries.Add(1)
	rows, err := s.bulk.Query(readCtx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying clickhouse activity usage: %w", err)
	}
	defer rows.Close()
	var groups []readbase.ActivityUsageGroup
	for rows.Next() {
		var g readbase.ActivityUsageGroup
		var raw, overflow uint8
		if err := rows.Scan(
			&g.Session, &g.Model, &g.ProviderID, &g.Bucket, &g.Rate, &g.Kind, &g.Band,
			&raw, &g.RawTS, &g.RawSession, &g.RawOrd, &g.RawTie,
			&g.Count, &g.Input, &g.Output, &g.Cost, &overflow, &g.MinTS, &g.SessionCost,
		); err != nil {
			return nil, fmt.Errorf("scanning clickhouse activity usage: %w", err)
		}
		g.Raw, g.Overflow = raw != 0, overflow != 0
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating clickhouse activity usage: %w", err)
	}
	return groups, nil
}

// activityUsageScheduleTables returns the external tables the usage query
// prices with: the schedule's rate segments and bands, and the starts of
// the report's bucket windows.
func activityUsageScheduleTables(schedule readbase.UsageRateSchedule, bucketStarts []int64) ([]*ext.Table, error) {
	newTable := func(name string, columns ...[2]string) (*ext.Table, error) {
		declared := make([]func(*ext.Table) error, len(columns))
		for i, c := range columns {
			declared[i] = chExternalColumn(ext.Column, c[0], c[1])
		}
		table, err := ext.NewTable(name, declared...)
		if err != nil {
			return nil, fmt.Errorf("creating %s table: %w", name, err)
		}
		return table, nil
	}
	flag := func(b bool) uint8 {
		if b {
			return 1
		}
		return 0
	}
	rates, err := newTable("activity_usage_rates",
		[2]string{"rate_id", "Int64"}, [2]string{"rate_model", "String"}, [2]string{"rate_provider", "String"},
		[2]string{"from_us", "Int64"}, [2]string{"billed_ok", "UInt8"}, [2]string{"catalog_ok", "UInt8"},
		[2]string{"billed_err", "UInt8"}, [2]string{"rate_in", "Int64"}, [2]string{"rate_out", "Int64"},
		[2]string{"rate_cw", "Int64"}, [2]string{"rate_cw1h", "Int64"}, [2]string{"rate_cr", "Int64"})
	if err != nil {
		return nil, err
	}
	for _, seg := range schedule.Segments() {
		if err := rates.Append(seg.ID, seg.Model, seg.ProviderID, seg.FromUS,
			flag(seg.BilledOK), flag(seg.CatalogOK), flag(seg.BilledErr),
			seg.Input, seg.Output, seg.CacheWrite, seg.CacheWrite1h, seg.CacheRead); err != nil {
			return nil, fmt.Errorf("adding activity usage rate: %w", err)
		}
	}
	bands, err := newTable("activity_usage_bands",
		[2]string{"band_rate", "Int64"}, [2]string{"band_floor", "Int64"}, [2]string{"band_above", "Int64"},
		[2]string{"band_in", "Int64"}, [2]string{"band_out", "Int64"}, [2]string{"band_cw", "Int64"},
		[2]string{"band_cw1h", "Int64"}, [2]string{"band_cr", "Int64"})
	if err != nil {
		return nil, err
	}
	for _, band := range schedule.Bands() {
		if err := bands.Append(band.RateID, band.Floor, band.Above,
			band.Input, band.Output, band.CacheWrite, band.CacheWrite1h, band.CacheRead); err != nil {
			return nil, fmt.Errorf("adding activity usage band: %w", err)
		}
	}
	buckets, err := newTable("activity_usage_buckets",
		[2]string{"bucket_start", "Int64"}, [2]string{"bucket", "Int64"})
	if err != nil {
		return nil, err
	}
	for i, start := range bucketStarts {
		if err := buckets.Append(start, int64(i)); err != nil {
			return nil, fmt.Errorf("adding activity usage bucket: %w", err)
		}
	}
	return []*ext.Table{rates, bands, buckets}, nil
}

// clickActivityUsageTieSQL is a hash, in [0, 2^63), of the columns of a
// source row that report order does not compare. Rows with the same time,
// session, and ordinal come back from a read in no set order, so the query
// orders them by this hash: report order is ts_us, session_id, ord, tie.
var clickActivityUsageTieSQL = `toInt64(bitShiftRight(cityHash64(source, model, provider_id, agent,
	claude_message_id, claude_request_id, source_uuid, usage_dedup_key, input_tokens_norm,
	output_tokens_norm, cache_create_norm, cache_create_1h_norm, cache_read_norm,
	reasoning_tokens_norm, web_search_requests_norm, isNull(cost_microdollars),
	ifNull(cost_microdollars, 0), cost_source, isNull(recorded_cost_microdollars),
	ifNull(recorded_cost_microdollars, 0), ` + clickActivityUsagePricingUSSQL + `), 1))`

// clickActivityUsagePricingUSSQL is a source row's pricing timestamp in
// microseconds, readbase.ActivityUsageNullPricingUS when it has none.
var clickActivityUsagePricingUSSQL = `ifNull(toUnixTimestamp64Micro(pricing_ts), toInt64(` +
	strconv.FormatInt(readbase.ActivityUsageNullPricingUS, 10) + `))`

// clickActivityUsageSQL renders the usage query of readActivityUsageSums over
// source for the candidate sessions and the eligible microseconds
// [startUS, endUS). It reads the external tables of
// activityUsageScheduleTables and uses presence to omit empty survivor
// branches and raw-session tracking when no rows need them.
func clickActivityUsageSQL(
	source activityUsageSource, candidates chSessionSet, presence activityUsagePresence, startUS, endUS int64,
) (string, []any) {
	requestSources := make([]string, len(usagefacts.RequestScopedSources))
	for i, s := range usagefacts.RequestScopedSources {
		requestSources[i] = chSQLString(s)
	}
	requestScoped := "has_ord OR source IN (" + strings.Join(requestSources, ", ") +
		") OR startsWith(source, " + chSQLString(usagefacts.RequestScopedSourcePrefix) + ")"
	copilot := chSQLString(db.CopilotReportedCostSource)
	wide := func(expr string) string { return "toInt128(" + expr + ")" }
	cw1h := "least(cache_create_1h, cache_create)"
	pick := func(band, base string) string { return "if(band_found = 1, " + band + ", " + base + ")" }
	tokenCost := "intDiv(" + wide("input") + " * " + pick("band_in", "rate_in") + " + " +
		wide("if(output = 0, reasoning, output)") + " * " + pick("band_out", "rate_out") + " + " +
		wide("cache_create - "+cw1h) + " * " + pick("band_cw", "rate_cw") + " + " +
		wide(cw1h) + " * " + pick("band_cw1h", "rate_cw1h") + " + " +
		wide("cache_read") + " * " + pick("band_cr", "rate_cr") + " + 500000, 1000000)"
	webFee := wide("web_billed") + " * " + strconv.FormatInt(export.WebSearchRequestMicrodollars, 10)
	sourceSessionCostRow := "cost_source = " + copilot + " AND cost_microdollars IS NOT NULL"
	// A pair whose IDs hold no colon joins into a dedup token no other pair
	// shares, so only pairs with one need deduplicating by token.
	colon := "(position(claude_message_id, ':') > 0 OR position(claude_request_id, ':') > 0)"
	bestKey := "(output_tokens_norm, ts_us, session_id, -ord, -tie)"
	const maxInt64, minInt64 = "toInt128(9223372036854775807)", "toInt128(-9223372036854775808)"
	overflows := "max(row_cost) > " + maxInt64 + " OR min(row_cost) < " + minInt64 +
		" OR sum(row_cost) > " + maxInt64 + " OR sum(row_cost) < " + minInt64

	type colSpec struct{ name, expr string }
	rawOrderCols := []colSpec{
		{"session_id", "session_id"},
		{"ord", "ord"},
		{"tie", "tie"},
	}
	coreCols := []colSpec{
		{"has_ord", "message_ordinal IS NOT NULL"},
		{"ts_us", "ts_us"},
		{"pricing_us", clickActivityUsagePricingUSSQL},
		{"source", "source"},
		{"model", "model"},
		{"provider_id", "provider_id"},
		{"input", "input_tokens_norm"},
		{"output", "output_tokens_norm"},
		{"cache_create", "cache_create_norm"},
		{"cache_create_1h", "cache_create_1h_norm"},
		{"cache_read", "cache_read_norm"},
		{"reasoning", "reasoning_tokens_norm"},
		{"cost", "cost_microdollars"},
		{"cost_source", "cost_source"},
		{"recorded_cost", "recorded_cost_microdollars"},
	}
	survivorCols := func(withRaw bool) []colSpec {
		if !withRaw {
			return coreCols
		}
		return slices.Concat(rawOrderCols, coreCols)
	}
	selectCols := func(cols []colSpec) string {
		parts := make([]string, len(cols))
		for i, c := range cols {
			if c.expr == c.name {
				parts[i] = c.name
			} else {
				parts[i] = c.expr + " AS " + c.name
			}
		}
		return strings.Join(parts, ", ")
	}
	tuplePack := func(cols []colSpec) string {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = c.expr
		}
		return "tuple(" + strings.Join(parts, ", ") + ")"
	}
	tupleUnpack := func(alias string, cols []colSpec) string {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = fmt.Sprintf("%s.%d AS %s", alias, i+1, c.name)
		}
		return strings.Join(parts, ", ")
	}

	// snapshotsHash deduplicates Claude message/request pairs by hash GROUP BY
	// instead of sorting every row for a window function. Each pair keeps the
	// snapshot maximizing bestKey, attributed to the earliest row's session and
	// carrying the maximum web_search_requests across the pair.
	snapshotsHash := func(extraWhere string, withRaw, includePairIDs bool) string {
		cols := survivorCols(withRaw)
		pairCols := ""
		if includePairIDs {
			pairCols = ", claude_message_id, claude_request_id"
		}
		return `SELECT ` + tupleUnpack("best", cols) + pairCols + `, account_session, web_billed
			FROM (
				SELECT claude_message_id, claude_request_id,
					argMax(` + tuplePack(cols) + `, ` + bestKey + `) AS best,
					argMin(session_id, (ts_us, session_id, ord)) AS account_session,
					max(web_search_requests_norm) AS web_billed
				FROM (
					SELECT *, toInt64(ifNull(message_ordinal, -1)) AS ord, ` + clickActivityUsageTieSQL + ` AS tie
					FROM activity_usage_in_range
					WHERE claude_message_id != ''` + extraWhere + `
						AND (source = 'message' OR session_id IN (SELECT id FROM activity_usage_candidates))
				)
				GROUP BY claude_message_id, claude_request_id
				HAVING account_session IN (SELECT id FROM activity_usage_candidates)
			)`
	}

	hasKind23 := presence.kind2 || presence.kind3
	hasDedupKind := presence.kind1Plain || hasKind23
	plainClaudeCond := "claude_message_id != ''"
	if presence.kind1Colon {
		plainClaudeCond = "claude_message_id != '' AND NOT " + colon
	}
	var kind23Where, kind23GroupBy, keyedHashExpr string
	switch {
	case presence.kind2 && presence.kind3:
		kind23Where = "((agent != '' AND source_uuid != '') OR usage_dedup_key != '')"
		kind23GroupBy = "if(agent != '' AND source_uuid != '', 2, 3), if(agent != '' AND source_uuid != '', concat(agent, ':', source_uuid), usage_dedup_key)"
		keyedHashExpr = "if(agent != '' AND source_uuid != '', cityHash64(toUInt8(2), concat(agent, ':', source_uuid)), cityHash64(toUInt8(3), usage_dedup_key))"
	case presence.kind2:
		kind23Where = "agent != '' AND source_uuid != ''"
		kind23GroupBy = "concat(agent, ':', source_uuid)"
		keyedHashExpr = "cityHash64(toUInt8(2), concat(agent, ':', source_uuid))"
	case presence.kind3:
		kind23Where = "(agent = '' OR source_uuid = '') AND usage_dedup_key != ''"
		kind23GroupBy = "usage_dedup_key"
		keyedHashExpr = "cityHash64(toUInt8(3), usage_dedup_key)"
	}
	const claudeHashExpr = "cityHash64(toUInt8(1), claude_message_id, claude_request_id)"
	var unifiedHashExpr string
	switch {
	case presence.kind1Plain && hasKind23:
		unifiedHashExpr = "if(claude_message_id != '', " + claudeHashExpr + ", " + keyedHashExpr + ")"
	case presence.kind1Plain:
		unifiedHashExpr = claudeHashExpr
	case hasKind23:
		unifiedHashExpr = keyedHashExpr
	}

	// Most Claude pairs and keyed rows appear once in a range. Materializing
	// only the 64-bit hashes with count() > 1 lets singletons pass straight
	// through alongside token_kind = 0 in one scan without tie-hashing or
	// hash-table materialization. Omitting the candidate filter here is a
	// conservative superset: any extra hash or 64-bit collision simply routes
	// those rows to the exact-key GROUP BY branch where candidate and exact-key
	// rules apply.
	var dupHashesCTE, dedupWhere string
	if hasDedupKind {
		var dupParts []string
		if presence.kind1Plain {
			dupParts = append(dupParts, "("+plainClaudeCond+")")
		}
		if hasKind23 {
			dupParts = append(dupParts, "(claude_message_id = '' AND "+kind23Where+")")
		}
		dedupWhere = strings.Join(dupParts, " OR ")
		dupHashesCTE = `
		activity_usage_dup_hashes AS MATERIALIZED (
			SELECT ` + unifiedHashExpr + ` AS h
			FROM activity_usage_in_range
			WHERE ` + dedupWhere + `
			GROUP BY h
			HAVING count() > 1
		),`
	}

	keyedPackCols := func(cols []colSpec) (pack []colSpec, acctExpr, webExpr string) {
		if presence.sessionCost {
			// session_id is already element 1; reuse it for account_session.
			pack = append(slices.Clone(cols), colSpec{"web_billed", "web_search_requests_norm"})
			return pack, "%s.1", fmt.Sprintf("%%s.%d", len(pack))
		}
		pack = append(slices.Clone(cols),
			colSpec{"account_session", "session_id"},
			colSpec{"web_billed", "web_search_requests_norm"},
		)
		return pack, fmt.Sprintf("%%s.%d", len(cols)+1), fmt.Sprintf("%%s.%d", len(cols)+2)
	}

	var branches []string
	if presence.kind0 || hasDedupKind {
		cols := survivorCols(presence.sessionCost)
		var passExprs []colSpec
		for _, c := range cols {
			switch c.name {
			case "ord":
				passExprs = append(passExprs, colSpec{"ord", "toInt64(ifNull(message_ordinal, -1))"})
			case "tie":
				passExprs = append(passExprs, colSpec{"tie", clickActivityUsageTieSQL})
			default:
				passExprs = append(passExprs, c)
			}
		}
		var passConds []string
		if presence.kind0 {
			passConds = append(passConds, "(claude_message_id = '' AND (agent = '' OR source_uuid = '') AND usage_dedup_key = '')")
		}
		if hasDedupKind {
			passConds = append(passConds, "(("+dedupWhere+") AND "+unifiedHashExpr+" NOT IN (SELECT h FROM activity_usage_dup_hashes))")
		}
		branches = append(branches, `SELECT `+selectCols(passExprs)+`,
				session_id AS account_session, web_search_requests_norm AS web_billed
			FROM activity_usage_in_range
			WHERE session_id IN (SELECT id FROM activity_usage_candidates)
				AND (`+strings.Join(passConds, " OR ")+`)`)
	}
	if presence.kind1Plain && hasKind23 {
		// Deduplicate duplicate Claude pairs and duplicate keyed rows in one
		// scan using conditional aggregates so prepared_usage is read once for
		// both duplicate sets.
		cols := survivorCols(presence.sessionCost)
		keyedPack, acctFmt, webFmt := keyedPackCols(cols)
		outerCols := make([]string, 0, len(cols)+2)
		for i, c := range cols {
			outerCols = append(outerCols, fmt.Sprintf("if(dedup_kind = 1, best_claude.%d, best_keyed.%d) AS %s", i+1, i+1, c.name))
		}
		outerCols = append(outerCols,
			"if(dedup_kind = 1, claude_acct, "+fmt.Sprintf(acctFmt, "best_keyed")+") AS account_session",
			"if(dedup_kind = 1, claude_web, "+fmt.Sprintf(webFmt, "best_keyed")+") AS web_billed",
		)
		var kindExpr, key1Expr string
		switch {
		case presence.kind2 && presence.kind3:
			kindExpr = "if(claude_message_id != '', toUInt8(1), if(agent != '' AND source_uuid != '', toUInt8(2), toUInt8(3)))"
			key1Expr = "if(claude_message_id != '', claude_message_id, if(agent != '' AND source_uuid != '', concat(agent, ':', source_uuid), usage_dedup_key))"
		case presence.kind2:
			kindExpr = "if(claude_message_id != '', toUInt8(1), toUInt8(2))"
			key1Expr = "if(claude_message_id != '', claude_message_id, concat(agent, ':', source_uuid))"
		default:
			kindExpr = "if(claude_message_id != '', toUInt8(1), toUInt8(3))"
			key1Expr = "if(claude_message_id != '', claude_message_id, usage_dedup_key)"
		}
		branches = append(branches, `SELECT `+strings.Join(outerCols, ", ")+`
			FROM (
				SELECT `+kindExpr+` AS dedup_kind,
					`+key1Expr+` AS dedup_k1,
					if(claude_message_id != '', claude_request_id, '') AS dedup_k2,
					argMaxIf(`+tuplePack(cols)+`, `+bestKey+`, claude_message_id != '') AS best_claude,
					argMinIf(session_id, (ts_us, session_id, ord), claude_message_id != '') AS claude_acct,
					maxIf(web_search_requests_norm, claude_message_id != '') AS claude_web,
					argMinIf(`+tuplePack(keyedPack)+`, (ts_us, session_id, ord, tie), claude_message_id = '') AS best_keyed
				FROM (
					SELECT *, toInt64(ifNull(message_ordinal, -1)) AS ord, `+clickActivityUsageTieSQL+` AS tie
					FROM activity_usage_in_range
					WHERE (`+dedupWhere+`)
						AND ((claude_message_id != '' AND source = 'message') OR session_id IN (SELECT id FROM activity_usage_candidates))
						AND `+unifiedHashExpr+` IN (SELECT h FROM activity_usage_dup_hashes)
				)
				GROUP BY dedup_kind, dedup_k1, dedup_k2
				HAVING dedup_kind != 1 OR claude_acct IN (SELECT id FROM activity_usage_candidates)
			)`)
	} else if hasKind23 {
		cols := survivorCols(presence.sessionCost)
		packCols, acctFmt, webFmt := keyedPackCols(cols)
		unpack := tupleUnpack("best", cols) + ", " + fmt.Sprintf(acctFmt, "best") + " AS account_session, " + fmt.Sprintf(webFmt, "best") + " AS web_billed"
		branches = append(branches, `SELECT `+unpack+`
			FROM (
				SELECT argMin(`+tuplePack(packCols)+`, (ts_us, session_id, ord, tie)) AS best
				FROM (
					SELECT *, toInt64(ifNull(message_ordinal, -1)) AS ord, `+clickActivityUsageTieSQL+` AS tie
					FROM activity_usage_in_range
					WHERE claude_message_id = '' AND `+kind23Where+`
						AND session_id IN (SELECT id FROM activity_usage_candidates)
						AND `+keyedHashExpr+` IN (SELECT h FROM activity_usage_dup_hashes)
				)
				GROUP BY `+kind23GroupBy+`
			)`)
	} else if presence.kind1Plain {
		extraWhere := " AND " + claudeHashExpr + " IN (SELECT h FROM activity_usage_dup_hashes)"
		if presence.kind1Colon {
			extraWhere = " AND NOT " + colon + extraWhere
		}
		branches = append(branches, snapshotsHash(extraWhere, presence.sessionCost, false))
	}
	if presence.kind1Colon {
		extraWhere := ""
		if presence.kind1Plain {
			extraWhere = " AND " + colon
		}
		// Stage 2 needs (ts_us, session_id, ord, tie) from stage 1 even when
		// downstream does not need raw-order columns.
		stage1 := snapshotsHash(extraWhere, true, true)
		var stage2Cols []colSpec
		for _, c := range survivorCols(presence.sessionCost) {
			stage2Cols = append(stage2Cols, colSpec{c.name, c.name})
		}
		stage2Cols = append(stage2Cols,
			colSpec{"account_session", "account_session"},
			colSpec{"web_billed", "web_billed"},
		)
		branches = append(branches, `SELECT `+tupleUnpack("best", stage2Cols)+`
			FROM (
				SELECT argMin(`+tuplePack(stage2Cols)+`, (ts_us, session_id, ord, tie)) AS best
				FROM (`+stage1+`)
				GROUP BY concat(claude_message_id, ':', claude_request_id)
			)`)
	}

	var rawSessionsCTE string
	var rawFlagExpr, rawSelectCols, rawGroupByCols, sessionCostSelect, sessionCostMaxSelect string
	if presence.sessionCost {
		rawBranches := []string{
			`SELECT session_id FROM activity_usage_in_range
			WHERE session_id IN (SELECT id FROM activity_usage_candidates) AND ` + sourceSessionCostRow,
		}
		if presence.claudeSessionCost {
			rawBranches = append(rawBranches, `SELECT argMin(session_id, (ts_us, session_id, toInt64(ifNull(message_ordinal, -1))))
			FROM activity_usage_in_range
			WHERE claude_message_id != ''
				AND (source = 'message' OR session_id IN (SELECT id FROM activity_usage_candidates))
				AND (claude_message_id, claude_request_id) IN (
					SELECT claude_message_id, claude_request_id FROM activity_usage_in_range
					WHERE claude_message_id != ''
						AND (source = 'message' OR session_id IN (SELECT id FROM activity_usage_candidates))
						AND `+sourceSessionCostRow+`
				)
			GROUP BY claude_message_id, claude_request_id`)
		}
		rawSessionsCTE = `
		activity_usage_raw_sessions AS (
			` + strings.Join(rawBranches, "\n\t\t\tUNION ALL\n\t\t\t") + `
		),`
		rawFlagExpr = `,
				account_session IN (SELECT session_id FROM activity_usage_raw_sessions) AS raw`
		rawSelectCols = `toUInt8(raw) AS raw_group,
			if(raw, ts_us, 0) AS raw_ts, if(raw, session_id, '') AS raw_session, if(raw, ord, 0) AS raw_ord,
			if(raw, tie, 0) AS raw_tie`
		rawGroupByCols = `,
			raw_group, raw_ts, raw_session, raw_ord, raw_tie`
		sessionCostSelect = `if(cost IS NOT NULL AND cost_source = ` + copilot + `, cost, NULL) AS session_cost,`
		sessionCostMaxSelect = `max(session_cost) AS session_cost_max`
	} else {
		rawSelectCols = `toUInt8(0) AS raw_group,
			toInt64(0) AS raw_ts, '' AS raw_session, toInt64(0) AS raw_ord, toInt64(0) AS raw_tie`
		sessionCostMaxSelect = `CAST(NULL AS Nullable(Int64)) AS session_cost_max`
	}

	query := `WITH activity_usage_candidates AS (` + candidates.body + `),
		activity_usage_source AS (` + source.sql + `),
		activity_usage_in_range AS (
			SELECT *, toUnixTimestamp64Micro(assumeNotNull(ts)) AS ts_us
			FROM activity_usage_source
			WHERE ts IS NOT NULL AND ts_us >= ? AND ts_us < ?
		),` + dupHashesCTE + `
		activity_usage_survivors AS (
			` + strings.Join(branches, "\n\t\t\tUNION ALL\n\t\t\t") + `
		),` + rawSessionsCTE + `
		activity_usage_rated AS (
			SELECT u.*, r.rate_found, r.rate_id, r.billed_ok, r.catalog_ok, r.billed_err,
				r.rate_in, r.rate_out, r.rate_cw, r.rate_cw1h, r.rate_cr,
				` + sessionCostSelect + `
				multiIf(cost IS NOT NULL AND cost_source != ` + copilot + `, cost,
					recorded_cost > 0 AND catalog_ok = 0, recorded_cost, NULL) AS reported_cost,
				multiIf(
					rate_found = 0, '` + readbase.UsageKindMissingRate + `',
					reported_cost IS NOT NULL, '` + readbase.UsageKindReported + `',
					input = 0 AND output = 0 AND reasoning = 0 AND cache_create = 0
						AND cache_read = 0 AND web_billed = 0, '` + readbase.UsageKindZero + `',
					billed_err = 1, '` + readbase.UsageKindBillingErr + `',
					billed_ok = 0, '` + readbase.UsageKindUnresolved + `',
					` + requestScoped + `, '` + readbase.UsageKindRequest + `',
					'` + readbase.UsageKindAggregate + `') AS price_kind,
				if(price_kind = '` + readbase.UsageKindRequest + `', input + cache_create + cache_read, -1) AS band_probe
			FROM activity_usage_survivors u
			ASOF LEFT JOIN (SELECT *, toUInt8(1) AS rate_found FROM activity_usage_rates) r
				ON u.model = r.rate_model AND u.provider_id = r.rate_provider AND u.pricing_us >= r.from_us
		),
		activity_usage_priced AS (
			SELECT k.*, if(b.band_found = 1, b.band_above, -1) AS price_band,
				multiIf(
					price_kind = '` + readbase.UsageKindReported + `', ` + wide("reported_cost") + `,
					price_kind = '` + readbase.UsageKindUnresolved + `', ` + webFee + `,
					price_kind IN ('` + readbase.UsageKindRequest + `', '` + readbase.UsageKindAggregate + `'), ` + tokenCost + ` + ` + webFee + `,
					` + wide("0") + `) AS row_cost` + rawFlagExpr + `,
				toUInt8(0) AS bucket_key
			FROM activity_usage_rated k
			ASOF LEFT JOIN (SELECT *, toUInt8(1) AS band_found FROM activity_usage_bands) b
				ON k.rate_id = b.band_rate AND k.band_probe >= b.band_floor
		)
		SELECT account_session, model, provider_id, if(w.bucket_found = 1, w.bucket, -1) AS bucket_index,
			if(rate_found = 1, rate_id, -1) AS rate, price_kind, toInt64(price_band) AS band, ` + rawSelectCols + `,
			toInt64(count()) AS rows, toInt64(sum(input)) AS input_sum, toInt64(sum(output)) AS output_sum,
			toInt64(if(` + overflows + `, 0, sum(row_cost))) AS cost_sum,
			toUInt8(` + overflows + `) AS overflow, min(ts_us) AS min_ts, ` + sessionCostMaxSelect + `
		FROM activity_usage_priced p
		ASOF LEFT JOIN (SELECT *, toUInt8(0) AS bucket_key, toUInt8(1) AS bucket_found FROM activity_usage_buckets) w
			ON p.bucket_key = w.bucket_key AND p.ts_us >= w.bucket_start
		GROUP BY account_session, model, provider_id, bucket_index, rate, price_kind, band` + rawGroupByCols
	var settings []string
	if source.settings != "" {
		settings = append(settings, source.settings)
	}
	if hasDedupKind {
		settings = append(settings, "enable_materialized_cte = 1")
	}
	if len(settings) > 0 {
		query += " SETTINGS " + strings.Join(settings, ", ")
	}
	args := slices.Clone(candidates.args)
	args = append(args, source.args...)
	args = append(args, startUS, endUS)
	return query, args
}

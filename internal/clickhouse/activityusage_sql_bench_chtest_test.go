//go:build chtest

package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/readbase"
)

type activityUsageBenchSpec struct {
	name             string
	rows             int
	sessions         int
	candidatePct     int
	includeColon     bool
	includeCopilot   bool
	deltaSessions    int
	deltaRowsPerSess int
}

type activityUsageBenchFixture struct {
	conn         *sql.DB
	store        *Store
	source       activityUsageSource
	candidateIDs []string
	q            activity.Query
	startUS      int64
	endUS        int64
}

func newActivityUsageBenchFixture(b *testing.B, spec activityUsageBenchSpec) *activityUsageBenchFixture {
	b.Helper()
	ctx := b.Context()
	dsn, database := chtest.FreshDatabase(b)
	conn := chtest.Open(b, dsn, database)
	require.NoError(b, EnsureSchemaOn(ctx, conn))
	target := Target{URL: dsn, Database: database}
	store := newTestStore(b, conn, target)

	exec := func(query string, args ...any) {
		b.Helper()
		_, err := conn.ExecContext(ctx, query, args...)
		require.NoError(b, err, query)
	}
	exec("SYSTEM STOP VIEW prepare_usage")

	rangeStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rangeEnd := rangeStart.AddDate(0, 8, 0) // 8 months (~243 days)
	spanSeconds := int64(rangeEnd.Sub(rangeStart) / time.Second)

	// Distribution mirrors an 8-month mirror:
	//   - ~57% Claude token_kind = 1 (~15% duplicate pairs; optionally ~2% colon pairs)
	//   - ~33% unkeyed token_kind = 0
	//   - ~10% keyed token_kind IN (2, 3) (7% source_uuid, 3% usage_dedup_key)
	//   - Optionally ~1% of sessions carry Copilot session-cost rows.
	claudeNonColonEnd := 57
	colonExpr := "0"
	if spec.includeColon {
		claudeNonColonEnd = 55
		colonExpr = "(bucket >= 55 AND bucket < 57)"
	}
	copilotExpr := "0"
	if spec.includeCopilot {
		copilotExpr = "(sess_num % 100 = 0 AND number % 17 = 0)"
	}

	// Insert in chunks so memory stays bounded while seeding 2.4M rows quickly.
	const chunkSize = 600_000
	for offset := 0; offset < spec.rows; offset += chunkSize {
		count := min(chunkSize, spec.rows-offset)
		// About 15% of Claude rows share a pair with an earlier row (pair_id = intDiv(number * 85, 100)).
		query := fmt.Sprintf(`INSERT INTO prepared_usage (
				session_id, message_ordinal, ts, pricing_ts, source, model,
				provider_id, agent, claude_message_id, claude_request_id, source_uuid, usage_dedup_key,
				input_tokens_norm, output_tokens_norm, cache_create_norm, cache_create_1h_norm,
				cache_read_norm, reasoning_tokens_norm, web_search_requests_norm,
				cost_microdollars, cost_source, recorded_cost_microdollars,
				price_model, price_key, snapshot_revision, ts_key,
				stored_priced, stored_token_cost, stored_savings,
				stored_billed_context_id, stored_unbilled_context_id,
				stored_request_scoped, stored_band, stored_price_error
			)
			SELECT
				concat('s', toString(sess_num)) AS session_id,
				if(number %% 11 = 0, CAST(NULL AS Nullable(Int64)), toInt64(number %% 200)) AS message_ordinal,
				row_ts AS ts,
				if(number %% 29 = 0, CAST(NULL AS Nullable(DateTime64(6, 'UTC'))), row_ts) AS pricing_ts,
				if(number %% 11 = 0, 'event', 'message') AS source,
				['model-a', 'model-a', 'model-b', 'night-model', 'kimi-for-coding'][if(number %% 10 = 0, number %% 5, sess_num %% 5) + 1] AS model,
				['anthropic', 'anthropic', 'anthropic', 'openai'][sess_num %% 4 + 1] AS provider_id,
				multiIf(is_claude, 'claude', is_kind2, 'codex', is_kind3, 'gemini', 'claude') AS agent,
				multiIf(
					is_colon, if(number %% 2 = 0, concat('msg:c', toString(number %% 500)), concat('msg', toString(number %% 500))),
					is_claude, concat('msg-', toString(intDiv(number * 85, 100))),
					''
				) AS claude_message_id,
				multiIf(
					is_colon, if(number %% 2 = 0, 'r', concat(':c', toString(number %% 500), ':r')),
					is_claude, concat('req-', toString(intDiv(number * 85, 100))),
					''
				) AS claude_request_id,
				if(is_kind2, concat('uuid-', toString(intDiv(number * 90, 100))), '') AS source_uuid,
				if(is_kind3, concat('dedup-', toString(intDiv(number * 90, 100))), '') AS usage_dedup_key,
				toInt64(500 + (number * 131) %% 250000) AS input_tokens_norm,
				toInt64(50 + (number * 37) %% 4000) AS output_tokens_norm,
				toInt64((number * 73) %% 12000) AS cache_create_norm,
				toInt64((number * 19) %% 2000) AS cache_create_1h_norm,
				toInt64((number * 97) %% 80000) AS cache_read_norm,
				toInt64(if(number %% 7 = 0, (number * 13) %% 500, 0)) AS reasoning_tokens_norm,
				toInt64(if(number %% 23 = 0, number %% 4, 0)) AS web_search_requests_norm,
				multiIf(
					is_copilot, CAST(toInt64(5000 + (number %% 50000)) AS Nullable(Int64)),
					number %% 50 = 0, CAST(toInt64(100 + (number %% 2000)) AS Nullable(Int64)),
					CAST(NULL AS Nullable(Int64))
				) AS cost_microdollars,
				multiIf(
					is_copilot, %s,
					number %% 50 = 0, 'reported',
					''
				) AS cost_source,
				if(number %% 40 = 0, CAST(toInt64(250 + (number %% 1000)) AS Nullable(Int64)), CAST(NULL AS Nullable(Int64))) AS recorded_cost_microdollars,
				'model-a' AS price_model,
				hex(sipHash128(number)) AS price_key,
				toUInt128(1) AS snapshot_revision,
				row_ts AS ts_key,
				toInt64(1) AS stored_priced,
				toInt64(1000) AS stored_token_cost,
				toInt64(200) AS stored_savings,
				'ctx-billed-synthetic-id' AS stored_billed_context_id,
				'ctx-unbilled-synthetic-id' AS stored_unbilled_context_id,
				true AS stored_request_scoped,
				toInt64(0) AS stored_band,
				'' AS stored_price_error
			FROM (
				SELECT
					number,
					number %% 100 AS bucket,
					(number * 2654435761) %% %d AS sess_num,
					toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
						+ toIntervalSecond(intDiv(sess_num * %d, %d) + (number %% 1800))
						+ toIntervalMicrosecond(number %% 1000) AS row_ts,
					bucket < %d AS is_claude_plain,
					%s AS is_colon,
					is_claude_plain OR is_colon AS is_claude,
					(bucket >= 57 AND bucket < 64) AS is_kind2,
					(bucket >= 64 AND bucket < 67) AS is_kind3,
					%s AS is_copilot
				FROM numbers(%d, %d)
			)`,
			chSQLString(usagedb.CopilotReportedCostSource),
			spec.sessions,
			spanSeconds-3600, spec.sessions,
			claudeNonColonEnd,
			colonExpr,
			copilotExpr,
			offset, count,
		)
		exec(query)
	}

	// Build candidate session list (~candidatePct% of sessions).
	candidateCount := spec.sessions * spec.candidatePct / 100
	candidateIDs := make([]string, candidateCount)
	for i := range candidateCount {
		candidateIDs[i] = fmt.Sprintf("s%d", i)
	}

	// Simulate a small set of recently pushed sessions in usage_delta_rows,
	// matching production where prepared_usage is combined with recent deltas.
	state := preparedUsageState{ready: true}
	if spec.deltaSessions > 0 && spec.deltaRowsPerSess > 0 {
		state.changed = make([]string, spec.deltaSessions)
		deltaTS := rangeStart.Add(24 * time.Hour)
		for i := range spec.deltaSessions {
			sid := fmt.Sprintf("s%d", i)
			state.changed[i] = sid
			for j := range spec.deltaRowsPerSess {
				ord := int64(j)
				ts := deltaTS.Add(time.Duration(i*10+j) * time.Second)
				state.deltaRows = append(state.deltaRows, []any{
					sid, &ord, &ts, &ts, "message", "model-a", "anthropic", "claude",
					fmt.Sprintf("delta-msg-%d-%d", i, j), fmt.Sprintf("delta-req-%d-%d", i, j), "", "",
					int64(1200), int64(300), int64(100), int64(0), int64(500), int64(0), int64(0),
					(*int64)(nil), "", (*int64)(nil),
					"model-a", fmt.Sprintf("delta-pk-%d-%d", i, j), big.NewInt(2), ts,
					int64(1), int64(100), int64(0), "ctx-delta", "", true, int64(0), "",
				})
			}
		}
	}

	lowerBound := rangeStart.Format(time.RFC3339Nano)
	upperBound := rangeEnd.Format(time.RFC3339Nano)
	source := activityUsageSourceFor(state, lowerBound, upperBound)

	q := activity.Query{
		Loc:          time.UTC,
		RangeStart:   rangeStart,
		RangeEnd:     rangeEnd,
		EffectiveEnd: rangeEnd,
		Bucket:       activity.BucketSpec{Unit: activity.BucketDay, NominalSeconds: 86400},
	}
	startUS, endUS := readbase.ActivityUsageSpan(q)

	return &activityUsageBenchFixture{
		conn:         conn,
		store:        store,
		source:       source,
		candidateIDs: candidateIDs,
		q:            q,
		startUS:      startUS,
		endUS:        endUS,
	}
}

func (f *activityUsageBenchFixture) candidateContext(ctx context.Context, comment string, extra chdriver.Settings) (context.Context, chSessionSet, error) {
	table, err := ext.NewTable("activity_candidate_ids", ext.Column("id", "String"))
	if err != nil {
		return nil, chSessionSet{}, err
	}
	for _, id := range f.candidateIDs {
		if err := table.Append(id); err != nil {
			return nil, chSessionSet{}, err
		}
	}
	settings := chdriver.Settings{"log_comment": comment}
	maps.Copy(settings, extra)
	ctx = chdriver.Context(ctx,
		chdriver.WithExternalTable(table),
		chdriver.WithSettings(settings),
	)
	return ctx, chSessionSet{body: "SELECT id FROM activity_candidate_ids"}, nil
}

func (f *activityUsageBenchFixture) logTopProcessors(b *testing.B, comment string) {
	b.Helper()
	ctx := b.Context()
	_, err := f.conn.ExecContext(ctx, "SYSTEM FLUSH LOGS query_log, processors_profile_log")
	require.NoError(b, err)
	rows, err := f.conn.QueryContext(ctx, `SELECT
			name,
			round(sum(elapsed_us) / 1000.0, 1) AS proc_ms,
			sum(input_rows) AS in_rows,
			sum(output_rows) AS out_rows
		FROM system.processors_profile_log
		WHERE query_id IN (
			SELECT query_id FROM system.query_log
			WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND log_comment = ?
		)
		GROUP BY name
		ORDER BY proc_ms DESC
		LIMIT 12`, comment)
	if err != nil {
		b.Logf("processors_profile_log unavailable: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var step string
		var procMS float64
		var inRows, outRows uint64
		require.NoError(b, rows.Scan(&step, &procMS, &inRows, &outRows))
		b.Logf("proc: %-28s proc=%.1fms in=%d out=%d", step, procMS, inRows, outRows)
	}
	require.NoError(b, rows.Err())
}

func (f *activityUsageBenchFixture) reportQueryLog(b *testing.B, comment string, iters int) {
	b.Helper()
	ctx := b.Context()
	_, err := f.conn.ExecContext(ctx, "SYSTEM FLUSH LOGS query_log")
	require.NoError(b, err)

	var queries, durationMS, readRows, readBytes, peakMem, cpuUS uint64
	require.NoError(b, f.conn.QueryRowContext(ctx, `SELECT
			count(),
			sum(query_duration_ms),
			sum(read_rows),
			sum(read_bytes),
			max(memory_usage),
			sum(ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds'])
		FROM system.query_log
		WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND log_comment = ?`, comment).Scan(
		&queries, &durationMS, &readRows, &readBytes, &peakMem, &cpuUS))

	n := float64(iters)
	b.ReportMetric(float64(queries)/n, "queries/op")
	b.ReportMetric(float64(durationMS)/n, "server-ms/op")
	b.ReportMetric(float64(cpuUS)/1000.0/n, "cpu-ms/op")
	b.ReportMetric(float64(readRows)/n, "read-rows/op")
	b.ReportMetric(float64(readBytes)/(1024*1024)/n, "read-MiB/op")
	b.ReportMetric(float64(peakMem)/(1024*1024), "peak-mem-MiB")

	// Log per-statement breakdown for the first iteration to inspect rate-keys vs main usage query.
	rows, err := f.conn.QueryContext(ctx, `SELECT
			query_duration_ms,
			read_rows,
			read_bytes,
			memory_usage,
			ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds'],
			left(replaceAll(query, '\n', ' '), 120)
		FROM system.query_log
		WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND log_comment = ?
		ORDER BY event_time_microseconds ASC
		LIMIT 4`, comment)
	require.NoError(b, err)
	defer rows.Close()
	for rows.Next() {
		var dMS, rRows, rBytes, mem, qCPU uint64
		var snippet string
		require.NoError(b, rows.Scan(&dMS, &rRows, &rBytes, &mem, &qCPU, &snippet))
		b.Logf("query: dur=%dms cpu=%.1fms read_rows=%d read_MiB=%.1f mem_MiB=%.1f sql=%s",
			dMS, float64(qCPU)/1000.0, rRows, float64(rBytes)/(1024*1024), float64(mem)/(1024*1024), strings.TrimSpace(snippet))
	}
	require.NoError(b, rows.Err())
}

// BenchmarkActivityUsageSQL measures readActivityUsageSums (rate-key scan +
// usage survivor selection, pricing, and aggregation) on synthetic data
// matching an 8-month Activity report (~2.4M rows, ~180K sessions) as well as
// a smaller dataset that exercises colon pairs and Copilot session costs.
func BenchmarkActivityUsageSQL(b *testing.B) {
	specs := []activityUsageBenchSpec{
		{
			name:             "typical_2.4m",
			rows:             2_400_000,
			sessions:         180_000,
			candidatePct:     95,
			includeColon:     false,
			includeCopilot:   false,
			deltaSessions:    20,
			deltaRowsPerSess: 5,
		},
		{
			name:             "all_branches_240k",
			rows:             240_000,
			sessions:         18_000,
			candidatePct:     95,
			includeColon:     true,
			includeCopilot:   true,
			deltaSessions:    10,
			deltaRowsPerSess: 3,
		},
	}

	for _, spec := range specs {
		b.Run(spec.name, func(b *testing.B) {
			f := newActivityUsageBenchFixture(b, spec)
			pricing := sqlUsageTestResolver(b)

			// Warmup one iteration outside measurement so ClickHouse caches marks/tables,
			// with processor profiling enabled to report top execution steps.
			warmComment := fmt.Sprintf("bench-activity-usage-warm-%s-%d", spec.name, time.Now().UnixNano())
			warmCtx, warmCand, err := f.candidateContext(b.Context(), warmComment, chdriver.Settings{"log_processors_profiles": 1})
			require.NoError(b, err)
			warmSums, err := f.store.readActivityUsageSums(warmCtx, f.source, warmCand, f.q, pricing, f.startUS, f.endUS)
			require.NoError(b, err)
			require.NotEmpty(b, warmSums.Groups)
			b.Logf("groups=%d", len(warmSums.Groups))
			f.logTopProcessors(b, warmComment)

			comment := fmt.Sprintf("bench-activity-usage-%s-%d", spec.name, time.Now().UnixNano())
			var wall time.Duration
			iters := 0
			for b.Loop() {
				b.StopTimer()
				iterCtx, cand, err := f.candidateContext(b.Context(), comment, nil)
				require.NoError(b, err)
				b.StartTimer()

				start := time.Now()
				sums, err := f.store.readActivityUsageSums(iterCtx, f.source, cand, f.q, pricing, f.startUS, f.endUS)
				wall += time.Since(start)
				require.NoError(b, err)
				require.NotEmpty(b, sums.Groups)
				iters++
			}
			b.StopTimer()
			b.ReportMetric(float64(wall.Milliseconds())/float64(iters), "wall-ms/op")
			f.reportQueryLog(b, comment, iters)
		})
	}
}

//go:build chtest

package clickhouse

import (
	"database/sql"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
)

type usageRollupBenchFixture struct {
	conn          *sql.DB
	store         *Store
	stamp         string
	pricingDigest string
	rangeStart    time.Time
	rangeEnd      time.Time
	sessions      int
	// dirtySamples holds (claude_message_id, claude_request_id, ts) pairs
	// that exist in summed usage_rollup identity rows inside the 30-day window.
	dirtySamples []usageRollupDirtySample
}

type usageRollupDirtySample struct {
	msgID string
	reqID string
	ts    time.Time
}

const (
	usageRollupBenchRows          = 2_400_000
	usageRollupBenchSessions      = 180_000
	usageRollupBenchPricingDigest = "bench-pricing-digest-v1"
)

func newUsageRollupBenchFixture(b *testing.B) *usageRollupBenchFixture {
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
	rangeEnd := rangeStart.AddDate(0, 8, 0) // 8 months (2026-01-01 .. 2026-09-01)
	spanSeconds := int64(rangeEnd.Sub(rangeStart) / time.Second)

	// Seed sessions across 6 active parts with ~20% updated versions so FINAL
	// exercises ReplacingMergeTree merging across parts as on production.
	const sessionBatch = 30_000
	for partIdx := range 6 {
		offset := partIdx * sessionBatch
		pushVer := uint64(partIdx + 1)
		exec(fmt.Sprintf(`INSERT INTO sessions (
				id, project, project_assigned, machine, agent,
				display_name, session_name, first_message,
				started_at, ended_at, created_at,
				message_count, user_message_count, is_automated, group_key, push_version
			)
			SELECT
				concat('s', toString(number)) AS id,
				concat('proj-', toString(number %% 24)) AS project,
				true AS project_assigned,
				['host-a', 'host-b', 'host-c'][number %% 3 + 1] AS machine,
				['claude', 'claude', 'codex', 'gemini'][number %% 4 + 1] AS agent,
				concat('Session ', toString(number)) AS display_name,
				concat('sess-', toString(number)) AS session_name,
				'synthetic prompt text' AS first_message,
				s_ts AS started_at,
				s_ts + toIntervalSecond(600) AS ended_at,
				s_ts AS created_at,
				toInt64(13) AS message_count,
				toInt64(4) AS user_message_count,
				(number %% 25 = 0) AS is_automated,
				concat('grp-', toString(number %% 500)) AS group_key,
				toUInt64(%d) AS push_version
			FROM (
				SELECT
					number,
					toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
						+ toIntervalSecond(intDiv(number * %d, %d)) AS s_ts
				FROM numbers(%d, %d)
			)`, pushVer, spanSeconds-3600, usageRollupBenchSessions, offset, sessionBatch))

		// Re-insert 6,000 earlier sessions with a newer push_version to keep
		// multiple ReplacingMergeTree versions across parts.
		if partIdx > 0 {
			exec(fmt.Sprintf(`INSERT INTO sessions (
					id, project, project_assigned, machine, agent,
					display_name, session_name, first_message,
					started_at, ended_at, created_at,
					message_count, user_message_count, is_automated, group_key, push_version
				)
				SELECT
					concat('s', toString(number)) AS id,
					concat('proj-', toString(number %% 24)) AS project,
					true AS project_assigned,
					['host-a', 'host-b', 'host-c'][number %% 3 + 1] AS machine,
					['claude', 'claude', 'codex', 'gemini'][number %% 4 + 1] AS agent,
					concat('Session ', toString(number)) AS display_name,
					concat('sess-', toString(number)) AS session_name,
					'synthetic prompt text updated' AS first_message,
					s_ts AS started_at,
					s_ts + toIntervalSecond(660) AS ended_at,
					s_ts AS created_at,
					toInt64(14) AS message_count,
					toInt64(4) AS user_message_count,
					(number %% 25 = 0) AS is_automated,
					concat('grp-', toString(number %% 500)) AS group_key,
					toUInt64(%d) AS push_version
				FROM (
					SELECT
						number,
						toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
							+ toIntervalSecond(intDiv(number * %d, %d)) AS s_ts
					FROM numbers(%d, 6000)
				)`, pushVer+10, spanSeconds-3600, usageRollupBenchSessions, (partIdx-1)*sessionBatch))
		}
	}

	// Seed 2.4M prepared_usage rows across 4 parts so refreshUsageRollup yields
	// realistic identity (~1.4M), aggregate (~250k), and exception (~40k) sizes.
	// Most rows of a session stay within one 15-minute bucket; ~2% of sessions
	// have a Claude request spanning two buckets to populate exception rows.
	const chunkSize = 600_000
	for offset := 0; offset < usageRollupBenchRows; offset += chunkSize {
		count := min(chunkSize, usageRollupBenchRows-offset)
		exec(fmt.Sprintf(`INSERT INTO prepared_usage (
				session_id, message_ordinal, ts, pricing_ts, source, model,
				provider_id, agent, claude_message_id, claude_request_id, source_uuid, usage_dedup_key,
				input_tokens_norm, output_tokens_norm, cache_create_norm, cache_create_1h_norm,
				cache_read_norm, reasoning_tokens_norm, web_search_requests_norm,
				cost_microdollars, cost_source, recorded_cost_microdollars,
				price_model, price_key, snapshot_revision, ts_key,
				snapshot_count, snapshot_hash, pricing_digest, price_count,
				stored_priced, stored_token_cost, stored_savings,
				stored_billed_context_id, stored_unbilled_context_id,
				stored_request_scoped, stored_band, stored_price_error
			)
			SELECT
				concat('s', toString(sess_num)) AS session_id,
				toInt64(row_in_sess) AS message_ordinal,
				row_ts AS ts,
				row_ts AS pricing_ts,
				'message' AS source,
				['model-a', 'model-a', 'model-b', 'model-c'][if(row_in_sess = 12, (sess_num + 1) %% 4, sess_num %% 4) + 1] AS model,
				['anthropic', 'anthropic', 'openai', 'google'][sess_num %% 4 + 1] AS provider_id,
				['claude', 'claude', 'codex', 'gemini'][sess_num %% 4 + 1] AS agent,
				multiIf(
					is_claude AND is_cross_bucket_pair, concat('xmsg-', toString(sess_num)),
					is_claude AND is_same_bucket_dup, concat('msg-', toString(sess_num), '-', toString(row_in_sess - 1)),
					is_claude, concat('msg-', toString(sess_num), '-', toString(row_in_sess)),
					''
				) AS claude_message_id,
				multiIf(
					is_claude AND is_cross_bucket_pair, concat('xreq-', toString(sess_num)),
					is_claude AND is_same_bucket_dup, concat('req-', toString(sess_num), '-', toString(row_in_sess - 1)),
					is_claude, concat('req-', toString(sess_num), '-', toString(row_in_sess)),
					''
				) AS claude_request_id,
				if(is_source_uuid, concat('uuid-', toString(sess_num), '-', toString(row_in_sess)), '') AS source_uuid,
				'' AS usage_dedup_key,
				toInt64(500 + (number * 131) %% 150000) AS input_tokens_norm,
				toInt64(50 + (number * 37) %% 3000) AS output_tokens_norm,
				toInt64((number * 73) %% 10000) AS cache_create_norm,
				toInt64((number * 19) %% 1500) AS cache_create_1h_norm,
				toInt64((number * 97) %% 60000) AS cache_read_norm,
				toInt64(if(number %% 7 = 0, (number * 13) %% 500, 0)) AS reasoning_tokens_norm,
				toInt64(if(number %% 29 = 0, 1, 0)) AS web_search_requests_norm,
				CAST(NULL AS Nullable(Int64)) AS cost_microdollars,
				'' AS cost_source,
				CAST(NULL AS Nullable(Int64)) AS recorded_cost_microdollars,
				['model-a', 'model-a', 'model-b', 'model-c'][if(row_in_sess = 12, (sess_num + 1) %% 4, sess_num %% 4) + 1] AS price_model,
				hex(sipHash128(number)) AS price_key,
				toUInt128(1) AS snapshot_revision,
				row_ts AS ts_key,
				toUInt64(%d) AS snapshot_count,
				toUInt64(123456789) AS snapshot_hash,
				%s AS pricing_digest,
				toUInt64(100000) AS price_count,
				toInt64(1) AS stored_priced,
				toInt64(1000 + (number %% 5000)) AS stored_token_cost,
				toInt64(200 + (number %% 1000)) AS stored_savings,
				'ctx-billed-synthetic-id' AS stored_billed_context_id,
				'ctx-unbilled-synthetic-id' AS stored_unbilled_context_id,
				true AS stored_request_scoped,
				toInt64(0) AS stored_band,
				'' AS stored_price_error
			FROM (
				SELECT
					number,
					intDiv(number * %d, %d) AS sess_num,
					number - intDiv(sess_num * %d, %d) AS row_in_sess,
					(sess_num %% 4 < 2) AS is_claude,
					(sess_num %% 4 = 2 AND row_in_sess < 6) AS is_source_uuid,
					(sess_num %% 30 = 0 AND row_in_sess IN (0, 1)) AS is_cross_bucket_pair,
					(NOT is_cross_bucket_pair AND row_in_sess IN (2, 7)) AS is_same_bucket_dup,
					toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
						+ toIntervalSecond(intDiv(sess_num * %d, %d)
							+ if(is_cross_bucket_pair AND row_in_sess = 1, 1000, row_in_sess * 30))
						+ toIntervalMicrosecond(number %% 1000) AS row_ts
				FROM numbers(%d, %d)
			)`,
			usageRollupBenchSessions,
			chSQLString(usageRollupBenchPricingDigest),
			usageRollupBenchSessions, usageRollupBenchRows,
			usageRollupBenchRows, usageRollupBenchSessions,
			spanSeconds-3600, usageRollupBenchSessions,
			offset, count,
		))
	}

	require.NoError(b, refreshUsageRollup(ctx, conn, false))
	stamp, err := readPreparedUsageStamp(ctx, conn)
	require.NoError(b, err)
	require.NotEmpty(b, stamp)

	// Log table counts so benchmark output records exact fixture shape.
	var idRows, aggRows, excRows uint64
	require.NoError(b, conn.QueryRowContext(ctx, `SELECT
		countIf(row_kind = 'identity'),
		countIf(row_kind = 'aggregate'),
		countIf(row_kind = 'exception')
		FROM usage_rollup`).Scan(&idRows, &aggRows, &excRows))
	b.Logf("fixture: prepared_usage=%d sessions=%d rollup(identity=%d aggregate=%d exception=%d)",
		usageRollupBenchRows, usageRollupBenchSessions, idRows, aggRows, excRows)

	// Collect 20 Claude pairs from summed sessions inside the last 30 days
	// for the dirty-match sub-benchmark.
	var dirtySamples []usageRollupDirtySample
	rows, err := conn.QueryContext(ctx, `SELECT claude_message_id, claude_request_id, ts_key
		FROM prepared_usage
		WHERE ts_key >= toDateTime64('2026-08-10 00:00:00', 6, 'UTC')
		  AND ts_key <= toDateTime64('2026-08-25 00:00:00', 6, 'UTC')
		  AND claude_message_id != ''
		  AND NOT startsWith(claude_message_id, 'xmsg-')
		LIMIT 20`)
	require.NoError(b, err)
	defer rows.Close()
	for rows.Next() {
		var sample usageRollupDirtySample
		require.NoError(b, rows.Scan(&sample.msgID, &sample.reqID, &sample.ts))
		dirtySamples = append(dirtySamples, sample)
	}
	require.NoError(b, rows.Err())
	require.Len(b, dirtySamples, 20)

	return &usageRollupBenchFixture{
		conn:          conn,
		store:         store,
		stamp:         stamp,
		pricingDigest: usageRollupBenchPricingDigest,
		rangeStart:    rangeStart,
		rangeEnd:      rangeEnd,
		sessions:      usageRollupBenchSessions,
		dirtySamples:  dirtySamples,
	}
}

func (f *usageRollupBenchFixture) buildState(deltaSessions, deltaRowsPerSess int, includeDirty bool) preparedUsageState {
	state := preparedUsageState{
		ready:         true,
		stamp:         f.stamp,
		pricingDigest: f.pricingDigest,
	}
	if deltaSessions == 0 || deltaRowsPerSess == 0 {
		return state
	}
	state.changed = make([]string, deltaSessions)
	state.deltaRows = make([][]any, 0, deltaSessions*deltaRowsPerSess)
	// Pick sessions in the last 30 days so delta rows land inside the 30-day window.
	baseSess := f.sessions - deltaSessions - 10
	deltaBaseTS := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	dirtyIdx := 0
	for i := range deltaSessions {
		sid := fmt.Sprintf("s%d", baseSess+i)
		state.changed[i] = sid
		for j := range deltaRowsPerSess {
			ord := int64(j)
			ts := deltaBaseTS.Add(time.Duration(i*30+j) * time.Second)
			msgID := fmt.Sprintf("delta-msg-%d-%d", i, j)
			reqID := fmt.Sprintf("delta-req-%d-%d", i, j)
			if includeDirty && j == 0 && dirtyIdx < len(f.dirtySamples) {
				msgID = f.dirtySamples[dirtyIdx].msgID
				reqID = f.dirtySamples[dirtyIdx].reqID
				ts = f.dirtySamples[dirtyIdx].ts.Add(time.Second)
				dirtyIdx++
			}
			state.deltaRows = append(state.deltaRows, []any{
				sid, &ord, &ts, &ts, "message", "model-a", "anthropic", "claude",
				msgID, reqID, "", "",
				int64(1200), int64(300), int64(100), int64(0), int64(500), int64(0), int64(0),
				(*int64)(nil), "", (*int64)(nil),
				"model-a", fmt.Sprintf("delta-pk-%d-%d", i, j), big.NewInt(2), ts,
				int64(1), int64(1200), int64(250),
				"ctx-billed-synthetic-id", "ctx-unbilled-synthetic-id",
				true, int64(0), "",
			})
		}
	}
	return state
}

func (f *usageRollupBenchFixture) logTopProcessors(b *testing.B, comment string) {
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
			WHERE current_database = currentDatabase()
			  AND type = 'QueryFinish'
			  AND log_comment = ?
			  AND startsWith(trimLeft(query, ' \n\t\r'), 'WITH usage_raw AS')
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

func (f *usageRollupBenchFixture) reportQueryLog(b *testing.B, comment string, iters int) {
	b.Helper()
	ctx := b.Context()
	_, err := f.conn.ExecContext(ctx, "SYSTEM FLUSH LOGS query_log")
	require.NoError(b, err)

	var queries, durationMS, readRows, readBytes, peakMem, cpuUS, optUS, analysisUS, setsBuilt uint64
	require.NoError(b, f.conn.QueryRowContext(ctx, `SELECT
			count(),
			sum(query_duration_ms),
			sum(read_rows),
			sum(read_bytes),
			max(memory_usage),
			sum(ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds']),
			sum(ProfileEvents['QueryPlanOptimizeMicroseconds']),
			sum(ProfileEvents['QueryAnalysisMicroseconds']),
			sum(ProfileEvents['SetsBuiltFromSubquery'])
		FROM system.query_log
		WHERE current_database = currentDatabase()
		  AND type = 'QueryFinish'
		  AND log_comment = ?`, comment).Scan(
		&queries, &durationMS, &readRows, &readBytes, &peakMem, &cpuUS, &optUS, &analysisUS, &setsBuilt))

	var mainMS, mainOptUS, mainAnaUS, mainRows, mainBytes uint64
	require.NoError(b, f.conn.QueryRowContext(ctx, `SELECT
			sum(query_duration_ms),
			sum(ProfileEvents['QueryPlanOptimizeMicroseconds']),
			sum(ProfileEvents['QueryAnalysisMicroseconds']),
			sum(read_rows),
			sum(read_bytes)
		FROM system.query_log
		WHERE current_database = currentDatabase()
		  AND type = 'QueryFinish'
		  AND log_comment = ?
		  AND startsWith(trimLeft(query, ' \n\t\r'), 'WITH usage_raw AS')`, comment).Scan(
		&mainMS, &mainOptUS, &mainAnaUS, &mainRows, &mainBytes))

	n := float64(iters)
	b.ReportMetric(float64(queries)/n, "queries/op")
	b.ReportMetric(float64(durationMS)/n, "total-server-ms/op")
	b.ReportMetric(float64(mainMS)/n, "server-ms/op")
	b.ReportMetric(float64(mainOptUS)/1000.0/n, "opt-ms/op")
	b.ReportMetric(float64(mainAnaUS)/1000.0/n, "analysis-ms/op")
	b.ReportMetric(float64(cpuUS)/1000.0/n, "cpu-ms/op")
	b.ReportMetric(float64(readRows)/n, "total-read-rows/op")
	b.ReportMetric(float64(mainRows)/n, "read-rows/op")
	b.ReportMetric(float64(mainBytes)/(1024*1024)/n, "read-MiB/op")
	b.ReportMetric(float64(peakMem)/(1024*1024), "peak-mem-MiB")
	b.ReportMetric(float64(setsBuilt)/n, "sets/op")

	rows, err := f.conn.QueryContext(ctx, `SELECT
			query_duration_ms,
			round(ProfileEvents['QueryPlanOptimizeMicroseconds'] / 1000.0, 1),
			round(ProfileEvents['QueryAnalysisMicroseconds'] / 1000.0, 1),
			read_rows,
			read_bytes,
			result_rows,
			memory_usage,
			ProfileEvents['SetsBuiltFromSubquery'],
			left(replaceAll(query, '\n', ' '), 100)
		FROM system.query_log
		WHERE current_database = currentDatabase()
		  AND type = 'QueryFinish'
		  AND log_comment = ?
		ORDER BY event_time_microseconds ASC
		LIMIT 6`, comment)
	require.NoError(b, err)
	defer rows.Close()
	for rows.Next() {
		var dMS, rRows, rBytes, resRows, mem, sets uint64
		var optMS, anaMS float64
		var snippet string
		require.NoError(b, rows.Scan(&dMS, &optMS, &anaMS, &rRows, &rBytes, &resRows, &mem, &sets, &snippet))
		b.Logf("stmt: dur=%dms opt=%.1fms ana=%.1fms read_rows=%d read_MiB=%.1f res_rows=%d mem_MiB=%.1f sets=%d sql=%s",
			dMS, optMS, anaMS, rRows, float64(rBytes)/(1024*1024), resRows, float64(mem)/(1024*1024), sets, strings.TrimSpace(snippet))
	}
	require.NoError(b, rows.Err())
}

// BenchmarkUsageRollupDailyQuery benchmarks the 30-day daily usage rollup read
// (visitRollupDailyUsageGroups -> dailyUsageGroupSQL) on synthetic data matching
// a 2.4M-row prepared_usage mirror with 180k sessions across 6 active parts,
// ~1.4M rollup identity rows, ~260k aggregate rows, ~40k exception rows, and
// ~100k pending delta rows.
func BenchmarkUsageRollupDailyQuery(b *testing.B) {
	f := newUsageRollupBenchFixture(b)
	filter := db.UsageFilter{
		From:       "2026-08-03",
		To:         "2026-09-01",
		Timezone:   "America/New_York",
		Breakdowns: true,
	}

	cases := []struct {
		name             string
		deltaSessions    int
		deltaRowsPerSess int
		includeDirty     bool
	}{
		{name: "30d_delta_100k", deltaSessions: 200, deltaRowsPerSess: 500, includeDirty: false},
		{name: "30d_delta_100k_dirty", deltaSessions: 200, deltaRowsPerSess: 500, includeDirty: true},
		{name: "30d_no_delta", deltaSessions: 0, deltaRowsPerSess: 0, includeDirty: false},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			state := f.buildState(tc.deltaSessions, tc.deltaRowsPerSess, tc.includeDirty)

			runOnce := func(comment string, extra chdriver.Settings) (int, error) {
				settings := chdriver.Settings{"log_comment": comment}
				maps.Copy(settings, extra)
				ctx := chdriver.Context(b.Context(), chdriver.WithSettings(settings))
				groups := 0
				served, err := f.store.visitRollupDailyUsageGroups(
					ctx, state, filter, f.pricingDigest, nil, false,
					func(chDailyUsageGroupRow) error {
						groups++
						return nil
					},
				)
				if err != nil {
					return 0, err
				}
				if !served {
					return 0, fmt.Errorf("expected rollup read to be served")
				}
				return groups, nil
			}

			// Warmup populates usageRollupPairs/usageRollupZoneAligned cache and
			// captures processor profiles outside measurement.
			warmComment := fmt.Sprintf("bench-usage-rollup-warm-%s-%d", tc.name, time.Now().UnixNano())
			warmGroups, err := runOnce(warmComment, chdriver.Settings{"log_processors_profiles": 1})
			require.NoError(b, err)
			require.Positive(b, warmGroups)
			b.Logf("groups=%d delta_rows=%d", warmGroups, len(state.deltaRows))
			f.logTopProcessors(b, warmComment)

			comment := fmt.Sprintf("bench-usage-rollup-%s-%d", tc.name, time.Now().UnixNano())
			var wall time.Duration
			iters := 0
			for b.Loop() {
				start := time.Now()
				groups, err := runOnce(comment, nil)
				wall += time.Since(start)
				require.NoError(b, err)
				require.Equal(b, warmGroups, groups)
				iters++
			}
			b.StopTimer()
			b.ReportMetric(float64(wall.Milliseconds())/float64(iters), "wall-ms/op")
			f.reportQueryLog(b, comment, iters)
		})
	}
}

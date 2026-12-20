//go:build chtest

package clickhouse

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/readbase"
)

type activityPairingBenchSpec struct {
	name           string
	sessions       int
	messages       int
	terminalEvents int
	rewritePct     int
	usageRows      int
}

type activityPairingBenchFixture struct {
	conn     *sql.DB
	store    *Store
	ids      []string
	versions map[string]uint64
	q        activity.Query
	source   activityUsageSource
	startUS  int64
	endUS    int64
}

func newActivityPairingBenchFixture(b *testing.B, spec activityPairingBenchSpec) *activityPairingBenchFixture {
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
	// Keep separate parts across the rewrite pass so FINAL exercises ReplacingSorted.
	exec("SYSTEM STOP MERGES messages")
	exec("SYSTEM STOP MERGES tool_result_events")

	rangeStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rangeEnd := rangeStart.AddDate(0, 8, 0)
	spanSeconds := int64(rangeEnd.Sub(rangeStart) / time.Second)

	// Seed messages in chunks with uniformly distributed hex session IDs,
	// matching UUID-keyed production mirrors.
	insertMessages := func(total int, version uint64, sessMod int) {
		const chunkSize = 500_000
		for offset := 0; offset < total; offset += chunkSize {
			count := min(chunkSize, total-offset)
			query := fmt.Sprintf(`INSERT INTO messages (
					id, session_id, ordinal, role, content, thinking_text, dialogue_text,
					timestamp, has_thinking, has_tool_use, content_length, is_system,
					model, reasoning_effort, token_usage, context_tokens, output_tokens,
					provider_id, has_context_tokens, has_output_tokens,
					claude_message_id, claude_request_id, source_type, source_subtype,
					prompt_source, source_uuid, source_parent_uuid,
					is_sidechain, is_compact_boundary, push_version
				)
				SELECT
					toInt64(number + 1) AS id,
					lower(hex(sipHash128(toUInt64(sess_num)))) AS session_id,
					toInt64(ord) AS ordinal,
					if(ord %% 2 = 0, 'user', 'assistant') AS role,
					'' AS content,
					'' AS thinking_text,
					CAST(NULL AS Nullable(String)) AS dialogue_text,
					toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
						+ toIntervalSecond(intDiv(sess_num * %d, %d) + ord * 45 + if(ord %% 15 = 0, 1200, 0))
						+ toIntervalMicrosecond(number %% 1000) AS timestamp,
					false AS has_thinking,
					(ord %% 4 = 1) AS has_tool_use,
					toInt64(0) AS content_length,
					(ord %% 29 = 0) AS is_system,
					if(ord %% 2 = 0, '', ['model-a', 'model-b', 'model-c'][sess_num %% 3 + 1]) AS model,
					'' AS reasoning_effort,
					'' AS token_usage,
					toInt64(0) AS context_tokens,
					toInt64(0) AS output_tokens,
					'' AS provider_id,
					false AS has_context_tokens,
					false AS has_output_tokens,
					'' AS claude_message_id,
					'' AS claude_request_id,
					'' AS source_type,
					if(ord %% 19 = 0, 'tool_result', '') AS source_subtype,
					'' AS prompt_source,
					'' AS source_uuid,
					'' AS source_parent_uuid,
					false AS is_sidechain,
					false AS is_compact_boundary,
					toUInt64(%d) AS push_version
				FROM (
					SELECT
						number,
						number %% %d AS sess_num,
						intDiv(number, %d) AS ord
					FROM numbers(%d, %d)
				)`,
				spanSeconds-100_000, spec.sessions,
				version,
				sessMod, sessMod,
				offset, count,
			)
			exec(query)
		}
	}

	insertMessages(spec.messages, 1, spec.sessions)
	rewriteSessions := spec.sessions * spec.rewritePct / 100
	if rewriteSessions > 0 {
		rewriteMessages := spec.messages * spec.rewritePct / 100
		insertMessages(rewriteMessages, 2, rewriteSessions)
	}

	insertEvents := func(total int, version uint64, sessMod int) {
		if total <= 0 || sessMod <= 0 {
			return
		}
		query := fmt.Sprintf(`INSERT INTO tool_result_events (
				session_id, tool_call_message_ordinal, call_index, tool_use_id,
				agent_id, subagent_session_id, source, status, content,
				content_length, timestamp, event_index, push_version
			)
			SELECT
				lower(hex(sipHash128(toUInt64(sess_num)))) AS session_id,
				toInt64(ord * 2 + 1) AS tool_call_message_ordinal,
				toInt64(0) AS call_index,
				concat('tu-', toString(number)) AS tool_use_id,
				'' AS agent_id,
				'' AS subagent_session_id,
				'tool_execution' AS source,
				if(number %% 9 = 0, 'errored', 'completed') AS status,
				'' AS content,
				toInt64(0) AS content_length,
				toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
					+ toIntervalSecond(intDiv(sess_num * %d, %d) + (ord * 2 + 1) * 45 + 5)
					+ toIntervalMicrosecond(number %% 1000) AS timestamp,
				toInt64(0) AS event_index,
				toUInt64(%d) AS push_version
			FROM (
				SELECT
					number,
					number %% %d AS sess_num,
					intDiv(number, %d) AS ord
				FROM numbers(0, %d)
			)`,
			spanSeconds-100_000, spec.sessions,
			version,
			sessMod, sessMod,
			total,
		)
		exec(query)
	}

	insertEvents(spec.terminalEvents, 1, spec.sessions)
	if rewriteSessions > 0 {
		insertEvents(spec.terminalEvents*spec.rewritePct/100, 2, rewriteSessions)
	}

	if spec.usageRows > 0 {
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
				lower(hex(sipHash128(toUInt64(sess_num)))) AS session_id,
				toInt64(number %% 200) AS message_ordinal,
				row_ts AS ts,
				row_ts AS pricing_ts,
				'message' AS source,
				['model-a', 'model-b', 'night-model'][sess_num %% 3 + 1] AS model,
				['anthropic', 'anthropic', 'openai'][sess_num %% 3 + 1] AS provider_id,
				if(number %% 100 < 60, 'claude', 'codex') AS agent,
				if(number %% 100 < 60, concat('msg-', toString(intDiv(number * 85, 100))), '') AS claude_message_id,
				if(number %% 100 < 60, concat('req-', toString(intDiv(number * 85, 100))), '') AS claude_request_id,
				if(number %% 100 >= 60 AND number %% 100 < 70, concat('uuid-', toString(intDiv(number * 90, 100))), '') AS source_uuid,
				'' AS usage_dedup_key,
				toInt64(500 + (number * 131) %% 250000) AS input_tokens_norm,
				toInt64(50 + (number * 37) %% 4000) AS output_tokens_norm,
				toInt64((number * 73) %% 12000) AS cache_create_norm,
				toInt64((number * 19) %% 2000) AS cache_create_1h_norm,
				toInt64((number * 97) %% 80000) AS cache_read_norm,
				toInt64(0) AS reasoning_tokens_norm,
				toInt64(0) AS web_search_requests_norm,
				CAST(NULL AS Nullable(Int64)) AS cost_microdollars,
				'' AS cost_source,
				CAST(NULL AS Nullable(Int64)) AS recorded_cost_microdollars,
				'model-a' AS price_model,
				hex(sipHash128(number)) AS price_key,
				toUInt128(1) AS snapshot_revision,
				row_ts AS ts_key,
				toInt64(1) AS stored_priced,
				toInt64(1000) AS stored_token_cost,
				toInt64(200) AS stored_savings,
				'ctx-billed' AS stored_billed_context_id,
				'ctx-unbilled' AS stored_unbilled_context_id,
				true AS stored_request_scoped,
				toInt64(0) AS stored_band,
				'' AS stored_price_error
			FROM (
				SELECT
					number,
					(number * 2654435761) %% %d AS sess_num,
					toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
						+ toIntervalSecond(intDiv(sess_num * %d, %d) + (number %% 1800))
						+ toIntervalMicrosecond(number %% 1000) AS row_ts
				FROM numbers(0, %d)
			)`,
			spec.sessions,
			spanSeconds-3600, spec.sessions,
			spec.usageRows,
		)
		exec(query)
	}

	// Load candidate session IDs in arbitrary (unsorted) order, matching
	// activityReportSessions on a mirror where sessions come back unordered.
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(
		`SELECT lower(hex(sipHash128(toUInt64(number)))), if(number < %d, toUInt64(2), toUInt64(1)) FROM numbers(0, %d)`,
		rewriteSessions, spec.sessions,
	))
	require.NoError(b, err)
	defer rows.Close()
	ids := make([]string, 0, spec.sessions)
	versions := make(map[string]uint64, spec.sessions)
	for rows.Next() {
		var id string
		var version uint64
		require.NoError(b, rows.Scan(&id, &version))
		ids = append(ids, id)
		versions[id] = version
	}
	require.NoError(b, rows.Err())

	q := activity.Query{
		Loc:           time.UTC,
		RangeStart:    rangeStart,
		RangeEnd:      rangeEnd,
		EffectiveEnd:  rangeEnd,
		GapCapSeconds: 300,
		Bucket:        activity.BucketSpec{Unit: activity.BucketDay, NominalSeconds: 86400},
	}
	lowerBound := rangeStart.Format(time.RFC3339Nano)
	upperBound := rangeEnd.Format(time.RFC3339Nano)
	source := activityUsageSourceFor(preparedUsageState{ready: true}, lowerBound, upperBound)
	startUS, endUS := readbase.ActivityUsageSpan(q)

	return &activityPairingBenchFixture{
		conn:     conn,
		store:    store,
		ids:      ids,
		versions: versions,
		q:        q,
		source:   source,
		startUS:  startUS,
		endUS:    endUS,
	}
}

func (f *activityPairingBenchFixture) reportQueryLog(b *testing.B, comment string, iters int) {
	b.Helper()
	ctx := b.Context()
	_, err := f.conn.ExecContext(ctx, "SYSTEM FLUSH LOGS query_log")
	require.NoError(b, err)

	var queries, durationMS, readRows, readBytes, netSendUS, replacingMS, cpuUS, peakMem uint64
	require.NoError(b, f.conn.QueryRowContext(ctx, `SELECT
			count(),
			sum(query_duration_ms),
			sum(read_rows),
			sum(read_bytes),
			sum(ProfileEvents['NetworkSendElapsedMicroseconds']),
			sum(ProfileEvents['ReplacingSortedMilliseconds']),
			sum(ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds']),
			max(memory_usage)
		FROM system.query_log
		WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND log_comment = ?`, comment).Scan(
		&queries, &durationMS, &readRows, &readBytes, &netSendUS, &replacingMS, &cpuUS, &peakMem))

	n := float64(iters)
	b.ReportMetric(float64(queries)/n, "queries/op")
	b.ReportMetric(float64(durationMS)/n, "server-ms/op")
	b.ReportMetric(float64(cpuUS)/1000.0/n, "cpu-ms/op")
	b.ReportMetric(float64(netSendUS)/1000.0/n, "net-send-ms/op")
	b.ReportMetric(float64(replacingMS)/n, "replacing-ms/op")
	b.ReportMetric(float64(readRows)/n, "read-rows/op")
	b.ReportMetric(float64(readBytes)/(1024*1024)/n, "read-MiB/op")
	b.ReportMetric(float64(peakMem)/(1024*1024), "peak-mem-MiB")

	rows, err := f.conn.QueryContext(ctx, `SELECT
			query_duration_ms,
			read_rows,
			ProfileEvents['NetworkSendElapsedMicroseconds'],
			ProfileEvents['ReplacingSortedMilliseconds'],
			left(replaceAll(query, '\n', ' '), 110)
		FROM system.query_log
		WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND log_comment = ?
		ORDER BY event_time_microseconds ASC
		LIMIT 10`, comment)
	require.NoError(b, err)
	defer rows.Close()
	for rows.Next() {
		var dMS, rRows, nsUS, repMS uint64
		var snippet string
		require.NoError(b, rows.Scan(&dMS, &rRows, &nsUS, &repMS, &snippet))
		b.Logf("query: dur=%dms read_rows=%d net_send=%.1fms replacing=%dms sql=%s",
			dMS, rRows, float64(nsUS)/1000.0, repMS, strings.TrimSpace(snippet))
	}
	require.NoError(b, rows.Err())
}

// BenchmarkActivityPairingScan measures cold ClickHouse Activity pairing
// (messages + terminal events read, per-session derivation, and clipping/sort)
// both standalone and overlapped with Activity usage aggregation, matching the
// "Activity scan" phase of a cold multi-month report.
func BenchmarkActivityPairingScan(b *testing.B) {
	spec := activityPairingBenchSpec{
		name:           "32k_sessions_2m_msgs",
		sessions:       32_000,
		messages:       2_000_000,
		terminalEvents: 200_000,
		rewritePct:     30,
		usageRows:      800_000,
	}
	f := newActivityPairingBenchFixture(b, spec)
	pricing := sqlUsageTestResolver(b)

	// Warm page cache once outside measurement.
	warmDerived, err := f.store.activityReportDerived(b.Context(), f.ids, f.versions, f.q.GapCapSeconds)
	require.NoError(b, err)
	warmRuns := clipActivityRuns(warmDerived, f.ids, f.q)
	require.NotEmpty(b, warmRuns)
	b.Logf("seeded sessions=%d derived=%d runs=%d", len(f.ids), len(warmDerived), len(warmRuns))

	b.Run("cold_pairing_and_clip", func(b *testing.B) {
		comment := fmt.Sprintf("bench-activity-pairing-cold-%d", time.Now().UnixNano())
		var wall time.Duration
		iters := 0
		for b.Loop() {
			b.StopTimer()
			f.store.activitySessions = activitySessionMemo{}
			iterCtx := chdriver.Context(b.Context(), chdriver.WithSettings(chdriver.Settings{"log_comment": comment}))
			b.StartTimer()

			start := time.Now()
			derived, err := f.store.activityReportDerived(iterCtx, f.ids, f.versions, f.q.GapCapSeconds)
			require.NoError(b, err)
			runs := clipActivityRuns(derived, f.ids, f.q)
			wall += time.Since(start)
			require.Len(b, runs, len(warmRuns))
			iters++
		}
		b.StopTimer()
		b.ReportMetric(float64(wall.Milliseconds())/float64(iters), "wall-ms/op")
		f.reportQueryLog(b, comment, iters)
	})

	b.Run("cold_pairing_with_usage", func(b *testing.B) {
		comment := fmt.Sprintf("bench-activity-pairing-usage-%d", time.Now().UnixNano())
		var wall, pairWall, usageWall time.Duration
		iters := 0
		for b.Loop() {
			b.StopTimer()
			f.store.activitySessions = activitySessionMemo{}
			table, err := ext.NewTable("activity_candidate_ids", ext.Column("id", "String"))
			require.NoError(b, err)
			for _, id := range f.ids {
				require.NoError(b, table.Append(id))
			}
			baseCtx := chdriver.Context(b.Context(), chdriver.WithSettings(chdriver.Settings{"log_comment": comment}))
			cand := chSessionSet{body: "SELECT id FROM activity_candidate_ids"}
			b.StartTimer()

			start := time.Now()
			g, gctx := errgroup.WithContext(baseCtx)
			var runs []activity.Run
			var sums *readbase.ActivityUsageSums
			var pDur, uDur time.Duration
			g.Go(func() error {
				t0 := time.Now()
				derived, err := f.store.activityReportDerived(gctx, f.ids, f.versions, f.q.GapCapSeconds)
				if err != nil {
					return err
				}
				runs = clipActivityRuns(derived, f.ids, f.q)
				pDur = time.Since(t0)
				return nil
			})
			g.Go(func() error {
				t0 := time.Now()
				var err error
				uCtx := chdriver.Context(gctx, chdriver.WithExternalTable(table))
				sums, err = f.store.readActivityUsageSums(uCtx, f.source, cand, f.q, pricing, f.startUS, f.endUS)
				uDur = time.Since(t0)
				return err
			})
			require.NoError(b, g.Wait())
			wall += time.Since(start)
			pairWall += pDur
			usageWall += uDur
			require.Len(b, runs, len(warmRuns))
			require.NotEmpty(b, sums.Groups)
			iters++
		}
		b.StopTimer()
		b.ReportMetric(float64(wall.Milliseconds())/float64(iters), "wall-ms/op")
		b.ReportMetric(float64(pairWall.Milliseconds())/float64(iters), "pair-ms/op")
		b.ReportMetric(float64(usageWall.Milliseconds())/float64(iters), "usage-ms/op")
		f.reportQueryLog(b, comment, iters)
	})

	b.Run("cold_pairing_by_slices", func(b *testing.B) {
		prev := f.store.activityPairingMaxSlices
		b.Cleanup(func() { f.store.activityPairingMaxSlices = prev })
		for _, slices := range []int{1, 2, 4, 8} {
			b.Run(fmt.Sprintf("slices=%d", slices), func(b *testing.B) {
				f.store.activityPairingMaxSlices = slices
				comment := fmt.Sprintf("bench-activity-pairing-s%d-%d", slices, time.Now().UnixNano())
				var wall time.Duration
				iters := 0
				for b.Loop() {
					b.StopTimer()
					f.store.activitySessions = activitySessionMemo{}
					iterCtx := chdriver.Context(b.Context(), chdriver.WithSettings(chdriver.Settings{"log_comment": comment}))
					b.StartTimer()

					start := time.Now()
					derived, err := f.store.activityReportDerived(iterCtx, f.ids, f.versions, f.q.GapCapSeconds)
					require.NoError(b, err)
					runs := clipActivityRuns(derived, f.ids, f.q)
					wall += time.Since(start)
					require.Len(b, runs, len(warmRuns))
					iters++
				}
				b.StopTimer()
				b.ReportMetric(float64(wall.Milliseconds())/float64(iters), "wall-ms/op")
				f.reportQueryLog(b, comment, iters)
			})
		}
	})

	b.Run("warm_clip_and_sort", func(b *testing.B) {
		for b.Loop() {
			runs := clipActivityRuns(warmDerived, f.ids, f.q)
			require.Len(b, runs, len(warmRuns))
		}
	})
}

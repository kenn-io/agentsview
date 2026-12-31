//go:build chtest

package clickhouse

import (
	"database/sql"
	"fmt"
	"math/big"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

const (
	usageRollupBenchRows          = 2_400_000
	usageRollupBenchSessions      = 180_000
	usageRollupBenchSpanSec       = 243*86400 - 3600 // 2026-01-01..2026-09-01 minus 1h padding
	usageRollupBenchPricingDigest = "bench-pricing-digest-v1"
)

func seedUsageRollupBench(b *testing.B) (*sql.DB, *Store, string) {
	b.Helper()
	ctx := b.Context()
	dsn, database := chtest.FreshDatabase(b)
	conn := chtest.Open(b, dsn, database)
	require.NoError(b, EnsureSchemaOn(ctx, conn))
	store := newTestStore(b, conn, Target{URL: dsn, Database: database})
	exec := func(q string) {
		b.Helper()
		_, err := conn.ExecContext(ctx, q)
		require.NoError(b, err, q)
	}
	exec("SYSTEM STOP VIEW prepare_usage")

	// Seed 180k sessions across 6 active parts with 20% overlapping versions so FINAL merges across parts.
	insertSessions := func(offset, count int, pushVer uint64, durSec int) {
		exec(fmt.Sprintf(`INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, created_at, push_version)
			SELECT concat('s', toString(number)), concat('proj-', toString(number %% 24)),
				['host-a', 'host-b', 'host-c'][number %% 3 + 1], ['claude', 'claude', 'codex', 'gemini'][number %% 4 + 1],
				s_ts, s_ts + toIntervalSecond(%d), s_ts, toUInt64(%d)
			FROM (SELECT number, toDateTime64('2026-01-01 00:00:00', 6, 'UTC') + toIntervalSecond(intDiv(number * %d, %d)) AS s_ts FROM numbers(%d, %d))`,
			durSec, pushVer, usageRollupBenchSpanSec, usageRollupBenchSessions, offset, count))
	}
	for partIdx := range 6 {
		insertSessions(partIdx*30_000, 30_000, uint64(partIdx+1), 600)
		if partIdx > 0 {
			insertSessions((partIdx-1)*30_000, 6_000, uint64(partIdx+11), 660)
		}
	}

	// Seed 2.4M prepared_usage rows across 4 parts to populate identity, aggregate, and exception rows.
	for offset := 0; offset < usageRollupBenchRows; offset += 600_000 {
		exec(fmt.Sprintf(`INSERT INTO prepared_usage (
				session_id, message_ordinal, ts, pricing_ts, source, model, provider_id, agent,
				claude_message_id, claude_request_id, source_uuid,
				input_tokens_norm, output_tokens_norm, cache_create_norm, cache_create_1h_norm,
				cache_read_norm, reasoning_tokens_norm, web_search_requests_norm,
				price_model, price_key, snapshot_revision, ts_key, snapshot_count, snapshot_hash, pricing_digest, price_count,
				stored_priced, stored_token_cost, stored_savings, stored_billed_context_id, stored_unbilled_context_id, stored_request_scoped)
			SELECT concat('s', toString(sess_num)), toInt64(row_in_sess), row_ts, row_ts, 'message', mdl,
				['anthropic', 'anthropic', 'openai', 'google'][sess_num %% 4 + 1], ['claude', 'claude', 'codex', 'gemini'][sess_num %% 4 + 1],
				multiIf(is_claude AND is_cross, concat('xmsg-', toString(sess_num)), is_claude AND is_dup, concat('msg-', toString(sess_num), '-', toString(row_in_sess - 1)), is_claude, concat('msg-', toString(sess_num), '-', toString(row_in_sess)), ''),
				multiIf(is_claude AND is_cross, concat('xreq-', toString(sess_num)), is_claude AND is_dup, concat('req-', toString(sess_num), '-', toString(row_in_sess - 1)), is_claude, concat('req-', toString(sess_num), '-', toString(row_in_sess)), ''),
				if(is_src_uuid, concat('uuid-', toString(sess_num), '-', toString(row_in_sess)), ''),
				toInt64(500 + (number * 131) %% 150000), toInt64(50 + (number * 37) %% 3000), toInt64((number * 73) %% 10000),
				toInt64((number * 19) %% 1500), toInt64((number * 97) %% 60000), toInt64(if(number %% 7 = 0, (number * 13) %% 500, 0)), toInt64(if(number %% 29 = 0, 1, 0)),
				mdl, hex(sipHash128(number)), toUInt128(1), row_ts, toUInt64(%d), toUInt64(123456789), %s, toUInt64(100000),
				toInt64(1), toInt64(1000 + (number %% 5000)), toInt64(200 + (number %% 1000)), 'ctx-billed-synthetic-id', 'ctx-unbilled-synthetic-id', true
			FROM (SELECT number, intDiv(number * %d, %d) AS sess_num, number - intDiv(sess_num * %d, %d) AS row_in_sess,
				['model-a', 'model-a', 'model-b', 'model-c'][if(row_in_sess = 12, (sess_num + 1) %% 4, sess_num %% 4) + 1] AS mdl,
				(sess_num %% 4 < 2) AS is_claude, (sess_num %% 4 = 2 AND row_in_sess < 6) AS is_src_uuid,
				(sess_num %% 30 = 0 AND row_in_sess IN (0, 1)) AS is_cross, (NOT is_cross AND row_in_sess IN (2, 7)) AS is_dup,
				toDateTime64('2026-01-01 00:00:00', 6, 'UTC') + toIntervalSecond(intDiv(sess_num * %d, %d) + if(is_cross AND row_in_sess = 1, 1000, row_in_sess * 30)) + toIntervalMicrosecond(number %% 1000) AS row_ts
				FROM numbers(%d, %d))`,
			usageRollupBenchSessions, chSQLString(usageRollupBenchPricingDigest),
			usageRollupBenchSessions, usageRollupBenchRows, usageRollupBenchRows, usageRollupBenchSessions,
			usageRollupBenchSpanSec, usageRollupBenchSessions, offset, min(600_000, usageRollupBenchRows-offset)))
	}

	require.NoError(b, refreshUsageRollup(ctx, conn, false))
	stamp, err := readPreparedUsageStamp(ctx, conn)
	require.NoError(b, err)
	require.NotEmpty(b, stamp)
	return conn, store, stamp
}

func benchUsageRollupState(stamp string, withDelta, includeDirty bool) preparedUsageState {
	state := preparedUsageState{ready: true, stamp: stamp, pricingDigest: usageRollupBenchPricingDigest}
	if !withDelta {
		return state
	}
	const deltaSessions, deltaRows = 200, 500
	state.changed = make([]string, deltaSessions)
	state.deltaRows = make([][]any, 0, deltaSessions*deltaRows)
	rangeStart, deltaBaseTS := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	for i := range deltaSessions {
		sid := fmt.Sprintf("s%d", usageRollupBenchSessions-deltaSessions-10+i)
		state.changed[i] = sid
		for j := range deltaRows {
			ord, ts := int64(j), deltaBaseTS.Add(time.Duration(i*30+j)*time.Second)
			msgID, reqID := fmt.Sprintf("delta-msg-%d-%d", i, j), fmt.Sprintf("delta-req-%d-%d", i, j)
			if includeDirty && j == 0 && i < 20 {
				target := usageRollupBenchSessions - 10_000 + i*4 + 1 // sess_num % 4 == 1 hits summed Claude sessions
				msgID, reqID = fmt.Sprintf("msg-%d-3", target), fmt.Sprintf("req-%d-3", target)
				ts = rangeStart.Add(time.Duration(int64(target)*usageRollupBenchSpanSec/usageRollupBenchSessions+91) * time.Second)
			}
			state.deltaRows = append(state.deltaRows, []any{
				sid, &ord, &ts, &ts, "message", "model-a", "anthropic", "claude", msgID, reqID, "", "",
				int64(1200), int64(300), int64(100), int64(0), int64(500), int64(0), int64(0),
				(*int64)(nil), "", (*int64)(nil), "model-a", fmt.Sprintf("delta-pk-%d-%d", i, j), big.NewInt(2), ts,
				int64(1), int64(1200), int64(250), "ctx-billed-synthetic-id", "ctx-unbilled-synthetic-id", true, int64(0), "",
			})
		}
	}
	return state
}

// BenchmarkUsageRollupDailyQuery benchmarks 30-day daily usage rollup reads on
// a 2.4M-row synthetic prepared_usage mirror with 180k multi-part sessions.
func BenchmarkUsageRollupDailyQuery(b *testing.B) {
	conn, store, stamp := seedUsageRollupBench(b)
	filter := usagedb.UsageFilter{From: "2026-08-03", To: "2026-09-01", Timezone: "America/New_York", Breakdowns: true}
	for _, tc := range []struct {
		name                    string
		withDelta, includeDirty bool
	}{
		{"30d_delta_100k", true, false},
		{"30d_delta_100k_dirty", true, true},
		{"30d_no_delta", false, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			state := benchUsageRollupState(stamp, tc.withDelta, tc.includeDirty)
			runOnce := func(comment string) int {
				ctx := chdriver.Context(b.Context(), chdriver.WithSettings(chdriver.Settings{"log_comment": comment}))
				groups := 0
				served, err := store.visitRollupDailyUsageGroups(ctx, state, filter, usageRollupBenchPricingDigest, nil, false,
					func(chDailyUsageGroupRow) error { groups++; return nil })
				require.NoError(b, err)
				require.True(b, served)
				return groups
			}
			warmGroups := runOnce("")
			require.Positive(b, warmGroups)
			comment := fmt.Sprintf("bench-usage-rollup-%s-%d", tc.name, time.Now().UnixNano())
			for b.Loop() {
				require.Equal(b, warmGroups, runOnce(comment))
			}
			_, err := conn.ExecContext(b.Context(), "SYSTEM FLUSH LOGS query_log")
			require.NoError(b, err)
			var q, dur, rr, mem, cpu, sets, mDur, mOpt, mAna, mRows, mBytes uint64
			require.NoError(b, conn.QueryRowContext(b.Context(), `SELECT count(), sum(query_duration_ms), sum(read_rows), max(memory_usage),
					sum(ProfileEvents['UserTimeMicroseconds'] + ProfileEvents['SystemTimeMicroseconds']), sum(ProfileEvents['SetsBuiltFromSubquery']),
					sumIf(query_duration_ms, is_main), sumIf(ProfileEvents['QueryPlanOptimizeMicroseconds'], is_main),
					sumIf(ProfileEvents['QueryAnalysisMicroseconds'], is_main), sumIf(read_rows, is_main), sumIf(read_bytes, is_main)
				FROM (SELECT *, startsWith(trimLeft(query, ' \n\t\r'), 'WITH usage_raw AS') AS is_main
					FROM system.query_log WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND log_comment = ?)`,
				comment).Scan(&q, &dur, &rr, &mem, &cpu, &sets, &mDur, &mOpt, &mAna, &mRows, &mBytes))
			n := float64(b.N)
			for _, m := range []struct {
				v float64
				u string
			}{
				{float64(b.Elapsed().Milliseconds()) / n, "wall-ms/op"},
				{float64(q) / n, "queries/op"},
				{float64(dur) / n, "total-server-ms/op"},
				{float64(mDur) / n, "server-ms/op"},
				{float64(mOpt) / 1e3 / n, "opt-ms/op"},
				{float64(mAna) / 1e3 / n, "analysis-ms/op"},
				{float64(cpu) / 1e3 / n, "cpu-ms/op"},
				{float64(rr) / n, "total-read-rows/op"},
				{float64(mRows) / n, "read-rows/op"},
				{float64(mBytes) / (1 << 20) / n, "read-MiB/op"},
				{float64(mem) / (1 << 20), "peak-mem-MiB"},
				{float64(sets) / n, "sets/op"},
			} {
				b.ReportMetric(m.v, m.u)
			}
		})
	}
}

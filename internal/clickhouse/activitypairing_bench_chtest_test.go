//go:build chtest

package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

func seedActivityPairingBench(b *testing.B) (*activityUsageBenchFixture, map[string]uint64) {
	b.Helper()
	const (
		sessions       = 32_000
		messages       = 2_000_000
		terminalEvents = 200_000
		rewritePct     = 30
	)
	f := newActivityUsageBenchFixture(b, activityUsageBenchSpec{
		name:         "pairing_32k",
		rows:         800_000,
		sessions:     sessions,
		candidatePct: 100,
	})
	f.q.GapCapSeconds = 300
	ctx := b.Context()
	exec := func(query string) {
		b.Helper()
		_, err := f.conn.ExecContext(ctx, query)
		require.NoError(b, err, query)
	}
	// Keep separate parts across the rewrite pass so FINAL exercises ReplacingSorted.
	exec("SYSTEM STOP MERGES messages")
	exec("SYSTEM STOP MERGES tool_result_events")

	spanSeconds := int64(f.q.RangeEnd.Sub(f.q.RangeStart) / time.Second)
	rewriteSessions := sessions * rewritePct / 100

	for _, pass := range []struct {
		version          uint64
		sessMod, msgs, e int
	}{
		{1, sessions, messages, terminalEvents},
		{2, rewriteSessions, messages * rewritePct / 100, terminalEvents * rewritePct / 100},
	} {
		exec(fmt.Sprintf(`INSERT INTO messages (
				id, session_id, ordinal, role, timestamp, has_tool_use, is_system, model, source_subtype, push_version
			)
			SELECT
				toInt64(number + 1), concat('s', toString(sess_num)), toInt64(ord),
				if(ord %% 2 = 0, 'user', 'assistant'),
				toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
					+ toIntervalSecond(intDiv(sess_num * %d, %d) + ord * 45 + if(ord %% 15 = 0, 1200, 0))
					+ toIntervalMicrosecond(number %% 1000),
				(ord %% 4 = 1), (ord %% 29 = 0),
				if(ord %% 2 = 0, '', ['model-a', 'model-b', 'model-c'][sess_num %% 3 + 1]),
				if(ord %% 19 = 0, 'tool_result', ''), toUInt64(%d)
			FROM (SELECT number, number %% %d AS sess_num, intDiv(number, %d) AS ord FROM numbers(0, %d))`,
			spanSeconds-100_000, sessions, pass.version, pass.sessMod, pass.sessMod, pass.msgs))
		exec(fmt.Sprintf(`INSERT INTO tool_result_events (
				session_id, tool_call_message_ordinal, tool_use_id, source, status, timestamp, push_version
			)
			SELECT
				concat('s', toString(sess_num)), toInt64(ord * 2 + 1), concat('tu-', toString(number)),
				'tool_execution', if(number %% 9 = 0, 'errored', 'completed'),
				toDateTime64('2026-01-01 00:00:00', 6, 'UTC')
					+ toIntervalSecond(intDiv(sess_num * %d, %d) + (ord * 2 + 1) * 45 + 5)
					+ toIntervalMicrosecond(number %% 1000),
				toUInt64(%d)
			FROM (SELECT number, number %% %d AS sess_num, intDiv(number, %d) AS ord FROM numbers(0, %d))`,
			spanSeconds-100_000, sessions, pass.version, pass.sessMod, pass.sessMod, pass.e))
	}

	versions := make(map[string]uint64, len(f.candidateIDs))
	for i, id := range f.candidateIDs {
		versions[id] = 1
		if i < rewriteSessions {
			versions[id] = 2
		}
	}
	return f, versions
}

// BenchmarkActivityPairingScan measures cold ClickHouse Activity pairing
// (messages + terminal events read, per-session derivation, and clipping/sort)
// both standalone and overlapped with Activity usage aggregation, matching the
// "Activity scan" phase of a cold multi-month report.
func BenchmarkActivityPairingScan(b *testing.B) {
	f, versions := seedActivityPairingBench(b)
	pricing := sqlUsageTestResolver(b)

	// Warm page cache once outside measurement.
	warmDerived, err := f.store.activityReportDerived(b.Context(), f.candidateIDs, versions, f.q.GapCapSeconds)
	require.NoError(b, err)
	warmRuns := clipActivityRuns(warmDerived, f.candidateIDs, f.q)
	require.NotEmpty(b, warmRuns)

	runCold := func(b *testing.B, tag string, fn func(context.Context, string) error) {
		b.Helper()
		comment := fmt.Sprintf("bench-activity-pairing-%s-%d", tag, time.Now().UnixNano())
		var wall time.Duration
		iters := 0
		for b.Loop() {
			b.StopTimer()
			f.store.activitySessions = activitySessionMemo{maxBytes: f.store.activitySessions.maxBytes}
			iterCtx := chdriver.Context(b.Context(), chdriver.WithSettings(chdriver.Settings{"log_comment": comment}))
			b.StartTimer()
			start := time.Now()
			require.NoError(b, fn(iterCtx, comment))
			wall += time.Since(start)
			iters++
		}
		b.StopTimer()
		b.ReportMetric(float64(wall.Milliseconds())/float64(iters), "wall-ms/op")
		f.reportQueryLog(b, comment, iters)
	}
	pairAndClip := func(ctx context.Context, _ string) error {
		derived, err := f.store.activityReportDerived(ctx, f.candidateIDs, versions, f.q.GapCapSeconds)
		if err != nil {
			return err
		}
		if got := len(clipActivityRuns(derived, f.candidateIDs, f.q)); got != len(warmRuns) {
			return fmt.Errorf("clipped %d runs, want %d", got, len(warmRuns))
		}
		return nil
	}

	b.Run("cold_pairing_and_clip", func(b *testing.B) {
		runCold(b, "cold", pairAndClip)
	})

	b.Run("cold_pairing_with_usage", func(b *testing.B) {
		var pairWall, usageWall time.Duration
		iters := 0
		runCold(b, "usage", func(ctx context.Context, comment string) error {
			g, gctx := errgroup.WithContext(ctx)
			g.Go(func() error {
				t0 := time.Now()
				err := pairAndClip(gctx, comment)
				pairWall += time.Since(t0)
				return err
			})
			g.Go(func() error {
				t0 := time.Now()
				uCtx, cand, err := f.candidateContext(gctx, comment, nil)
				if err != nil {
					return err
				}
				sums, err := f.store.readActivityUsageSums(uCtx, f.source, cand, f.q, pricing, f.startUS, f.endUS)
				usageWall += time.Since(t0)
				if err == nil && len(sums.Groups) == 0 {
					return errors.New("empty usage groups")
				}
				return err
			})
			if err := g.Wait(); err != nil {
				return err
			}
			iters++
			return nil
		})
		b.ReportMetric(float64(pairWall.Milliseconds())/float64(iters), "pair-ms/op")
		b.ReportMetric(float64(usageWall.Milliseconds())/float64(iters), "usage-ms/op")
	})

	b.Run("cold_pairing_by_slices", func(b *testing.B) {
		prev := f.store.tuning.ActivityPairingMaxSlices
		b.Cleanup(func() { f.store.tuning.ActivityPairingMaxSlices = prev })
		for _, n := range []int{1, 2, 4, 8} {
			b.Run(fmt.Sprintf("slices=%d", n), func(b *testing.B) {
				f.store.tuning.ActivityPairingMaxSlices = &n
				runCold(b, fmt.Sprintf("s%d", n), pairAndClip)
			})
		}
	})

	b.Run("warm_clip_and_sort", func(b *testing.B) {
		for b.Loop() {
			require.Len(b, clipActivityRuns(warmDerived, f.candidateIDs, f.q), len(warmRuns))
		}
	})
}

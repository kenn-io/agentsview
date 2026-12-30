//go:build fts5

package analyticsdb

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func seedHourlyVsActivityBenchDB(b *testing.B, sessions int) *Analytics {
	b.Helper()
	d := testDB(b)
	require.NoError(b, d.UpsertModelPricing(coretest.BenchUsagePricing[:1]))

	agents := []string{"claude", "codex", "antigravity"}
	for start := 0; start < sessions; start += 128 {
		var writes []db.SessionBatchWrite
		for i := start; i < min(start+128, sessions); i++ {
			base := time.Date(2026, 8, 10, (i/30)%24, (i%10)*4, 0, 0, time.UTC).AddDate(0, 0, -(i % 30))
			id, started, ended := fmt.Sprintf("bench-hr-%05d", i), base.Format(time.RFC3339), base.Add(15*time.Minute).Format(time.RFC3339)
			msgs := make([]db.Message, 0, 20)
			for j := range 20 {
				ts := base.Add(time.Duration(j) * 45 * time.Second).Format(time.RFC3339)
				if j%2 == 0 {
					msgs = append(msgs, db.Message{SessionID: id, Ordinal: j, Role: "user", Content: "prompt text for benchmark turn", ContentLength: 30, Timestamp: ts})
					continue
				}
				msgs = append(msgs, db.Message{
					SessionID: id, Ordinal: j, Role: "assistant", Content: "assistant response text", ContentLength: 23,
					Timestamp: ts, Model: "bench-sonnet",
					TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":5000}`),
					ToolCalls:  []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "read", ToolUseID: fmt.Sprintf("%s-tool-%d", id, j)}},
				})
			}
			writes = append(writes, db.SessionBatchWrite{
				Session: db.Session{
					ID: id, Project: fmt.Sprintf("project-%d", i%6), Machine: "machine-0", Agent: agents[i%len(agents)],
					StartedAt: &started, EndedAt: &ended, MessageCount: len(msgs), UserMessageCount: 10,
				},
				Messages: msgs,
			})
		}
		_, err := d.WriteSessionBatchAtomic(b.Context(), writes)
		require.NoError(b, err)
	}
	_, err := d.GetDailyUsage(b.Context(), usagedb.UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", SkipSessionCounts: true})
	require.NoError(b, err)
	coretest.BackfillUsageCache(b, d)
	return d
}

// BenchmarkUsageHourlyVsActivityReport compares GET /api/v1/usage/hourly
// against the prior activity/report hourly timeline path on the same archive.
func BenchmarkUsageHourlyVsActivityReport(b *testing.B) {
	d := seedHourlyVsActivityBenchDB(b, coretest.BenchSessionCount(b, 3000))
	agents := []string{"claude", "codex", "antigravity"}
	now := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)

	for _, w := range []struct{ name, from, to, actFrom, actTo string }{
		{"1-day", "2026-08-10", "2026-08-10", "2026-08-10T00:00:00Z", "2026-08-11T00:00:00Z"},
		{"7-days", "2026-08-04", "2026-08-10", "2026-08-04T00:00:00Z", "2026-08-11T00:00:00Z"},
	} {
		q, err := activity.ResolveQuery(activity.QueryInput{
			Preset: "custom", From: w.actFrom, To: w.actTo, Timezone: "UTC", BucketOverride: "1h",
		}, now)
		require.NoError(b, err)
		hourlyFilter := usagedb.UsageFilter{From: w.from, To: w.to, Timezone: "UTC", Breakdowns: true}
		wantHourly, err := d.GetHourlyUsageUncached(b.Context(), hourlyFilter)
		require.NoError(b, err)
		require.Positive(b, wantHourly.Totals.OutputTokens)
		allActivity, err := d.GetActivityReport(b.Context(), db.AnalyticsFilter{Timezone: "UTC"}, q)
		require.NoError(b, err)
		require.Equal(b, wantHourly.Totals.OutputTokens, allActivity.Totals.OutputTokens)

		b.Run(w.name+"/activity-report-single", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				clearKeptActivity(d)
				b.StartTimer()
				rep, err := d.GetActivityReport(b.Context(), db.AnalyticsFilter{Timezone: "UTC"}, q)
				b.StopTimer()
				require.NoError(b, err)
				require.Equal(b, wantHourly.Totals.OutputTokens, rep.Totals.OutputTokens)
				b.StartTimer()
			}
		})
		b.Run(w.name+"/activity-report-3-agents", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				clearKeptActivity(d)
				b.StartTimer()
				totalOut := 0
				for _, ag := range agents {
					rep, err := d.GetActivityReport(b.Context(), db.AnalyticsFilter{Timezone: "UTC", Agent: ag}, q)
					require.NoError(b, err)
					totalOut += rep.Totals.OutputTokens
				}
				b.StopTimer()
				require.Equal(b, wantHourly.Totals.OutputTokens, totalOut)
				b.StartTimer()
			}
		})
		b.Run(w.name+"/usage-hourly", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res, err := d.GetHourlyUsageUncached(b.Context(), hourlyFilter)
				b.StopTimer()
				require.NoError(b, err)
				require.Equal(b, wantHourly.Totals.OutputTokens, res.Totals.OutputTokens)
				b.StartTimer()
			}
		})
	}
}

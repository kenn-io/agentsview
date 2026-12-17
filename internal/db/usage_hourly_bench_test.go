//go:build fts5

package db

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/money"
)

func benchSessionCount(b *testing.B, defaultCount int) int {
	b.Helper()
	if raw := os.Getenv("AGENTSVIEW_BENCH_SESSIONS"); raw != "" {
		n, err := strconv.Atoi(raw)
		require.NoError(b, err)
		require.Positive(b, n)
		return n
	}
	return defaultCount
}

func warmUsageCacheForBench(b *testing.B, d *DB, from, to string) {
	b.Helper()
	_, err := d.GetDailyUsage(b.Context(), UsageFilter{From: from, To: to, Timezone: "UTC", SkipSessionCounts: true})
	require.NoError(b, err)
	require.NoError(b, d.StartUsageCacheBackfill(b.Context()))
	require.NoError(b, d.WaitUsageCacheBackfill(b.Context()))
	d.StopUsageCacheBackfill()
}

var benchUsagePricing = []ModelPricing{
	{
		ModelPattern: "bench-sonnet", InputPerMTok: money.Money{Microdollars: 3_000_000},
		OutputPerMTok:    money.Money{Microdollars: 15_000_000},
		CacheReadPerMTok: money.Money{Microdollars: 300_000}, CacheCreationPerMTok: money.Money{Microdollars: 3_750_000},
	},
	{
		ModelPattern: "bench-opus", InputPerMTok: money.Money{Microdollars: 15_000_000},
		OutputPerMTok:    money.Money{Microdollars: 75_000_000},
		CacheReadPerMTok: money.Money{Microdollars: 1_500_000}, CacheCreationPerMTok: money.Money{Microdollars: 18_750_000},
	},
}

func seedUncachedDailyBenchDB(b *testing.B, sessions int) *DB {
	b.Helper()
	d := testDB(b)
	require.NoError(b, d.UpsertModelPricing(benchUsagePricing))

	agents := []string{"claude", "codex", "antigravity"}
	models := []string{"bench-sonnet", "bench-opus"}
	for start := 0; start < sessions; start += 256 {
		var writes []SessionBatchWrite
		for i := start; i < min(start+256, sessions); i++ {
			day := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC).AddDate(0, 0, -(i % 120))
			id, agent, model, started := fmt.Sprintf("bench-daily-%05d", i), agents[i%len(agents)], models[i%len(models)], day.Format(time.RFC3339)
			w := SessionBatchWrite{Session: Session{
				ID: id, Project: fmt.Sprintf("project-%d", i%8), Machine: fmt.Sprintf("machine-%d", i%2),
				Agent: agent, GitBranch: fmt.Sprintf("branch-%d", i%3), StartedAt: &started, UserMessageCount: 2,
			}}
			// Spread 3 messages across 3 local dates; duplicate every 20th Claude
			// snapshot to exercise exception pricing memoization alongside rollups.
			for j := range 3 {
				msg := Message{
					SessionID: id, Ordinal: j, Role: "assistant", Model: model,
					Timestamp:  day.AddDate(0, 0, -j).Add(time.Duration(j) * time.Minute).Format(time.RFC3339),
					TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":4000}`),
				}
				if agent == "claude" && i%20 == 0 && j == 0 {
					msg.ClaudeMessageID, msg.ClaudeRequestID = fmt.Sprintf("shared-msg-%d", i/40), "req-shared"
				}
				w.Messages = append(w.Messages, msg)
			}
			writes = append(writes, w)
		}
		_, err := d.WriteSessionBatchAtomic(b.Context(), writes)
		require.NoError(b, err)
	}
	warmUsageCacheForBench(b, d, "2026-08-04", "2026-08-10")
	return d
}

// BenchmarkUsageDayTotalsUncached measures uncached warm-SQLite daily usage
// reads (matching range switches that miss the in-memory response cache).
func BenchmarkUsageDayTotalsUncached(b *testing.B) {
	d := seedUncachedDailyBenchDB(b, benchSessionCount(b, 15000))
	for _, w := range []struct{ name, from, to string }{
		{"7-days", "2026-08-04", "2026-08-10"},
		{"30-days", "2026-07-12", "2026-08-10"},
		{"90-days", "2026-05-13", "2026-08-10"},
		{"all-history", "", ""},
	} {
		b.Run(w.name, func(b *testing.B) {
			filter := UsageFilter{From: w.from, To: w.to, Timezone: "UTC", Breakdowns: true, SkipSessionCounts: true}
			got, err := d.getDailyUsageUncached(b.Context(), filter)
			require.NoError(b, err)
			require.Positive(b, got.Totals.InputTokens)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res, err := d.getDailyUsageUncached(b.Context(), filter)
				b.StopTimer()
				require.NoError(b, err)
				require.Equal(b, got.Totals.TotalCost, res.Totals.TotalCost)
				b.StartTimer()
			}
		})
	}
}

func seedHourlyVsActivityBenchDB(b *testing.B, sessions int) *DB {
	b.Helper()
	d := testDB(b)
	require.NoError(b, d.UpsertModelPricing(benchUsagePricing[:1]))

	agents := []string{"claude", "codex", "antigravity"}
	for start := 0; start < sessions; start += 128 {
		var writes []SessionBatchWrite
		for i := start; i < min(start+128, sessions); i++ {
			base := time.Date(2026, 8, 10, (i/30)%24, (i%10)*4, 0, 0, time.UTC).AddDate(0, 0, -(i % 30))
			id, started, ended := fmt.Sprintf("bench-hr-%05d", i), base.Format(time.RFC3339), base.Add(15*time.Minute).Format(time.RFC3339)
			msgs := make([]Message, 0, 20)
			for j := range 20 {
				ts := base.Add(time.Duration(j) * 45 * time.Second).Format(time.RFC3339)
				if j%2 == 0 {
					msgs = append(msgs, Message{SessionID: id, Ordinal: j, Role: "user", Content: "prompt text for benchmark turn", ContentLength: 30, Timestamp: ts})
					continue
				}
				msgs = append(msgs, Message{
					SessionID: id, Ordinal: j, Role: "assistant", Content: "assistant response text", ContentLength: 23,
					Timestamp: ts, Model: "bench-sonnet",
					TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":5000}`),
					ToolCalls:  []ToolCall{{SessionID: id, ToolName: "Read", Category: "read", ToolUseID: fmt.Sprintf("%s-tool-%d", id, j)}},
				})
			}
			writes = append(writes, SessionBatchWrite{
				Session: Session{
					ID: id, Project: fmt.Sprintf("project-%d", i%6), Machine: "machine-0", Agent: agents[i%len(agents)],
					StartedAt: &started, EndedAt: &ended, MessageCount: len(msgs), UserMessageCount: 10,
				},
				Messages: msgs,
			})
		}
		_, err := d.WriteSessionBatchAtomic(b.Context(), writes)
		require.NoError(b, err)
	}
	warmUsageCacheForBench(b, d, "2026-08-10", "2026-08-10")
	return d
}

// BenchmarkUsageHourlyVsActivityReport compares GET /api/v1/usage/hourly
// against the prior activity/report hourly timeline path on the same archive.
func BenchmarkUsageHourlyVsActivityReport(b *testing.B) {
	d := seedHourlyVsActivityBenchDB(b, benchSessionCount(b, 3000))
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
		hourlyFilter := UsageFilter{From: w.from, To: w.to, Timezone: "UTC", Breakdowns: true}
		wantHourly, err := d.getHourlyUsageUncached(b.Context(), hourlyFilter)
		require.NoError(b, err)
		require.Positive(b, wantHourly.Totals.OutputTokens)
		allActivity, err := d.GetActivityReport(b.Context(), AnalyticsFilter{Timezone: "UTC"}, q)
		require.NoError(b, err)
		require.Equal(b, wantHourly.Totals.OutputTokens, allActivity.Totals.OutputTokens)

		b.Run(w.name+"/activity-report-single", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				clearKeptActivity(d)
				b.StartTimer()
				rep, err := d.GetActivityReport(b.Context(), AnalyticsFilter{Timezone: "UTC"}, q)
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
					rep, err := d.GetActivityReport(b.Context(), AnalyticsFilter{Timezone: "UTC", Agent: ag}, q)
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
				res, err := d.getHourlyUsageUncached(b.Context(), hourlyFilter)
				b.StopTimer()
				require.NoError(b, err)
				require.Equal(b, wantHourly.Totals.OutputTokens, res.Totals.OutputTokens)
				b.StartTimer()
			}
		})
	}
}

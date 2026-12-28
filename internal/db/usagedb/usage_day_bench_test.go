package usagedb

import (
	"fmt"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func seedUncachedDailyBenchDB(b *testing.B, sessions int) *Usage {
	b.Helper()
	d := testDB(b)
	require.NoError(b, d.UpsertModelPricing(coretest.BenchUsagePricing))

	agents := []string{"claude", "codex", "antigravity"}
	models := []string{"bench-sonnet", "bench-opus"}
	for start := 0; start < sessions; start += 256 {
		var writes []db.SessionBatchWrite
		for i := start; i < min(start+256, sessions); i++ {
			day := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC).AddDate(0, 0, -(i % 120))
			id, agent, model, started := fmt.Sprintf("bench-daily-%05d", i), agents[i%len(agents)], models[i%len(models)], day.Format(time.RFC3339)
			w := db.SessionBatchWrite{Session: db.Session{
				ID: id, Project: fmt.Sprintf("project-%d", i%8), Machine: fmt.Sprintf("machine-%d", i%2),
				Agent: agent, GitBranch: fmt.Sprintf("branch-%d", i%3), StartedAt: &started, UserMessageCount: 2,
			}}
			// Spread 3 messages across 3 local dates; duplicate every 20th Claude
			// snapshot to exercise exception pricing memoization alongside rollups.
			for j := range 3 {
				msg := db.Message{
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
	_, err := d.GetDailyUsage(b.Context(), UsageFilter{From: "2026-08-04", To: "2026-08-10", Timezone: "UTC", SkipSessionCounts: true})
	require.NoError(b, err)
	coretest.BackfillUsageCache(b, d)
	return d
}

// BenchmarkUsageDayTotalsUncached measures uncached warm-SQLite daily usage
// reads (matching range switches that miss the in-memory response cache).
func BenchmarkUsageDayTotalsUncached(b *testing.B) {
	d := seedUncachedDailyBenchDB(b, coretest.BenchSessionCount(b, 15000))
	for _, w := range []struct{ name, from, to string }{
		{"7-days", "2026-08-04", "2026-08-10"},
		{"30-days", "2026-07-12", "2026-08-10"},
		{"90-days", "2026-05-13", "2026-08-10"},
		{"all-history", "", ""},
	} {
		b.Run(w.name, func(b *testing.B) {
			filter := UsageFilter{From: w.from, To: w.to, Timezone: "UTC", Breakdowns: true, SkipSessionCounts: true}
			got, err := d.GetDailyUsageUncached(b.Context(), filter)
			require.NoError(b, err)
			require.Positive(b, got.Totals.InputTokens)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res, err := d.GetDailyUsageUncached(b.Context(), filter)
				b.StopTimer()
				require.NoError(b, err)
				require.Equal(b, got.Totals.TotalCost, res.Totals.TotalCost)
				b.StartTimer()
			}
		})
	}
}

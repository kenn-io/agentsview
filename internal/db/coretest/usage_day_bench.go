package coretest

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

func BenchSessionCount(b *testing.B, defaultCount int) int {
	b.Helper()
	if raw := os.Getenv("AGENTSVIEW_BENCH_SESSIONS"); raw != "" {
		n, err := strconv.Atoi(raw)
		require.NoError(b, err)
		require.Positive(b, n)
		return n
	}
	return defaultCount
}

var BenchUsagePricing = []db.ModelPricing{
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

func WarmUsageCacheForBench(b *testing.B, d *db.DB, from, to string) {
	b.Helper()
	_, err := d.GetDailyUsage(b.Context(), db.UsageFilter{From: from, To: to, Timezone: "UTC", SkipSessionCounts: true})
	require.NoError(b, err)
	require.NoError(b, d.StartUsageCacheBackfill(b.Context()))
	require.NoError(b, d.WaitUsageCacheBackfill(b.Context()))
	d.StopUsageCacheBackfill()
}

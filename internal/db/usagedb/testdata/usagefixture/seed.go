//go:build fts5

package usagefixture

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
)

// Open creates the empty archive that the Seed functions fill.
func Open(tb testing.TB) *db.DB {
	tb.Helper()
	database, err := db.OpenIsolated(tb.Context(), filepath.Join(tb.TempDir(), "test.db"))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, database.Close()) })
	return database
}

// SeedJournal fills and warms the archive used by journal and page benchmarks.
func SeedJournal(tb testing.TB, database *usagedb.Usage, count, dailyRows int) (usagedb.UsageFilter, usagedb.DailyUsageResult) {
	tb.Helper()
	// Project keys include archive identity, so separate runs need the same scope.
	require.NoError(tb, database.SetArchiveIdentityForTest(tb.Context(), ArchiveID, ArchiveKey))

	var prices []db.ModelPricing
	for _, model := range Models {
		prices = append(prices, db.ModelPricing{ModelPattern: model, InputPerMTok: money.Money{Microdollars: 1_000_000}, OutputPerMTok: money.Money{Microdollars: 2_000_000}})
	}
	require.NoError(tb, database.UpsertModelPricing(prices))
	// Stable catalog timestamps make separate base/head runs byte-comparable.
	conn, err := sql.Open("sqlite3", database.Path())
	require.NoError(tb, err)
	_, err = conn.ExecContext(tb.Context(), `UPDATE model_pricing SET updated_at=? WHERE model_pattern IN ('journal-model', 'journal-other')`, PricingTimestamp)
	require.NoError(tb, err)
	require.NoError(tb, conn.Close())

	for start := 0; start < count; start += 256 {
		var writes []db.SessionBatchWrite
		for i := start; i < min(start+256, count); i++ {
			writes = append(writes, Journal(i, dailyRows))
		}
		_, err := database.WriteSessionBatchAtomic(tb.Context(), writes)
		require.NoError(tb, err)
	}
	filter := usagedb.UsageFilter{From: "2026-08-04", To: "2026-08-10", Timezone: "UTC", SkipSessionCounts: true}
	_, err = database.GetDailyUsage(tb.Context(), filter)
	require.NoError(tb, err)
	require.NoError(tb, database.StartUsageCacheBackfill(tb.Context()))
	require.NoError(tb, database.WaitUsageCacheBackfill(tb.Context()))
	want, err := database.GetDailyUsage(tb.Context(), filter)
	require.NoError(tb, err)
	recent := count/10*4 + min(count%10, 4)
	require.Equal(tb, recent*300, want.Totals.InputTokens)
	require.Equal(tb, recent*60, want.Totals.OutputTokens)
	require.Equal(tb, int64(recent*420), want.Totals.TotalCost.Microdollars)
	return filter, want
}

// SeedPage adds authoritative-cost and shared-identity sessions to the journal fixture.
func SeedPage(tb testing.TB, database *usagedb.Usage, count int) {
	tb.Helper()
	SeedJournal(tb, database, count, 1)
	_, err := database.WriteSessionBatchAtomic(tb.Context(), PageExceptions())
	require.NoError(tb, err)
	cost := money.Money{Microdollars: ReportedCostMicrodollars}
	require.NoError(tb, database.ReplaceSessionUsageEvents(tb.Context(), "reported", []db.UsageEvent{{Source: "shutdown", Model: "journal-model", InputTokens: ReportedInputTokens, Cost: &cost, CostStatus: "exact", CostSource: usagedb.CopilotReportedCostSource, OccurredAt: ReportedTimestamp, DedupKey: "reported"}}))
	require.NoError(tb, database.StartUsageCacheBackfill(tb.Context()))
	require.NoError(tb, database.WaitUsageCacheBackfill(tb.Context()))
	database.StopUsageCacheBackfill()
}

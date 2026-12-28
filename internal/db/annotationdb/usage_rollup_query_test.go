package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
)

func getDailyUsageLegacyForRollupTest(
	t *testing.T, core *db.DB, filter usagedb.UsageFilter,
) usagedb.DailyUsageResult {
	t.Helper()
	database := usagedb.New(core)
	daily, err := database.GetDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	return daily
}

func getDailyUsageRollupForTest(
	t *testing.T, core *db.DB, filter usagedb.UsageFilter,
) usagedb.DailyUsageResult {
	t.Helper()
	database := usagedb.New(core)

	snapshot, err := database.CaptureUsageQuery(
		t.Context(), filter, usagedb.UsageQueryKindToken)
	require.NoError(t, err)
	cache, err := database.UsageCache.Generation(t.Context(), snapshot.DatabaseID)
	require.NoError(t, err)
	fills, err := cache.Fill.Ensure(
		t.Context(), snapshot.Versions, snapshot.CursorHighWater)
	require.NoError(t, err)
	snapshot.DropDeleted(fills)
	resolver := export.NewPricingResolver(snapshot.PricingRows)
	installs, _, err := cache.Rollup.Ensure(
		t.Context(), snapshot, fills, resolver)
	require.NoError(t, err)
	result, err := cache.UsageRollupQuery(
		t.Context(), usagedb.UsagePreparedWindow{Snapshot: snapshot, Installs: installs}, filter, resolver, 0)
	require.NoError(t, err)
	daily, err := database.AssembleDailyUsageFacts(
		t.Context(), filter, result, resolver)
	require.NoError(t, err)
	return daily
}

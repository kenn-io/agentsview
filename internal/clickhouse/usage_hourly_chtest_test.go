//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db/usagedb/testdata/usagefixture"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestClickHouseHourlyUsageMatchesSQLiteAndDaily(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := dbtest.OpenTestDB(t)
	usagefixture.SeedHourlyParity(t, local.Usage, "ch")

	dsn, database := chtest.FreshDatabase(t)
	target := Target{URL: dsn, Database: database}
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, syncer.syncModelPricing(ctx))

	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	usagefixture.CheckHourlyParity(t, local, store)
}

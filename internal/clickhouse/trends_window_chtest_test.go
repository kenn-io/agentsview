//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestClickHouseTrendsTermsDateWindowEdges(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	local, target := seedFixture(t)
	dbtest.SeedTrendsWindow(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertTrendsWindow(t, store)
	dbtest.AssertTrendsPartsReuse(t, func(retained bool) archivedb.Store {
		opened, err := NewStore(t.Context(), target)
		require.NoError(t, err)
		if retained {
			require.NoError(t, opened.openActivityReportDisk(target))
		}
		return opened
	}, func(action string) {
		dbtest.ChangeTrendsWindow(t, local, action)
		_, err := syncer.Push(t.Context(), false, nil)
		require.NoError(t, err)
	})
}

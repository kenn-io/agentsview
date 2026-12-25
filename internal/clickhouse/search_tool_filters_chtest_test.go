//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestSearchContentToolFilters(t *testing.T) {
	local, target := seedFixture(t)
	dbtest.SeedOperationFilters(t, local)
	dbtest.SeedToolFilters(t, local)
	dbtest.SeedToolOutput(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertOperationFilters(t, store)
	dbtest.AssertToolFilters(t, store)
	dbtest.AssertToolOutput(t, store, true)
}

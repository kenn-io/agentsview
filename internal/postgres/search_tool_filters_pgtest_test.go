//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchContentToolFilters(t *testing.T) {
	t.Parallel()
	syncer, local, _, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedOperationFilters(t, local)
	dbtest.SeedToolFilters(t, local)
	dbtest.SeedToolOutput(t, local)
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertOperationFilters(t, store)
	dbtest.AssertToolFilters(t, store)
	dbtest.AssertToolOutput(t, store, false)
	dbtest.AssertToolOutputTerms(t, store)
}

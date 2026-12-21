//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestLiteralSearch(t *testing.T) {
	local, target := seedFixture(t)
	dbtest.SeedLiteralSearch(t, local)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err := syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	for _, source := range []string{"tool_input", "tool_result"} {
		f := db.ContentSearchFilter{Mode: "literal", Pattern: "unmatched-prefilter-probe"}
		filtered, err := store.collectContentSource(t.Context(), source, "id = ?", []any{"literal-search"}, nil, f)
		require.NoError(t, err)
		f.Mode = "regex"
		unfiltered, err := store.collectContentSource(t.Context(), source, "id = ?", []any{"literal-search"}, nil, f)
		require.NoError(t, err)
		require.Less(t, len(filtered), len(unfiltered), source)
	}
	dbtest.AssertLiteralSearch(t, store)
	dbtest.AssertLiteralSnippets(t, store)
}

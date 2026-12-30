package listingdb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

func TestBuildSessionPage(t *testing.T) {
	t.Parallel()
	f := db.SessionFilter{Limit: 1, OrderBy: "messages"}
	sessions := []db.Session{
		{ID: "first", MessageCount: 5},
		{ID: "extra", MessageCount: 6},
	}
	var cursor db.SessionCursor
	encode := func(c db.SessionCursor) (string, error) { cursor = c; return "encoded", nil }
	page, err := listingdb.BuildSessionPage(sessions, 7, f, listingdb.ResolveSort(f), encode)
	require.NoError(t, err)
	assert.Equal(t, sessions[:1], page.Sessions)
	assert.Equal(t, 7, page.Total)
	assert.Equal(t, "encoded", page.NextCursor)
	assert.Equal(t, "first", cursor.ID)
	assert.Equal(t, 7, cursor.Total)
	assert.Equal(t, "5", cursor.Value)
	for _, rows := range [][]db.Session{nil, {}, sessions[:1]} {
		page, err = listingdb.BuildSessionPage(rows, 7, f, listingdb.ResolveSort(f), func(db.SessionCursor) (string, error) {
			require.FailNow(t, "last page must not encode a cursor")
			return "", nil
		})
		require.NoError(t, err)
		assert.Equal(t, rows, page.Sessions)
		assert.Empty(t, page.NextCursor)
	}
}

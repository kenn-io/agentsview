package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestNormalizeSessionLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want int }{
		{-1, db.DefaultSessionLimit},
		{0, db.DefaultSessionLimit},
		{1, 1},
		{db.MaxSessionLimit, db.MaxSessionLimit},
		{db.MaxSessionLimit + 1, db.DefaultSessionLimit},
	} {
		assert.Equal(t, tc.want, db.NormalizeSessionLimit(tc.input))
	}
}

func TestBuildSessionPage(t *testing.T) {
	t.Parallel()
	f := db.SessionFilter{Limit: 1, OrderBy: "messages"}
	sessions := []db.Session{
		{ID: "first", MessageCount: 5},
		{ID: "extra", MessageCount: 6},
	}
	var cursor db.SessionCursor
	encode := func(c db.SessionCursor) (string, error) { cursor = c; return "encoded", nil }
	page, err := db.BuildSessionPage(sessions, 7, f, db.ResolveSort(f), encode)
	require.NoError(t, err)
	assert.Equal(t, sessions[:1], page.Sessions)
	assert.Equal(t, 7, page.Total)
	assert.Equal(t, "encoded", page.NextCursor)
	assert.Equal(t, "first", cursor.ID)
	assert.Equal(t, 7, cursor.Total)
	assert.Equal(t, "5", cursor.Value)
	for _, rows := range [][]db.Session{nil, {}, sessions[:1]} {
		page, err = db.BuildSessionPage(rows, 7, f, db.ResolveSort(f), func(db.SessionCursor) (string, error) {
			require.FailNow(t, "last page must not encode a cursor")
			return "", nil
		})
		require.NoError(t, err)
		assert.Equal(t, rows, page.Sessions)
		assert.Empty(t, page.NextCursor)
	}
}

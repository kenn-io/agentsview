package archivedb_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestGetTrendsTermsSQLiteDateWindowEdges(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedTrendsWindow(t, d)
	direct, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), d.Path()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, direct.Close()) })
	dbtest.AssertTrendsWindow(t, direct)
	dbtest.AssertTrendsPartsReuse(t, func(retained bool) archivedb.Store {
		open := db.OpenReadOnly
		if retained {
			open = db.Open
		}
		opened, err := archivedb.Wrap(open(t.Context(), d.Path()))
		require.NoError(t, err)
		return opened
	}, func(action string) { dbtest.ChangeTrendsWindow(t, d, action) })
}

package archivedb_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSessionActivityFilter(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSessionActivity(t, d)
	dbtest.AssertSessionActivity(t, d)
}

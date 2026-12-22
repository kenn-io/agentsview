package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchContentToolFilters(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedToolFilters(t, d)
	dbtest.AssertToolFilters(t, d)
}

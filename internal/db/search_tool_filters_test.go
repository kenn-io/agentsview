package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchContentToolFilters(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedOperationFilters(t, d)
	dbtest.SeedToolFilters(t, d)
	dbtest.SeedToolOutput(t, d)
	dbtest.AssertOperationFilters(t, d)
	dbtest.AssertToolFilters(t, d)
	dbtest.AssertToolOutput(t, d, true)
	dbtest.AssertToolOutputTerms(t, d)
}

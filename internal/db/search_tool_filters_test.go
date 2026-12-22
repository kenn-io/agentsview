package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchContentToolFilters(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedToolFilters(t, d)
	dbtest.SeedToolOutput(t, d)
	dbtest.AssertToolFilters(t, d)
	dbtest.AssertToolOutput(t, d)
	dbtest.AssertToolOutputTerms(t, d)
}

package db_test

import (
	"go.kenn.io/agentsview/internal/dbtest"
	"testing"
)

func TestSessionActivityFilter(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSessionActivity(t, d)
	dbtest.AssertSessionActivity(t, d)
}

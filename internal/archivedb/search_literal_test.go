package archivedb_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestLiteralSearch(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedLiteralSearch(t, d)
	dbtest.AssertLiteralSearch(t, d)
	dbtest.AssertLiteralSnippets(t, d)
}

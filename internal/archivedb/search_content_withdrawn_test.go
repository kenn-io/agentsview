package archivedb_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchContentExcludesWithdrawnTurns(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedWithdrawnTurns(t, d)
	dbtest.AssertWithdrawnTurnsHidden(t, d)
}

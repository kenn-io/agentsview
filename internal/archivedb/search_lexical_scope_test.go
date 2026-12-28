package archivedb_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestLexicalScope(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedLexicalScope(t, d)
	dbtest.AssertLexicalScope(t, d)
	dbtest.AssertHybridKeywordOnlyScope(t, d)
}

package searchdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) { coretest.Main(m) }

func testDB(tb testing.TB) *Searcher {
	tb.Helper()
	return New(coretest.Open(tb))
}

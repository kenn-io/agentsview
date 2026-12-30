package exportdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) { coretest.Main(m) }

func testDB(tb testing.TB) *Export {
	tb.Helper()
	return New(analyticsdb.New(usagedb.New(coretest.Open(tb))))
}

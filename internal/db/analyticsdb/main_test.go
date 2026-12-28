package analyticsdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Keep the limits that tests cross with real rows small.
	topSessionsCandidateLimit = 20
	coretest.Main(m)
}

func testDB(tb testing.TB) *Analytics {
	tb.Helper()
	return New(usagedb.New(coretest.Open(tb)))
}

package sourcedb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Keep the limits that tests cross with real rows small.
	WatchReconcileSourcePageSize = 8
	storedSourcePathHintRootBatchSize = 8
	baselinePairChunk = 8
	coretest.Main(m)
}

func testDB(tb testing.TB) *Source {
	tb.Helper()
	return New(coretest.Open(tb))
}

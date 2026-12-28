package usagedb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Backfill tests seed a few batches of sessions, so keep batches small.
	usageCacheBackfillBatchSize = 16
	coretest.Main(m)
}

func testDB(tb testing.TB) *Usage {
	tb.Helper()
	return New(coretest.Open(tb))
}

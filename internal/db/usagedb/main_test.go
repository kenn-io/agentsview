package usagedb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Keep the limits that tests cross with real rows small.
	usageFillInstallBatchSize = 16
	usageCacheBackfillBatchSize = 8
	usageFillNotificationCapacity = 64
	usageFactSpoolBatchSize = 20
	coretest.Main(m)
}

func testDB(tb testing.TB) *Usage {
	tb.Helper()
	return New(coretest.Open(tb))
}

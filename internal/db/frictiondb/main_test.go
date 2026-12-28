package frictiondb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Keep the limits that tests cross with real rows small.
	frictionMaxRows, frictionMaxBytes = 50, 64<<10
	coretest.Main(m)
}

func testDB(tb testing.TB) *Friction {
	tb.Helper()
	return New(coretest.Open(tb))
}

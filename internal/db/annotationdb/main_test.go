package annotationdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) { coretest.Main(m) }

func testDB(tb testing.TB) *Annotation {
	tb.Helper()
	return New(coretest.Open(tb))
}

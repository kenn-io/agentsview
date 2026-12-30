package artifactdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Keep the limits that tests cross with real rows small.
	conversationdb.ChangeStreamPageSize = 20
	coretest.Main(m)
}

func testDB(tb testing.TB) *Artifact {
	tb.Helper()
	return New(coretest.Open(tb))
}

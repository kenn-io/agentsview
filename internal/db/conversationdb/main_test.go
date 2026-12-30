package conversationdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Keep the limits that tests cross with real rows small.
	ChangeStreamPageSize = 20
	conversationPruneRowidBatch = 40
	coretest.Main(m)
}

func testDB(tb testing.TB) *Conversation {
	tb.Helper()
	return New(coretest.Open(tb))
}

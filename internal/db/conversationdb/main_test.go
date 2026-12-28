package conversationdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMain(m *testing.M) {
	// Keep the limit that tests cross with real rows small.
	conversationPruneRowidBatch = 40
	coretest.Main(m)
}

func testDB(tb testing.TB) *Conversation {
	tb.Helper()
	return New(coretest.Open(tb))
}

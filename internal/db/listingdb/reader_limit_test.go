package listingdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func seedMessage(
	t *testing.T, d *Listing, sid string, ordinal int, role, ts, model string,
) {
	t.Helper()
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: sid,
		Ordinal:   ordinal,
		Role:      role,
		Content:   "x",
		Timestamp: ts,
		Model:     model,
	})
}

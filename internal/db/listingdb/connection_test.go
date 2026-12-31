package listingdb

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestQuickReadKeepsAReaderWhileAnalyticsFillThePool(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	coretest.SeedSearchSession(t, database.DB, "summary", "project", [][2]string{{"user", "needle"}})
	reader := database.RawReader()
	for _, lane := range []struct {
		slots   int
		acquire func(context.Context) (func(), error)
	}{
		{db.BulkReadSlots, database.AcquireBulkRead},
		{db.ShortReadSlots, func(ctx context.Context) (func(), error) {
			return database.AcquireBulkRead(db.WithShortRead(ctx))
		}},
		{db.FTSSearchSlots, database.AcquireFTSLane},
		{db.ContentScanSlots, database.AcquireContentScanLane},
	} {
		for range lane.slots {
			release, err := lane.acquire(t.Context())
			require.NoError(t, err)
			defer release()
			conn, err := reader.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
		}
	}
	// Pin every read-ahead connection and one of the two quick readers.
	for range db.ReadAheadSlots + 1 {
		conn, err := reader.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
	}
	quickCtx, quickCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer quickCancel()
	sessions, err := database.ListSessions(quickCtx, db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, sessions.Sessions, 1)
	assert.Equal(t, "summary", sessions.Sessions[0].ID)
	messageCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	messages, err := database.GetMessagesWindow(messageCtx, "summary", db.MessageWindow{Limit: 10, Asc: true})
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "needle", messages[0].Content)
}

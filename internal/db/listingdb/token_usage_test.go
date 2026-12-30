package listingdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestListSessionsTokenUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	s := db.Session{
		ID:                   "s1",
		Project:              "proj",
		Machine:              coretest.DefaultMachine,
		Agent:                coretest.DefaultAgent,
		MessageCount:         2,
		TotalOutputTokens:    222,
		PeakContextTokens:    5000,
		HasTotalOutputTokens: true,
		HasPeakContextTokens: true,
	}
	require.NoError(t, d.UpsertSession(ctx, s), "upsert")

	page, err := d.ListSessions(ctx, db.SessionFilter{})
	require.NoError(t, err, "ListSessions")
	require.Len(t, page.Sessions, 1)
	got := page.Sessions[0]
	assert.Equal(t, 222, got.TotalOutputTokens, "TotalOutputTokens")
	assert.Equal(t, 5000, got.PeakContextTokens, "PeakContextTokens")
	assert.True(t, got.HasTotalOutputTokens, "HasTotalOutputTokens")
	assert.True(t, got.HasPeakContextTokens, "HasPeakContextTokens")
}

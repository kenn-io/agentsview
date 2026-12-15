package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestCannedCoachBoundsAcrossMidnightGap(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	from, to := cannedCoachUTCDateBounds("2026-09-06", "2026-09-06", loc)
	assert.Equal(t, "2026-09-06", from)
	assert.Equal(t, "2026-09-07", to)
	assert.False(t, cannedCoachSessionInDateRange(db.Session{CreatedAt: "2026-09-06T03:30:00Z"}, "2026-09-06", "2026-09-06", loc))
	assert.True(t, cannedCoachSessionInDateRange(db.Session{CreatedAt: "2026-09-06T04:00:00Z"}, "2026-09-06", "2026-09-06", loc))
	apia, err := time.LoadLocation("Pacific/Apia")
	require.NoError(t, err)
	from, to = cannedCoachUTCDateBounds("2011-12-30", "2011-12-30", apia)
	assert.Equal(t, "2011-12-30", from)
	assert.Equal(t, "2011-12-30", to)
}

func TestActivityRangeSummarySkipsMissingMidnightGap(t *testing.T) {
	for _, row := range []struct {
		name string
		at   string
		want int
	}{
		{name: "previous", at: "2026-09-06T03:30:00Z", want: 0},
		{name: "current", at: "2026-09-06T04:00:00Z", want: 1},
		{name: "late", at: "2026-09-07T02:30:00Z", want: 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			srv := testServer(t, 0)
			require.NoError(t, srv.db.UpsertSession(t.Context(), db.Session{ID: row.name, Project: "p", Machine: "test", Agent: "claude", StartedAt: &row.at, EndedAt: &row.at, MessageCount: 1, RelationshipType: "root", DataVersion: 1}))
			require.NoError(t, srv.db.ReplaceSessionMessages(t.Context(), row.name, []db.Message{{SessionID: row.name, Ordinal: 0, Role: "assistant", Content: "x", Timestamp: row.at, Model: "m1"}}))

			summary, err := srv.activityRangeSummary(t.Context(), generateInsightRequest{Type: "daily_activity", DateFrom: "2026-09-06", DateTo: "2026-09-06", Timezone: "America/Santiago"})
			require.NoError(t, err)
			require.NotNil(t, summary)
			assert.Equal(t, row.want, summary.Sessions)
		})
	}
}

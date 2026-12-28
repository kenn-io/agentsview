package db_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestNormalizeSessionLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want int }{
		{-1, db.DefaultSessionLimit},
		{0, db.DefaultSessionLimit},
		{1, 1},
		{db.MaxSessionLimit, db.MaxSessionLimit},
		{db.MaxSessionLimit + 1, db.DefaultSessionLimit},
	} {
		assert.Equal(t, tc.want, db.NormalizeSessionLimit(tc.input))
	}
}

func TestBuildSessionPage(t *testing.T) {
	t.Parallel()
	f := db.SessionFilter{Limit: 1, OrderBy: "messages"}
	sessions := []db.Session{
		{ID: "first", MessageCount: 5},
		{ID: "extra", MessageCount: 6},
	}
	var cursor db.SessionCursor
	encode := func(c db.SessionCursor) (string, error) { cursor = c; return "encoded", nil }
	page, err := db.BuildSessionPage(sessions, 7, f, db.ResolveSort(f), encode)
	require.NoError(t, err)
	assert.Equal(t, sessions[:1], page.Sessions)
	assert.Equal(t, 7, page.Total)
	assert.Equal(t, "encoded", page.NextCursor)
	assert.Equal(t, "first", cursor.ID)
	assert.Equal(t, 7, cursor.Total)
	assert.Equal(t, "5", cursor.Value)
	for _, rows := range [][]db.Session{nil, {}, sessions[:1]} {
		page, err = db.BuildSessionPage(rows, 7, f, db.ResolveSort(f), func(db.SessionCursor) (string, error) {
			require.FailNow(t, "last page must not encode a cursor")
			return "", nil
		})
		require.NoError(t, err)
		assert.Equal(t, rows, page.Sessions)
		assert.Empty(t, page.NextCursor)
	}
}

func TestBuildHeatmapResponse(t *testing.T) {
	t.Parallel()
	const from, to = "2026-01-01", "2026-01-02"
	uncovered := db.BuildHeatmapResponse(from, to, "output_tokens", nil)
	assert.Nil(t, uncovered.Entries)
	assert.Equal(t, db.HeatmapLevels{}, uncovered.Levels)
	assert.Equal(t, from, uncovered.EntriesFrom)

	covered := db.BuildHeatmapResponse(from, to, "output_tokens", map[string]int{from: 0})
	require.Len(t, covered.Entries, 2)
	assert.Equal(t, db.HeatmapEntry{Date: from}, covered.Entries[0])
	assert.Equal(t, db.HeatmapLevels{L1: 1, L2: 2, L3: 3, L4: 4}, covered.Levels)

	source := map[string]int{
		"2020-01-01": 1000000,
		"2026-01-01": 1,
		"2026-01-02": 2,
		"2026-01-03": 3,
		"2026-01-04": 4,
	}
	out := db.BuildHeatmapResponse("2020-01-01", "2026-01-04", "messages", source)
	require.Len(t, out.Entries, db.MaxHeatmapDays)
	assert.Equal(t, "2025-01-04", out.EntriesFrom)
	assert.Equal(t, db.HeatmapLevels{L1: 1, L2: 2, L3: 3, L4: 4}, out.Levels,
		"days clamped out of the range must not skew levels")
	assert.Equal(t, 3, out.Entries[len(out.Entries)-1].Level)
}

func TestTrendAccumulator(t *testing.T) {
	terms, err := db.ParseTrendTerms([]string{"cat"})
	require.NoError(t, err)
	at := func(date string) time.Time {
		parsed, err := time.Parse("2006-01-02", date)
		require.NoError(t, err)
		return parsed.Add(12 * time.Hour)
	}
	for _, tc := range []struct{ granularity, bucket string }{
		{"day", "2026-01-04"}, {"week", "2025-12-29"}, {"month", "2026-01-01"},
	} {
		t.Run(tc.granularity, func(t *testing.T) {
			acc := db.NewTrendAccumulator("2026-01-04", "2026-01-05", tc.granularity, terms)
			acc.Add("cats cat", at("2026-01-04"))
			acc.Add("unmatched", at("2026-01-05"))
			acc.Add("cat", at("2026-01-03"))
			acc.Add("cat", at("2026-01-06"))
			out := acc.Response()
			assert.Equal(t, 2, out.MessageCount)
			require.Len(t, out.Series, 1)
			assert.Equal(t, 2, out.Series[0].Total)
			assert.Equal(t, db.TrendPoint{Date: tc.bucket, Count: 2}, out.Series[0].Points[0])
		})
	}
	empty := db.NewTrendAccumulator("bad", "2026-01-05", "week", terms)
	empty.Add("cat", at("2026-01-05"))
	assert.Empty(t, empty.Response().Buckets)
	assert.Zero(t, empty.Response().MessageCount)
}

func TestMessageScopeProjections(t *testing.T) {
	t.Parallel()
	rows := []db.ScopedMessage{
		{SessionID: "session", Role: "user", Timestamp: "2026-01-01T00:00:00Z"},
		{
			SessionID: "session", Role: "assistant", Timestamp: "2026-01-01T00:00:01.123Z",
			OutputTokens: 8, HasOutputTokens: true,
		},
	}
	scope := db.MessageScope{"session": rows}
	assert.Equal(t, db.ScopeStats(rows), scope.StatsBySession(nil)["session"])
	assert.Equal(t, db.ScopeTiming(rows), scope.TimingBySession()["session"])
	hour := 12
	filter := db.AnalyticsFilter{Model: " a, b, a, ,", Hour: &hour}.MessageScopeFilter()
	assert.Equal(t, map[string]struct{}{"a": {}, "b": {}}, filter.Models)
	assert.Equal(t, &hour, filter.Hour)
}

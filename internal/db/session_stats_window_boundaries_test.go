package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetSessionStats_WindowInstantBoundaries pins the day-window behaviour
// reported for report stats: a session starting in the first fraction of a
// UTC day belongs to that day, not to the day before, and whole-second
// starts on either side of the boundary stay in their own windows.
func TestGetSessionStats_WindowInstantBoundaries(t *testing.T) {
	t.Parallel()
	starts := []string{
		"2026-04-01T00:00:00Z",
		"2026-04-01T00:00:00.25Z",
		"2026-04-01T00:00:00.000000001Z",
		"2026-04-01T00:00:00.999999999Z",
		"2026-04-01T00:00:01Z",
	}
	for _, startedAt := range starts {
		t.Run(startedAt, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			insertSessionFixture(t, d, sessionFixture{
				id: "s", userMsgs: 3, startedAt: startedAt,
			})

			previous, err := d.GetSessionStats(t.Context(), StatsFilter{
				Since: "2026-03-31", Until: "2026-04-01T00:00:00Z",
				ApplyDefaultVisibility: true,
			})
			require.NoError(t, err)
			assert.Zero(t, previous.Totals.SessionsAll,
				"session starting on April 1 must not be counted on March 31")

			current, err := d.GetSessionStats(t.Context(), StatsFilter{
				Since: "2026-04-01", Until: "2026-04-02T00:00:00Z",
				ApplyDefaultVisibility: true,
			})
			require.NoError(t, err)
			assert.Equal(t, 1, current.Totals.SessionsAll,
				"session starting on April 1 must be counted on April 1")

			following, err := d.GetSessionStats(t.Context(), StatsFilter{
				Since: "2026-04-02", Until: "2026-04-03T00:00:00Z",
				ApplyDefaultVisibility: true,
			})
			require.NoError(t, err)
			assert.Zero(t, following.Totals.SessionsAll,
				"session starting on April 1 must not be counted on April 2")
		})
	}
}

// TestLoadSessionsInWindow_InstantBounds checks that window membership is
// decided by the stored instant at full RFC3339Nano precision: the start is
// inclusive, the end is exclusive, and no adjacent instant is lost or
// double-counted.
func TestLoadSessionsInWindow_InstantBounds(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	starts := map[string]string{
		"before-start": "2026-04-01T00:00:00.249999999Z",
		"at-start":     "2026-04-01T00:00:00.25Z",
		"after-start":  "2026-04-01T00:00:00.250000001Z",
		"inside":       "2026-04-01T00:00:00.5Z",
		"before-end":   "2026-04-01T00:00:00.749999999Z",
		"at-end":       "2026-04-01T00:00:00.75Z",
	}
	for id, startedAt := range starts {
		insertSessionFixture(t, d, sessionFixture{
			id: id, userMsgs: 3, startedAt: startedAt,
		})
	}

	from, err := time.Parse(time.RFC3339Nano, "2026-04-01T00:00:00.25Z")
	require.NoError(t, err)
	to, err := time.Parse(time.RFC3339Nano, "2026-04-01T00:00:00.75Z")
	require.NoError(t, err)

	rows, err := loadSessionsInWindow(
		t.Context(), d.getReader(), StatsFilter{}, from, to, false,
	)
	require.NoError(t, err)
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.id)
	}
	assert.ElementsMatch(t,
		[]string{"at-start", "after-start", "inside", "before-end"}, ids)
}

// TestLoadSessionsInWindow_EmptyStartedAtUsesCreatedAtInstant covers the
// started_at fallback: an empty started_at is attributed by created_at, and
// that fallback value also participates in instant (not text) comparison.
func TestLoadSessionsInWindow_EmptyStartedAtUsesCreatedAtInstant(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{id: "fallback", userMsgs: 3})
	_, err := d.getWriter().Exec(t.Context(),
		`UPDATE sessions SET created_at = ? WHERE id = ?`,
		"2026-04-01T00:00:00.25Z", "fallback")
	require.NoError(t, err)

	april, err := loadSessionsInWindow(t.Context(), d.getReader(),
		StatsFilter{},
		time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
		false,
	)
	require.NoError(t, err)
	march, err := loadSessionsInWindow(t.Context(), d.getReader(),
		StatsFilter{},
		time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
		false,
	)
	require.NoError(t, err)

	assert.Empty(t, march, "created_at fallback belongs to April 1")
	require.Len(t, april, 1)
	assert.Equal(t, "fallback", april[0].id)
}

func TestGetSessionStats_HourlyWindowBounds(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const start = "2026-04-01T10:00:00Z"
	insertSessionFixture(t, d, sessionFixture{id: "s", startedAt: start, userMsgs: 5})
	insertMessages(t, d,
		userMsgAt("s", 0, "start", start),
		userMsgAt("s", 1, "fraction", "2026-04-01T10:00:00.25Z"),
		userMsgAt("s", 2, "inside", "2026-04-01T10:00:01Z"),
		userMsgAt("s", 3, "end", "2026-04-01T11:00:01Z"),
		userMsgAt("s", 4, "later", "2026-04-01T11:00:01.321Z"),
	)
	stats, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: start, Until: "2026-04-01T11:00:01Z",
	})
	require.NoError(t, err)
	require.Len(t, stats.Temporal.HourlyUTC, 1)
	assert.Equal(t, start, stats.Temporal.HourlyUTC[0].TS)
	assert.Equal(t, 3, stats.Temporal.HourlyUTC[0].UserMessages)
}

// TestGetSessionStats_WideWindowInstantBoundary exercises the wide-window
// (scan) plan with a fractional boundary so both date-index and scan paths
// share the instant semantics.
func TestGetSessionStats_WideWindowInstantBoundary(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSessionFixture(t, d, sessionFixture{
		id: "s", userMsgs: 3, startedAt: "2025-04-01T00:00:00.25Z",
	})
	stats, err := d.GetSessionStats(t.Context(), StatsFilter{
		Since: "2025-04-01", Until: "9999-12-31T23:59:59Z",
		ApplyDefaultVisibility: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Totals.SessionsAll)
}

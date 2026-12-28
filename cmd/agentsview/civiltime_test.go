package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/query"
)

func TestUsageWindowCivilMidnights(t *testing.T) {
	for _, tc := range []struct{ zone, date, start, end string }{
		{"America/Santiago", "2026-09-06", "2026-09-06T04:00:00Z", "2026-09-07T02:59:59.999Z"},
		{"America/Havana", "2026-03-08", "2026-03-08T05:00:00Z", "2026-03-09T03:59:59.999Z"},
		{"Asia/Jerusalem", "2000-10-06", "2000-10-05T21:00:00Z", "2000-10-06T21:59:59.999Z"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			require.NoError(t, err)
			start, end, err := query.ResolveCursorUsageWindow(query.UsageCursorConfig{Since: tc.date, Until: tc.date}, loc)
			require.NoError(t, err)
			assert.Equal(t, tc.start, start.Format(time.RFC3339Nano))
			assert.Equal(t, tc.end, end.Format(time.RFC3339Nano))
			point, date, err := query.ResolveUsageWindowPoint(tc.date, time.Now(), loc)
			require.NoError(t, err)
			assert.Equal(t, tc.date, date)
			assert.Equal(t, tc.start, point.UTC().Format(time.RFC3339))
		})
	}
	loc, err := time.LoadLocation("Pacific/Apia")
	require.NoError(t, err)
	_, _, err = query.ResolveCursorUsageWindow(query.UsageCursorConfig{Since: "2011-12-30", Until: "2011-12-30"}, loc)
	require.Error(t, err)
}

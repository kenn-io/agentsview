//go:build fts5

package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrewarmAnalyticsWindowsSavesEachWindow(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	start := time.Now().UTC().AddDate(0, 0, -3).Format(time.RFC3339)
	insertSession(t, d, "a", "project", func(s *Session) {
		s.StartedAt = &start
		s.MessageCount = 2
	})
	insertMessages(t, d,
		userMsgAt("a", 0, "hello", start),
		asstMsgAt("a", 1, "answer", start),
	)
	var read []string
	dashboardPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	toolsPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	t.Cleanup(func() { dashboardPartsReadObserver, toolsPartsReadObserver = nil, nil })
	require.NoError(t, d.PrewarmAnalyticsWindows(ctx, "UTC"))
	require.NotEmpty(t, read, "the fill computes the parts")
	read = nil
	// The page's rolling presets span today plus the N-1 preceding dates.
	today := time.Now().UTC()
	for _, days := range []int{30, 90, 365} {
		f := AnalyticsFilter{
			From:             today.AddDate(0, 0, -(days - 1)).Format("2006-01-02"),
			To:               today.Format("2006-01-02"),
			Timezone:         "UTC",
			AutomatedScope:   "human",
			ExcludeAutomated: true,
		}
		_, err := d.GetAnalyticsActivity(ctx, f, "day")
		require.NoError(t, err)
		_, err = d.GetAnalyticsTools(ctx, f)
		require.NoError(t, err)
	}
	require.Empty(t, read, "an open after the fill recomputes nothing")
}

func TestPrewarmAnalyticsWindowsFailureLeavesOnDemandPath(t *testing.T) {
	d := testDB(t)
	require.Error(t, d.PrewarmAnalyticsWindows(t.Context(), "Not/AZone"))
	_, err := d.GetAnalyticsActivity(t.Context(), AnalyticsFilter{Timezone: "UTC"}, "day")
	require.NoError(t, err)
}

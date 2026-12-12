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
		s.UserMessageCount = 2
	})
	insertMessages(t, d,
		userMsgAt("a", 0, "hello", start),
		asstMsgAt("a", 1, "answer", start),
	)
	var read []string
	dashboardPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	toolsPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	t.Cleanup(func() { dashboardPartsReadObserver, toolsPartsReadObserver = nil, nil })
	d.NoteAnalyticsTimezone("America/New_York")
	require.NoError(t, d.PrewarmAnalyticsWindows(ctx, "UTC"))
	require.NotEmpty(t, read, "the fill computes the parts")
	read = nil
	// The page's rolling presets span today plus the N-1 preceding dates.
	// All time starts at the earliest session's date, as the page's does.
	for _, tz := range []string{"UTC", "America/New_York"} {
		loc, err := time.LoadLocation(tz)
		require.NoError(t, err)
		today := time.Now().In(loc)
		for _, days := range []int{30, 90, 365, 0} {
			from := start[:10]
			if days > 0 {
				from = today.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
			}
			f := AnalyticsFilter{
				From:             from,
				To:               today.Format("2006-01-02"),
				Timezone:         tz,
				AutomatedScope:   "human",
				ExcludeAutomated: true,
			}
			_, err := d.GetAnalyticsActivity(ctx, f, "day")
			require.NoError(t, err)
			_, err = d.GetAnalyticsTools(ctx, f)
			require.NoError(t, err)
		}
	}
	require.Empty(t, read, "an open after the fill recomputes nothing")
}

func TestPrewarmAnalyticsWindowsFailureLeavesOnDemandPath(t *testing.T) {
	d := testDB(t)
	require.Error(t, d.PrewarmAnalyticsWindows(t.Context(), "Not/AZone"))
	_, err := d.GetAnalyticsActivity(t.Context(), AnalyticsFilter{Timezone: "UTC"}, "day")
	require.NoError(t, err)
}

func TestPrewarmAnalyticsWindowsAllTimeStartsAtOldestOneShot(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	old := time.Now().UTC().AddDate(0, 0, -20).Format(time.RFC3339)
	recent := time.Now().UTC().AddDate(0, 0, -3).Format(time.RFC3339)
	insertSession(t, d, "old", "project", func(s *Session) {
		s.StartedAt = &old
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	insertSession(t, d, "new", "project", func(s *Session) {
		s.StartedAt = &recent
		s.MessageCount = 4
		s.UserMessageCount = 3
	})
	insertMessages(t, d,
		userMsgAt("old", 0, "hello", old),
		asstMsgAt("old", 1, "answer", old),
		userMsgAt("new", 0, "hello", recent),
		asstMsgAt("new", 1, "answer", recent),
	)
	var read []string
	dashboardPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	toolsPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	t.Cleanup(func() { dashboardPartsReadObserver, toolsPartsReadObserver = nil, nil })
	require.NoError(t, d.PrewarmAnalyticsWindows(ctx, "UTC"))
	read = nil
	// The page's All range starts at the oldest session, one-shots included.
	f := AnalyticsFilter{
		From:             old[:10],
		To:               time.Now().UTC().Format("2006-01-02"),
		Timezone:         "UTC",
		AutomatedScope:   "human",
		ExcludeAutomated: true,
	}
	_, err := d.GetAnalyticsActivity(ctx, f, "day")
	require.NoError(t, err)
	_, err = d.GetAnalyticsTools(ctx, f)
	require.NoError(t, err)
	require.Empty(t, read, "the first All open recomputes nothing")
}

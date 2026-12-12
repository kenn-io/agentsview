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
	now := time.Now().UTC()
	recent := now.AddDate(0, 0, -3).Format(time.RFC3339)
	// A one-shot session older than every rolling window: only an All
	// window that starts at the oldest one-shot session selects it.
	oldest := now.AddDate(0, 0, -400).Format(time.RFC3339)
	insertSession(t, d, "a", "project", func(s *Session) {
		s.StartedAt = &recent
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	insertSession(t, d, "oneshot", "project", func(s *Session) {
		s.StartedAt = &oldest
		s.MessageCount = 2
		s.UserMessageCount = 1
	})
	insertMessages(t, d,
		userMsgAt("a", 0, "hello", recent),
		asstMsgAt("a", 1, "answer", recent),
		userMsgAt("oneshot", 0, "hello", oldest),
		asstMsgAt("oneshot", 1, "answer", oldest),
	)
	var read []string
	dashboardPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	toolsPartsReadObserver = func(ids []string) { read = append(read, ids...) }
	t.Cleanup(func() { dashboardPartsReadObserver, toolsPartsReadObserver = nil, nil })
	d.NoteAnalyticsTimezone("America/New_York")
	require.NoError(t, d.PrewarmAnalyticsWindows(ctx, "UTC"))
	require.NotEmpty(t, read, "the fill computes the parts")
	read = nil
	// The page's All range starts at the oldest session's date, one-shots
	// included, and ends today in the viewer's timezone.
	// A date rollover between the fill and this read is rare and would
	// flake the test.
	for _, tz := range []string{"UTC", "America/New_York"} {
		loc, err := time.LoadLocation(tz)
		require.NoError(t, err)
		today := time.Now().In(loc)
		froms := []string{
			today.AddDate(0, 0, -29).Format("2006-01-02"),
			today.AddDate(0, 0, -89).Format("2006-01-02"),
			today.AddDate(0, 0, -364).Format("2006-01-02"),
			oldest[:10],
		}
		for _, from := range froms {
			f := AnalyticsFilter{
				From:             from,
				To:               today.Format("2006-01-02"),
				Timezone:         tz,
				AutomatedScope:   "human",
				ExcludeAutomated: true,
			}
			_, err = d.GetAnalyticsActivity(ctx, f, "day")
			require.NoError(t, err)
			_, err = d.GetAnalyticsTools(ctx, f)
			require.NoError(t, err)
		}
	}
	require.Empty(t, read, "an open after the fill recomputes nothing")
}

func TestNoteAnalyticsTimezoneIgnoresLocal(t *testing.T) {
	d := testDB(t)
	wakes := d.AnalyticsTimezoneWakes()
	d.NoteAnalyticsTimezone("Local")
	select {
	case <-wakes:
		require.Fail(t, "Local is not a cacheable zone and must not wake the prewarm")
	default:
	}
	require.Equal(t, []string{"UTC"}, d.prewarmTimezones("UTC"))
	d.NoteAnalyticsTimezone("America/New_York")
	select {
	case <-wakes:
	default:
		require.Fail(t, "a real zone wakes the prewarm")
	}
}

func TestPrewarmTimezonesKeepsTheNewestEight(t *testing.T) {
	d := testDB(t)
	zones := []string{
		"Africa/Cairo", "America/Chicago", "America/New_York", "Asia/Tokyo",
		"Australia/Sydney", "Europe/Berlin", "Europe/London", "Pacific/Auckland",
		"America/Denver", "Asia/Kolkata",
	}
	for _, tz := range zones {
		d.NoteAnalyticsTimezone(tz)
	}
	got := d.prewarmTimezones("UTC")
	require.Len(t, got, 1+maxPrewarmZones)
	require.NotContains(t, got, "Africa/Cairo", "the oldest zone is evicted")
	require.NotContains(t, got, "America/Chicago", "the second oldest zone is evicted")
	require.Contains(t, got, "Asia/Kolkata")
}

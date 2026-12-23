package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/timeutil"
)

type timezoneNoteStore struct {
	db.Store
	noted []string
}

func (s *timezoneNoteStore) NoteAnalyticsTimezone(tz string) {
	s.noted = append(s.noted, tz)
}

func TestAnalyticsFilterNotesTimezoneOnlyForAcceptedRequests(t *testing.T) {
	store := &timezoneNoteStore{}
	s := &Server{db: store}
	ctx := t.Context()

	_, err := s.analyticsFilterFromInput(ctx, AnalyticsFilterInput{
		Timezone: "America/New_York", From: "2026-02-02", To: "2026-01-01",
	})
	require.Error(t, err)
	_, err = s.analyticsFilterFromInput(ctx, AnalyticsFilterInput{
		Timezone: "Europe/Paris", From: "not-a-date",
	})
	require.Error(t, err)
	require.Empty(t, store.noted, "rejected requests must not feed the prewarm")

	_, err = s.analyticsFilterFromInput(ctx, AnalyticsFilterInput{
		Timezone: "America/New_York", From: "2026-01-01", To: "2026-02-02",
	})
	require.NoError(t, err)
	require.Equal(t, []string{"America/New_York"}, store.noted)
}

func TestDefaultDateRangeUsesFixedNow(t *testing.T) {
	t.Setenv(timeutil.FixedNowEnv, "2026-10-20T12:00:00Z")
	from, to := defaultDateRange("", "")
	assert.Equal(t, "2026-09-20", from)
	assert.Equal(t, "2026-10-20", to)
}

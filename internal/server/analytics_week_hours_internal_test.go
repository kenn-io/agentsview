package server

import (
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsWeekHoursRejected(t *testing.T) {
	t.Parallel()
	s := &Server{db: &timezoneNoteStore{}}
	for hours, status := range map[string]int{
		"168": http.StatusBadRequest,
		// A mirror cannot filter by week hours, and must say so rather than
		// return unfiltered numbers.
		"9": http.StatusNotImplemented,
	} {
		_, err := s.analyticsFilterFromInput(t.Context(), AnalyticsFilterInput{WeekHours: hours})
		var statusErr huma.StatusError
		require.ErrorAs(t, err, &statusErr, hours)
		require.Equal(t, status, statusErr.GetStatus(), hours)
	}
}

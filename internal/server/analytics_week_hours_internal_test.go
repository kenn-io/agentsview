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
	_, err := s.analyticsFilterFromInput(t.Context(), AnalyticsFilterInput{WeekHours: "168"})
	var statusErr huma.StatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusBadRequest, statusErr.GetStatus())
}

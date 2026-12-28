package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/export"
)

func TestProjectIdentityDateStaysReadable(t *testing.T) {
	t.Parallel()
	// In UTC this is the year 10000, whose text cannot be parsed again.
	late := time.Date(9999, 12, 31, 23, 0, 0, 0, time.FixedZone("", -12*3600))
	observed := time.Date(1970, 1, 2, 3, 4, 5, 0, time.UTC)
	for given, want := range map[time.Time]time.Time{late: time.Unix(0, 0).UTC(), observed: observed} {
		got, err := normalizeProjectIdentityObservation(export.ProjectIdentityObservation{Project: "p", Machine: "m", ObservedAt: given})
		require.NoError(t, err)
		assert.Equal(t, want, got.ObservedAt)
	}
}

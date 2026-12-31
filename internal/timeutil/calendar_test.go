package timeutil

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSinceDateUsesFirstRealInstant(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	got, err := ParseSince(time.Date(2026, 9, 8, 12, 0, 0, 0, loc), "2026-09-06")
	require.NoError(t, err)
	assert.Equal(t, "2026-09-06T04:00:00Z", got.UTC().Format(time.RFC3339))
}

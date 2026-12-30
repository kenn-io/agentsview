package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseWeekHours(t *testing.T) {
	t.Parallel()
	set, err := ParseWeekHours("167,0,9")
	require.NoError(t, err)
	assert.Equal(t, []int{0, 9, 167}, set.Indexes())
	assert.True(t, set.Contains(time.Date(2024, 6, 3, 9, 59, 0, 0, time.UTC)), "Monday 09:59")
	assert.True(t, set.Contains(time.Date(2024, 6, 2, 23, 0, 0, 0, time.UTC)), "Sunday 23:00")
	assert.False(t, set.Contains(time.Date(2024, 6, 4, 9, 0, 0, 0, time.UTC)), "Tuesday 09:00")

	empty, err := ParseWeekHours("")
	require.NoError(t, err)
	assert.False(t, empty.Active())

	for _, bad := range []string{"168", "-1", "x", "1,,2"} {
		_, err := ParseWeekHours(bad)
		assert.Error(t, err, bad)
	}
}

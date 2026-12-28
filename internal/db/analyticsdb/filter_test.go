package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestGetStatsExcludeOneShot(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s1", "proj1", func(s *db.Session) {
		s.MessageCount = 5
		s.UserMessageCount = 1
	})
	coretest.InsertSession(t, d.DB, "s2", "proj2", func(s *db.Session) {
		s.MessageCount = 10
		s.UserMessageCount = 5
	})

	// Include all.
	stats, err := d.GetStats(t.Context(), false, false)
	require.NoError(t, err, "GetStats includeAll")
	assert.Equal(t, 2, stats.SessionCount, "includeAll: session_count")
	assert.Equal(t, 15, stats.MessageCount, "includeAll: message_count")
	assert.Equal(t, 2, stats.ProjectCount, "includeAll: project_count")

	// Exclude one-shot.
	stats, err = d.GetStats(t.Context(), true, false)
	require.NoError(t, err, "GetStats excludeOneShot")
	assert.Equal(t, 1, stats.SessionCount, "excludeOneShot: session_count")
	assert.Equal(t, 10, stats.MessageCount, "excludeOneShot: message_count")
	assert.Equal(t, 1, stats.ProjectCount, "excludeOneShot: project_count")
}

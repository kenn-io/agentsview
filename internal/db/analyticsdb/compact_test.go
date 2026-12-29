package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
)

func TestCompactKeepsGitCacheReadOnlyBetweenInstallAndCommit(t *testing.T) {
	skipIfNoGit(t)
	database := testDB(t)
	repo := statsOutcomeRepo(t)
	insertSessionFixture(t, database, sessionFixture{
		id: "compact-git-cache", agent: "claude", userMsgs: 5,
		startedAt: hoursAgo(5), cwd: repo,
	})

	var stats *SessionStats
	var statsErr error
	rebuilddb.CompactTestHookAfterInstall = func() {
		require.True(t, database.WriterClosed(),
			"the compaction barrier must remain active before commit")
		require.NotNil(t, database.RawWriter(),
			"the installed archive must already have a reopened writer pool")
		stats, statsErr = database.GetSessionStats(t.Context(), StatsFilter{
			Since: "28d", IncludeGitOutcomes: true,
		})
	}
	defer func() { rebuilddb.CompactTestHookAfterInstall = nil }()

	_, err := rebuilddb.New(database.DB).Compact(t.Context(), rebuilddb.CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.NoError(t, statsErr, "compute outcome stats before compact commit")
	require.NotNil(t, stats, "session stats")
	require.NotNil(t, stats.OutcomeStats, "outcome stats")
	assert.Equal(t, 3, stats.OutcomeStats.Commits, "Commits")

	var cacheRows int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM git_cache`,
	).Scan(&cacheRows))
	assert.Zero(t, cacheRows,
		"git cache misses must not write until the compact commit point")
}

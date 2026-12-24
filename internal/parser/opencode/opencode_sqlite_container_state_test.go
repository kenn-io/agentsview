package opencode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
)

// TestOpenCodeProjectsCacheReusesUntilContainerChanges pins the
// project-table cache used by SQLite session parsing: while the container
// state is unchanged the previous load is served back, and any committed
// write invalidates it. Without the cache every parsed session re-queried
// the full project table, which dominated re-parse CPU on large archives.
func TestOpenCodeProjectsCacheReusesUntilContainerChanges(t *testing.T) {
	dbPath, seeder, db := opencodefixture.NewDB(t)
	defer db.Close()
	seeder.AddProject("prj_1", "/home/user/code/app-one")

	first, err := loadOpenCodeProjectsCached(t.Context(), db, dbPath)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"prj_1": "/home/user/code/app-one"}, first)

	// Poison the cached copy to make hits observable: an unchanged
	// container must serve the poisoned entry back, and a changed one must
	// reload the real values from the DB.
	openCodeProjectsCacheMu.Lock()
	entry := openCodeProjectsCache[dbPath]
	entry.projects = map[string]string{"prj_1": "cached-marker"}
	openCodeProjectsCache[dbPath] = entry
	openCodeProjectsCacheMu.Unlock()

	second, err := loadOpenCodeProjectsCached(t.Context(), db, dbPath)
	require.NoError(t, err)
	assert.Equal(t, "cached-marker", second["prj_1"],
		"an unchanged container must be served from the cache")

	_, err = db.ExecContext(t.Context(),
		"UPDATE project SET worktree = ? WHERE id = ?",
		"/home/user/code/renamed", "prj_1",
	)
	require.NoError(t, err)

	third, err := loadOpenCodeProjectsCached(t.Context(), db, dbPath)
	require.NoError(t, err)
	assert.Equal(t, "/home/user/code/renamed", third["prj_1"],
		"a committed write must invalidate the cached projects")
}

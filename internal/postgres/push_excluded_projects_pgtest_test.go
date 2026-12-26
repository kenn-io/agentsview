//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func (f resumeFixture) filteredPush(t *testing.T, projects, exclude []string) storage.PushResult {
	t.Helper()
	s := f.sync()
	s.projects, s.excludeProjects = projects, exclude
	s.syncState = newScopedSyncStateStore(handoffSyncState{f.local}, pushSyncStateScope("", projects, exclude), false)
	s.aliasBackfillState = newScopedSyncStateStore(handoffSyncState{f.local}, "", false)
	res, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, res.Errors)
	return res
}

func (f resumeFixture) addSession(t *testing.T, id, project string) {
	t.Helper()
	require.NoError(t, f.local.UpsertSession(t.Context(), db.Session{
		ID: id, Project: project, Machine: "machine", Agent: "claude", MessageCount: 1, UserMessageCount: 1,
	}))
	require.NoError(t, f.local.InsertMessages(t.Context(), []db.Message{{
		SessionID: id, Ordinal: 0, Role: "user", Content: id, ContentLength: len(id),
	}}))
}

func TestPushRemovesSharedSessionsOfExcludedProjects(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.addSession(t, "scratch-1", "scratch")
	f.addSession(t, "scratch-2", "scratch")
	_, err := f.local.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine: "machine", PathPrefix: "/work/scratch", Project: "scratch", Enabled: true,
	})
	require.NoError(t, err)
	f.filteredPush(t, nil, nil)
	_, err = f.pg.ExecContext(t.Context(), `UPDATE sessions SET owner_marker = 'another-archive' WHERE id = 'scratch-2'`)
	require.NoError(t, err)

	f.filteredPush(t, []string{"proj"}, nil)
	assert.Contains(t, f.sessionIDs(t), "scratch-1", "an allow list does not remove what another push sent")

	res := f.filteredPush(t, nil, []string{"scratch"})
	assert.Equal(t, 1, res.DeletedStale)
	assert.Equal(t, []string{"mid", "new", "old", "scratch-2"}, f.sessionIDs(t), "another archive keeps its session")
	for table, where := range map[string]string{
		"messages":                         "session_id = 'scratch-1'",
		"source_worktree_project_mappings": "project = 'scratch'",
	} {
		var n int
		require.NoError(t, f.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table+` WHERE `+where).Scan(&n))
		assert.Zero(t, n, table)
	}

	res = f.filteredPush(t, nil, []string{"scratch"})
	assert.False(t, res.Full)
	assert.Zero(t, res.DeletedStale)

	res = f.filteredPush(t, nil, nil)
	assert.Equal(t, "a push with other project filters removed sessions of excluded projects", res.FullReason)
	assert.Contains(t, f.sessionIDs(t), "scratch-1", "a push that includes the project again sends it again")
	assert.False(t, f.filteredPush(t, nil, nil).Full)
}

// The dashboard's stars live in PostgreSQL, so deleting and sending the session
// again would lose them.
func TestPushKeepsSessionThatLeftAnExcludedProject(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.addSession(t, "moved", "scratch")
	f.filteredPush(t, nil, nil)
	_, err := f.pg.ExecContext(t.Context(), `INSERT INTO starred_sessions (session_id) VALUES ('moved')`)
	require.NoError(t, err)
	_, err = f.local.AssignSessionProject(t.Context(), "moved", "proj")
	require.NoError(t, err)

	res := f.filteredPush(t, nil, []string{"scratch"})
	assert.Zero(t, res.DeletedStale)
	var project string
	var stars int
	require.NoError(t, f.pg.QueryRowContext(t.Context(), `SELECT project, (SELECT count(*) FROM starred_sessions WHERE session_id = 'moved')
		FROM sessions WHERE id = 'moved'`).Scan(&project, &stars))
	assert.Equal(t, "proj", project)
	assert.Equal(t, 1, stars)
}

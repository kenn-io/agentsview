//go:build pgtest

package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/storage"
)

func (f resumeFixture) targetPush(t *testing.T, target string, projects, exclude []string) storage.PushResult {
	t.Helper()
	s := f.sync()
	s.projects, s.excludeProjects = projects, exclude
	s.syncStateTarget = pushSyncStateScope(target, projects, exclude)
	s.syncState = newScopedSyncStateStore(handoffSyncState{f.local}, s.syncStateTarget, false)
	s.aliasBackfillState = newScopedSyncStateStore(handoffSyncState{f.local}, target, false)
	res, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	return res
}

func (f resumeFixture) filteredPush(t *testing.T, projects, exclude []string) storage.PushResult {
	t.Helper()
	res := f.targetPush(t, "", projects, exclude)
	require.Zero(t, res.Errors)
	return res
}

func (f resumeFixture) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	require.NoError(t, f.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM `+query).Scan(&n))
	return n
}

func (f resumeFixture) exec(t *testing.T, query string) {
	t.Helper()
	_, err := f.pg.ExecContext(t.Context(), query)
	require.NoError(t, err)
}

// refuseSession makes PostgreSQL refuse every write of one session.
func (f resumeFixture) refuseSession(t *testing.T, id string) (allow func()) {
	t.Helper()
	f.exec(t, `CREATE FUNCTION refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	f.exec(t, `CREATE TRIGGER refuse_session BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW WHEN (NEW.id = '`+id+`') EXECUTE FUNCTION refuse_session()`)
	return func() { f.exec(t, `DROP TRIGGER refuse_session ON sessions`) }
}

func (f resumeFixture) addMapping(t *testing.T, project string) {
	t.Helper()
	_, err := f.local.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine: "machine", PathPrefix: "/work/" + project, Project: project, Enabled: true,
	})
	require.NoError(t, err)
}

func (f resumeFixture) addSession(t *testing.T, id, project string) {
	t.Helper()
	agent := "claude"
	if strings.HasPrefix(id, "codex:") {
		agent = "codex"
	}
	require.NoError(t, f.local.UpsertSession(t.Context(), db.Session{
		ID: id, Project: project, Machine: "machine", Agent: agent, MessageCount: 1, UserMessageCount: 1,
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
	f.addMapping(t, "scratch")
	f.filteredPush(t, nil, nil)
	f.exec(t, `UPDATE sessions SET owner_marker = 'another-archive' WHERE id = 'scratch-2'`)

	f.filteredPush(t, []string{"proj"}, nil)
	assert.Contains(t, f.sessionIDs(t), "scratch-1", "an allow list does not remove what another push sent")

	res := f.filteredPush(t, nil, []string{"scratch"})
	assert.Equal(t, 1, res.DeletedStale)
	assert.Equal(t, []string{"mid", "new", "old", "scratch-2"}, f.sessionIDs(t), "another archive keeps its session")
	assert.Zero(t, f.count(t, `messages WHERE session_id = 'scratch-1'`))
	assert.Zero(t, f.count(t, `source_worktree_project_mappings WHERE project = 'scratch'`))

	res = f.filteredPush(t, nil, []string{"scratch"})
	assert.False(t, res.Full)
	assert.Zero(t, res.DeletedStale)

	res = f.filteredPush(t, nil, nil)
	assert.Equal(t, "a push with other project filters removed sessions", res.FullReason)
	assert.Contains(t, f.sessionIDs(t), "scratch-1", "a push that includes the project again sends it again")
	assert.Equal(t, 1, f.count(t, `source_worktree_project_mappings WHERE project = 'scratch'`))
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

// Two config targets can name the same database.
func TestPushResendsSessionsThatAnotherTargetRemoved(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.addSession(t, "scratch-1", "scratch")
	f.targetPush(t, "complete", nil, nil)
	f.targetPush(t, "limited", nil, []string{"scratch"})
	require.NotContains(t, f.sessionIDs(t), "scratch-1")

	f.targetPush(t, "complete", nil, nil)
	assert.Contains(t, f.sessionIDs(t), "scratch-1")
}

// The filtered push deletes the session as one that left its projects, before
// it looks for excluded projects.
func TestPushResendsSessionThatLeftTheFilterAndCameBack(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.addSession(t, "moved", "scratch")
	f.filteredPush(t, nil, nil)
	_, err := f.local.AssignSessionProject(t.Context(), "moved", "proj")
	require.NoError(t, err)
	f.filteredPush(t, []string{"proj"}, nil)
	_, err = f.local.ClearSessionProjectAssignment(t.Context(), "moved")
	require.NoError(t, err)
	f.filteredPush(t, nil, []string{"scratch"})
	require.NotContains(t, f.sessionIDs(t), "moved")

	f.filteredPush(t, nil, nil)
	assert.Contains(t, f.sessionIDs(t), "moved")
}

func TestPushUpdatesSessionThatAnotherFilterStoredUnderAnExcludedProject(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.addSession(t, "moved", "proj")
	f.filteredPush(t, nil, []string{"scratch"})
	_, err := f.local.AssignSessionProject(t.Context(), "moved", "scratch")
	require.NoError(t, err)
	f.filteredPush(t, nil, nil)
	_, err = f.local.ClearSessionProjectAssignment(t.Context(), "moved")
	require.NoError(t, err)

	f.filteredPush(t, nil, []string{"scratch"})
	assert.Equal(t, 1, f.count(t, `sessions WHERE id = 'moved' AND project = 'proj'`))
}

// The interrupted push has the session on record as sent in its first project.
func TestResumedPushUpdatesSessionStoredUnderAnExcludedProject(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	exclude := []string{"scratch"}
	s := f.sync()
	s.excludeProjects = exclude
	s.syncStateTarget = pushSyncStateScope("", nil, exclude)
	s.syncState = newScopedSyncStateStore(handoffSyncState{f.local}, s.syncStateTarget, false)
	s.aliasBackfillState = newScopedSyncStateStore(handoffSyncState{f.local}, "", false)
	ctx, kill := context.WithCancel(t.Context())
	defer kill()
	s.afterPushBatch = kill
	_, err := s.Push(ctx, false, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"new"}, f.sessionIDs(t))
	_, err = f.local.AssignSessionProject(t.Context(), "new", "scratch")
	require.NoError(t, err)
	f.filteredPush(t, nil, nil)
	_, err = f.local.ClearSessionProjectAssignment(t.Context(), "new")
	require.NoError(t, err)

	f.filteredPush(t, nil, exclude)
	assert.Equal(t, 1, f.count(t, `sessions WHERE id = 'new' AND project = 'proj'`))
}

func TestPushRemovesSnapshotThatNamesTheEarlierProject(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.addSession(t, "moved", "proj")
	require.NoError(t, f.local.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
		SessionID: "moved", Project: "proj", Machine: "machine", RootPath: "/work/proj", WorktreeRootPath: "/work/proj",
		ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}))
	_, err := f.local.AssignSessionProject(t.Context(), "moved", "scratch")
	require.NoError(t, err)
	f.filteredPush(t, nil, nil)
	require.Equal(t, 1, f.count(t, `source_session_project_identity_snapshots WHERE source_session_id = 'moved'`))

	f.filteredPush(t, nil, []string{"scratch"})
	assert.Zero(t, f.count(t, `source_session_project_identity_snapshots WHERE source_session_id = 'moved'`))
}

func TestPushRemovesExcludedProjectRowsInSpecialStates(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	f.addSession(t, thread, "scratch")
	f.addSession(t, "empty", "scratch")
	const page = "codex:33333333-3333-4333-8333-333333333333_22222222-2222-4222-8222-222222222222"
	f.addSession(t, page, "scratch")
	f.addSession(t, "renamed", "scratch")
	f.addSession(t, "unknown", "scratch")
	f.addMapping(t, "no-sessions")
	f.filteredPush(t, nil, nil)
	f.exec(t, `UPDATE sessions SET deleted_at = NOW(), trash_includes_codex_pages = TRUE WHERE id = '`+thread+`'`)
	f.exec(t, `UPDATE sessions SET deleted_at = NOW() WHERE id IN ('empty', '`+page+`')`)
	f.exec(t, `DELETE FROM messages WHERE session_id IN ('empty', '`+page+`')`)
	// Rows from before ownership tracking have no owner.
	f.exec(t, `UPDATE sessions SET owner_marker = '' WHERE id IN ('renamed', 'unknown')`)
	require.NoError(t, f.local.DeleteSession(t.Context(), "unknown"))

	f.filteredPush(t, nil, []string{"scratch", "no-sessions"})
	assert.Equal(t, []string{"mid", "new", "old", "unknown"}, f.sessionIDs(t),
		"a row without an owner that this archive does not know can be another archive's")
	assert.Zero(t, f.count(t, `source_worktree_project_mappings WHERE project = 'no-sessions'`))
}

func TestPushWithSessionErrorsRemovesAndRestoresExcludedProjects(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	f.addSession(t, "scratch-1", "scratch")
	f.addSession(t, "codex:scratch-2", "scratch")
	f.addMapping(t, "scratch")
	f.filteredPush(t, nil, nil)
	const mapping = `source_worktree_project_mappings WHERE project = 'scratch'`
	require.Equal(t, 1, f.count(t, mapping))
	f.addSession(t, "bad", "proj")
	allow := f.refuseSession(t, "bad")

	res := f.targetPush(t, "", nil, []string{"scratch"})
	require.Equal(t, 1, res.Errors)
	assert.Equal(t, []string{"mid", "new", "old"}, f.sessionIDs(t), "another session's error must not keep an excluded project shared")
	assert.Zero(t, f.count(t, mapping))

	res = f.targetPush(t, "", nil, nil)
	require.Equal(t, 1, res.Errors)
	allow()
	f.filteredPush(t, nil, nil)
	assert.Contains(t, f.sessionIDs(t), "scratch-1")
	assert.Equal(t, 1, f.count(t, mapping))
}

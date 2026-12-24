package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestAssignSessionProjectOverridesSyncAndFolderRules(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()

	insertSession(t, database, "session-a", "temp_project", func(session *Session) {
		session.Machine = "host-a.example"
		session.Cwd = "/tmp/agent-run"
	})
	_, err := database.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "host-a.example", PathPrefix: "/tmp",
		Project: "folder_project", Enabled: true,
	})
	require.NoError(t, err)

	assignment, err := database.AssignSessionProject(ctx, "session-a", "target-project")
	require.NoError(t, err)
	assert.Equal(t, "target_project", assignment.Project)

	result, err := database.ApplyWorktreeProjectMappings(ctx, "host-a.example")
	require.NoError(t, err)
	assert.Zero(t, result.MatchedSessions,
		"folder rules must not claim sessions with explicit assignments")

	insertSession(t, database, "session-a", "temp_project", func(session *Session) {
		session.Machine = "host-a.example"
		session.Cwd = "/tmp/agent-run"
	})
	stored, err := database.GetSession(ctx, "session-a")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "target_project", stored.Project,
		"a parser upsert must preserve the explicit assignment")
	assert.True(t, stored.ProjectAssigned)
}

func TestClearSessionProjectAssignmentRestoresAutomaticFolderMapping(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()

	insertSession(t, database, "session-a", "temporary", func(session *Session) {
		session.Machine = "host-a.example"
		session.Cwd = "/work/project/run"
	})
	_, err := database.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "host-a.example", PathPrefix: "/work/project",
		Project: "folder-project", Enabled: true,
	})
	require.NoError(t, err)

	first, err := database.AssignSessionProject(ctx, "session-a", "first-project")
	require.NoError(t, err)
	assert.Equal(t, "temporary", first.OriginalProject)
	second, err := database.AssignSessionProject(ctx, "session-a", "second-project")
	require.NoError(t, err)
	assert.Equal(t, "temporary", second.OriginalProject,
		"reassigning must preserve the initial automatic project")

	cleared, err := database.ClearSessionProjectAssignment(ctx, "session-a")
	require.NoError(t, err)
	assert.Equal(t, "folder_project", cleared.Project)
	stored, err := database.GetSession(ctx, "session-a")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "folder_project", stored.Project)
	assert.False(t, stored.ProjectAssigned)
}

func TestSessionProjectAssignmentMigrationBackfillsAutomaticProject(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	database, err := Open(ctx, path)
	require.NoError(t, err)
	insertSession(t, database, "session-a", "automatic_project", func(session *Session) {
		session.Machine = "host-a.example"
	})
	_, err = database.AssignSessionProject(ctx, "session-a", "manual-project")
	require.NoError(t, err)
	require.NoError(t, database.Close())

	execRawSQLite(t, path,
		`ALTER TABLE session_project_assignments DROP COLUMN inherited; ALTER TABLE session_project_assignments DROP COLUMN original_project`)
	database, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	cleared, err := database.ClearSessionProjectAssignment(ctx, "session-a")
	require.NoError(t, err)
	assert.Equal(t, "automatic_project", cleared.Project)
}

func TestAssignedSessionProvidesSiblingFolderEvidence(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()
	sharedPath := filepath.Join(t.TempDir(), "sessions.jsonl")

	insertSession(t, database, "assigned-reference", "temporary", func(session *Session) {
		session.Machine = "host-a.example"
		session.Cwd = "/work/project/run"
		session.FilePath = &sharedPath
	})
	insertSession(t, database, "empty-cwd-sibling", "temporary", func(session *Session) {
		session.Machine = "host-a.example"
		session.FilePath = &sharedPath
	})
	_, err := database.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "host-a.example", PathPrefix: "/work/project",
		Project: "folder-project", Enabled: true,
	})
	require.NoError(t, err)
	_, err = database.AssignSessionProject(
		ctx, "assigned-reference", "assigned-project",
	)
	require.NoError(t, err)

	result, err := database.ApplyWorktreeProjectMappings(ctx, "host-a.example")
	require.NoError(t, err)
	assert.Equal(t, 1, result.MatchedSessions)
	assert.Equal(t, 1, result.UpdatedSessions)
	assertSessionProject(t, database, "assigned-reference", "assigned_project")
	assertSessionProject(t, database, "empty-cwd-sibling", "folder_project")
}

func TestCopySessionMetadataFromPreservesSessionProjectAssignment(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := Open(ctx, sourcePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	insertSession(t, source, "session-a", "temporary", func(session *Session) {
		session.Machine = "host-a.example"
	})
	require.NoError(t, source.UpsertProjectIdentityObservation(
		ctx, export.ProjectIdentityObservation{
			SessionID: "session-a", Project: "temporary", Machine: "host-a.example",
			RootPath: "/work/project", GitRemote: "https://example.com/repository.git",
			ObservedAt: time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC),
		},
	))
	_, err = source.AssignSessionProject(ctx, "session-a", "target-project")
	require.NoError(t, err)

	destinationPath := filepath.Join(dir, "destination.db")
	destination, err := Open(ctx, destinationPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = destination.Close() })
	insertSession(t, destination, "session-a", "reparsed", func(session *Session) {
		session.Machine = "host-a.example"
	})
	require.NoError(t, destination.UpsertProjectIdentityObservation(
		ctx, export.ProjectIdentityObservation{
			SessionID: "session-a", Project: "reparsed", Machine: "host-a.example",
			RootPath: "/work/project", GitRemote: "https://example.com/repository.git",
			ObservedAt: time.Date(2026, 8, 25, 12, 5, 0, 0, time.UTC),
		},
	))

	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))
	assertSessionProject(t, destination, "session-a", "target_project")
	observations, err := destination.ListProjectIdentityObservations(
		ctx, []string{"reparsed", "target_project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "target_project", observations[0].Project)

	insertSession(t, destination, "session-a", "reparsed")
	assertSessionProject(t, destination, "session-a", "target_project")
	cleared, err := destination.ClearSessionProjectAssignment(ctx, "session-a")
	require.NoError(t, err)
	assert.Equal(t, "temporary", cleared.Project)
}

func TestCodexPageUpgradePreservesProjectAssignment(t *testing.T) {
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name       string
		reparsed   bool
		headExists bool
		trashed    bool
	}{
		{name: "reparsed_page", reparsed: true},
		{name: "archived_page"},
		{name: "trashed_page", trashed: true},
		{name: "surviving_original", reparsed: true, headExists: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			sourcePath := filepath.Join(dir, "old.db")
			source := testDBAtPath(t, sourcePath, "source")
			t.Cleanup(func() { _ = source.Close() })
			pagePath := filepath.Join(dir, "rollout-2026-09-25T12-00-00-"+page[len("codex:"):]+".jsonl")
			withSource := func(session *Session) {
				session.Agent, session.Machine = "codex", "host-a.example"
				session.FilePath, session.Cwd = &pagePath, "/work/project/run"
			}
			insertSession(t, source, thread, "automatic_project", withSource)
			observation := export.ProjectIdentityObservation{
				SessionID: thread, Project: "automatic_project", Machine: "host-a.example",
				RootPath: "/work/project", GitRemote: "https://example.com/repository.git",
				ObservedAt: time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC),
			}
			require.NoError(t, source.UpsertProjectIdentityObservation(ctx, observation))
			_, err := source.AssignSessionProject(ctx, thread, "saved_project")
			require.NoError(t, err)
			const created = "2026-09-25T12:00:00.000Z"
			const updated = "2026-09-26T12:00:00.000Z"
			_, err = source.getWriter().Exec(ctx, `UPDATE session_project_assignments SET created_at=?, updated_at=? WHERE session_id=?`, created, updated, thread)
			require.NoError(t, err)
			if tc.trashed {
				require.NoError(t, source.SoftDeleteSession(ctx, thread))
			}
			_, err = source.getWriter().Exec(ctx, "PRAGMA user_version=126")
			require.NoError(t, err)
			require.NoError(t, source.Close())

			destination := testDB(t)
			require.NoError(t, destination.CopyArchiveIdentityFrom(t.Context(), sourcePath))
			_, err = destination.CopyTrashedDataFrom(t.Context(), sourcePath)
			require.NoError(t, err)
			if tc.headExists {
				insertSession(t, destination, thread, "head_project", func(session *Session) {
					session.Agent = "codex"
					session.FilePath = new(filepath.Join(dir, "rollout-2026-09-25T11-00-00-"+thread[len("codex:"):]+".jsonl"))
				})
			}
			if tc.reparsed {
				insertSession(t, destination, page, "reparsed_project", withSource)
				observation.SessionID, observation.Project = page, "reparsed_project"
				require.NoError(t, destination.UpsertProjectIdentityObservation(ctx, observation))
			}
			_, err = destination.CopyOrphanedDataFromExcluding(t.Context(), sourcePath, nil)
			require.NoError(t, err)
			require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))
			assignedID := page
			if tc.headExists {
				assignedID = thread
			}
			var assignment SessionProjectAssignment
			require.NoError(t, destination.getReader().QueryRowContext(ctx, `
				SELECT session_id, project, original_project, created_at, updated_at
				FROM session_project_assignments WHERE session_id=?`, assignedID).Scan(
				&assignment.SessionID, &assignment.Project, &assignment.OriginalProject,
				&assignment.CreatedAt, &assignment.UpdatedAt,
			))
			assert.Equal(t, SessionProjectAssignment{
				SessionID: assignedID, Project: "saved_project", OriginalProject: "automatic_project",
				CreatedAt: created, UpdatedAt: updated,
			}, assignment)
			stored, err := destination.GetSessionFull(ctx, assignedID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, "saved_project", stored.Project)
			assert.True(t, stored.ProjectAssigned)
			if tc.headExists {
				storedPage, err := destination.GetSession(ctx, page)
				require.NoError(t, err)
				require.NotNil(t, storedPage)
				assert.False(t, storedPage.ProjectAssigned, "a surviving original keeps its own assignment")
				return
			}
			head, err := destination.GetSessionFull(ctx, thread)
			require.NoError(t, err)
			if tc.trashed {
				require.NotNil(t, head)
				assert.Nil(t, head.FilePath, "the surviving thread ID is only an empty trash anchor")
				assert.False(t, head.ProjectAssigned)
			} else {
				assert.Nil(t, head)
			}
			observations, err := destination.ListProjectIdentityObservations(ctx,
				[]string{"automatic_project", "reparsed_project", "saved_project"})
			require.NoError(t, err)
			if tc.trashed {
				assert.Empty(t, observations, "a trashed page must not contribute active project evidence")
				restored, err := destination.RestoreSession(ctx, page)
				require.NoError(t, err)
				require.EqualValues(t, 1, restored)
			} else {
				require.Len(t, observations, 1, "the obsolete automatic project must lose the page's evidence")
				assert.Equal(t, "saved_project", observations[0].Project)
			}

			// Resync restores source identities after copying metadata, then later
			// parsing and folder rules must still honor the explicit assignment.
			_, err = destination.RestoreSessionProjectsFromIdentitySnapshots(ctx)
			require.NoError(t, err)
			assertSessionProject(t, destination, page, "saved_project")
			insertSession(t, destination, page, "reparsed_project", withSource)
			_, err = destination.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
				Machine: "host-a.example", PathPrefix: "/work/project",
				Project: "folder_project", Enabled: true,
			})
			require.NoError(t, err)
			applied, err := destination.ApplyWorktreeProjectMappings(ctx, "host-a.example")
			require.NoError(t, err)
			assert.Zero(t, applied.MatchedSessions)
			assertSessionProject(t, destination, page, "saved_project")
		})
	}
}

func TestAssignSessionProjectFollowsSubagents(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	child := func(id, parent string) {
		seedSubagentSession(t, d, id, parent, "shop", nil)
	}
	check := func(id, project string, assigned bool) {
		t.Helper()
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, project, s.Project, id)
		assert.Equal(t, assigned, s.ProjectAssigned, id)
	}
	insertSession(t, d, "root", "shop")
	child("trashed", "root")
	require.NoError(t, d.SoftDeleteSession(ctx, "trashed"))
	child("child", "root")
	child("nested", "child")
	insertSession(t, d, "fork", "shop", func(s *Session) {
		s.ParentSessionID = new("root")
		s.RelationshipType = "fork"
	})
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	check("child", "billing", false)
	check("nested", "billing", false)
	exported, err := d.ListSessionsModifiedBetween(ctx, "", "", nil, nil)
	require.NoError(t, err)
	assigned := make(map[string]bool)
	for _, session := range exported {
		assigned[session.ID] = session.ProjectAssigned
	}
	assert.True(t, assigned["child"], "mirror folder rules must skip inherited assignments")
	assert.True(t, assigned["nested"])
	assert.False(t, assigned["fork"])
	_, err = d.RestoreSession(ctx, "trashed")
	require.NoError(t, err)
	check("trashed", "billing", false)
	child("early", "middle")
	child("middle", "root")
	check("early", "billing", false)
	insertSession(t, d, "launched", "shop")
	_, err = d.SetSessionExternalParent(ctx, "launched", "root")
	require.NoError(t, err)
	check("launched", "billing", false)
	_, err = d.ClearSessionProjectAssignment(ctx, "child")
	require.ErrorIs(t, err, sql.ErrNoRows)
	check("fork", "shop", false)
	child("late", "root")
	check("late", "billing", false)
	insertSession(t, d, "linked", "shop")
	insertMessages(t, d, Message{
		SessionID: "root", Role: "assistant", Content: "delegate", HasToolUse: true,
		ToolCalls: []ToolCall{{ToolName: "subagent", Category: "Task", SubagentSessionID: "linked"}},
	})
	require.NoError(t, d.LinkSubagentSessions())
	check("linked", "billing", false)
	_, err = d.AssignSessionProject(ctx, "child", "other")
	require.NoError(t, err)
	_, err = d.ClearSessionProjectAssignment(ctx, "child")
	require.NoError(t, err)
	check("child", "billing", false)
	check("nested", "billing", false)
	_, err = d.AssignSessionProject(ctx, "child", "other")
	require.NoError(t, err)
	_, err = d.ClearSessionProjectAssignment(ctx, "root")
	require.NoError(t, err)
	check("late", "shop", false)
	check("child", "other", true)
	check("nested", "other", false)
	_, err = d.ClearSessionProjectAssignment(ctx, "child")
	require.NoError(t, err)
	check("child", "shop", false)
	check("nested", "shop", false)
}

func TestRebuildSubagentProjects(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "source.db")
	source := testDBAtPath(t, path, "source")
	t.Cleanup(func() { _ = source.Close() })
	child := func(s *Session) {
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
		s.Cwd = "/work/shop"
	}
	insertSession(t, source, "root", "shop")
	insertSession(t, source, "existing", "shop", child)
	_, err := source.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)

	d := testDB(t)
	insertSession(t, d, "root", "shop")
	insertSession(t, d, "existing", "shop", child)
	insertSession(t, d, "new", "shop", child)
	require.NoError(t, d.CopySessionMetadataFrom(ctx, path))
	require.NoError(t, d.RestoreSubagentProjects(ctx))
	_, err = d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: defaultMachine, PathPrefix: "/work", Project: "mapped", Enabled: true,
	})
	require.NoError(t, err)
	result, err := d.ApplyWorktreeProjectMappings(ctx, defaultMachine)
	require.NoError(t, err)
	assert.Zero(t, result.MatchedSessions)
	for _, id := range []string{"existing", "new"} {
		s, err := d.GetSessionFull(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, "billing", s.Project)
		assert.False(t, s.ProjectAssigned)
	}
	_, err = d.ClearSessionProjectAssignment(ctx, "root")
	require.NoError(t, err)
	result, err = d.ApplyWorktreeProjectMappings(ctx, defaultMachine)
	require.NoError(t, err)
	assert.Equal(t, 2, result.MatchedSessions)
}

func TestInheritedProjectReachesMirrors(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "root", "shop")
	seedSubagentSession(t, d, "child", "root", "billing", nil)
	_, err := d.getWriter().ExecContext(ctx, "UPDATE sessions SET created_at = '2024-01-01T00:00:00.000Z', local_modified_at = NULL")
	require.NoError(t, err)
	changed := func(since string) []string {
		t.Helper()
		sessions, err := d.ListSessionsForMirrorWindow(ctx, since, nil, nil)
		require.NoError(t, err)
		var ids []string
		for _, s := range sessions {
			assert.True(t, s.ProjectAssigned, s.ID)
			ids = append(ids, s.ID)
		}
		return ids
	}
	const pushed = "2025-01-01T00:00:00.000Z"
	require.Empty(t, changed(pushed))
	_, err = d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"root", "child"}, changed(pushed))
	snapshot, err := d.LoadSessionMirrorSnapshot(ctx, "child")
	require.NoError(t, err)
	assert.True(t, snapshot.Session.ProjectAssigned)

	_, err = d.getWriter().ExecContext(ctx, "UPDATE sessions SET local_modified_at = NULL")
	require.NoError(t, err)
	require.NoError(t, d.RestoreSubagentProjects(ctx))
	assert.Empty(t, changed(pushed), "an unchanged assignment must not be pushed again")
}

func TestResetSubagentAutomaticProjects(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "root", "shop")
	for _, id := range []string{"lib", "docs"} {
		insertSession(t, d, id, id, func(s *Session) {
			s.ParentSessionID = new("root")
			s.RelationshipType = "subagent"
			s.Machine = "local"
			s.Cwd = "/work/" + id
		})
	}
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	_, err = d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/work/docs", Project: "manuals", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(ctx, "docs"))
	_, err = d.ClearSessionProjectAssignment(ctx, "root")
	require.NoError(t, err)
	_, err = d.RestoreSession(ctx, "docs")
	require.NoError(t, err)
	assertSessionProject(t, d, "lib", "lib")
	assertSessionProject(t, d, "docs", "manuals")
	_, err = d.AssignSessionProject(ctx, "lib", "billing")
	require.NoError(t, err)
	_, err = d.ClearSessionProjectAssignment(ctx, "lib")
	require.NoError(t, err)
	assertSessionProject(t, d, "lib", "lib")
}

func TestSubagentSharedProjectEvidence(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "root", "shop")
	for _, id := range []string{"a", "b"} {
		insertSession(t, d, id, "shop", func(s *Session) {
			s.ParentSessionID = new("root")
			s.RelationshipType = "subagent"
			s.Machine = "local"
		})
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: id, Project: "shop", Machine: "local", RootPath: "/work/shop",
			GitRemote: "https://example.com/shop.git", ObservedAt: time.Now().UTC(),
		}))
	}
	_, err := d.getWriter().ExecContext(ctx, `
		CREATE TABLE rebuilds(project TEXT);
		CREATE TRIGGER count_rebuilds AFTER INSERT ON project_identity_observations
		WHEN NEW.root_path = '/work/shop' BEGIN INSERT INTO rebuilds VALUES (NEW.project); END;`)
	require.NoError(t, err)
	_, err = d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, "SELECT COUNT(*) FROM rebuilds WHERE project = 'billing'").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestSubagentProjectEvidenceAfterSync(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "root", "shop")
	child := Session{ID: "child", Machine: "local", Agent: "claude", Project: "shop", ParentSessionID: new("root"), RelationshipType: "subagent"}
	require.NoError(t, d.UpsertSession(ctx, child))
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	_, err = d.SaveLaunchedRuns(ctx, "root", []string{"late"}, nil)
	require.NoError(t, err)

	obs := export.ProjectIdentityObservation{
		SessionID: child.ID, Project: "shop", Machine: "local", RootPath: "/work/shop",
		GitRemote: "https://example.com/shop.git", ObservedAt: time.Now().UTC(),
	}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, child, obs, "shop"))
	obs.SessionID, obs.RootPath = "late", "/work/late"
	_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session:             Session{ID: "late", Machine: "local", Agent: "claude", Project: "shop"},
		IdentityObservation: obs,
	}})
	require.NoError(t, err)

	var shop, billing int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FILTER (WHERE project = 'shop'), COUNT(*) FILTER (WHERE project = 'billing')
		FROM project_identity_observations WHERE root_path IN ('/work/shop', '/work/late')`).Scan(&shop, &billing))
	assert.Zero(t, shop)
	assert.Equal(t, 2, billing)
}

func TestResetIgnoresTrashedSiblingFolder(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.jsonl")
	for _, id := range []string{"live", "trashed"} {
		insertSession(t, d, id, "shop", func(s *Session) {
			s.FilePath = &path
			if id == "trashed" {
				s.Cwd = "/work/docs"
			}
		})
	}
	require.NoError(t, d.SoftDeleteSession(ctx, "trashed"))
	_, err := d.AssignSessionProject(ctx, "live", "billing")
	require.NoError(t, err)
	_, err = d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: defaultMachine, PathPrefix: "/work/docs", Project: "manuals", Enabled: true,
	})
	require.NoError(t, err)
	_, err = d.ClearSessionProjectAssignment(ctx, "live")
	require.NoError(t, err)
	assertSessionProject(t, d, "live", "shop")
}

func TestInheritedProjectArchiveExcludesOlderWriters(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "root", "shop")
	seedSubagentSession(t, d, "child", "root", "shop", nil)
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	version, _, err := readUserVersion(ctx, d.getReader())
	require.NoError(t, err)
	assert.Greater(t, version, 249, "version 249 writers leave stale follower marks on independent moves")
}

func TestRebuildDetachedSubagentProjects(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "source.db")
	source := testDBAtPath(t, path, "source")
	t.Cleanup(func() { _ = source.Close() })
	insertSession(t, source, "root", "shop")
	insertSession(t, source, "worker", "shop")
	_, err := source.SetSessionExternalParent(ctx, "worker", "root")
	require.NoError(t, err)
	_, err = source.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	_, err = source.ClearSessionExternalParent(ctx, "worker")
	require.NoError(t, err)

	d := testDB(t)
	insertSession(t, d, "root", "shop")
	insertSession(t, d, "worker", "shop")
	seedSubagentSession(t, d, "new", "worker", "shop", nil)
	require.NoError(t, d.CopySessionMetadataFrom(ctx, path))
	require.NoError(t, d.RestoreSubagentProjects(ctx))
	assertSessionProject(t, d, "worker", "billing")
	assertSessionProject(t, d, "new", "billing")
}

func TestNewSubagentFolderEvidence(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	insertSession(t, d, "root", "shop")
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: "child", Machine: "local", Agent: "claude", Project: "shop", Cwd: "/work/shop/api",
			ParentSessionID: new("root"), RelationshipType: "subagent",
		},
		IdentityObservation: export.ProjectIdentityObservation{
			SessionID: "child", Project: "shop", Machine: "local", RootPath: "/work/shop",
			GitRemote: "https://example.com/shop.git", ObservedAt: time.Now().UTC(),
		},
	}})
	require.NoError(t, err)
	_, err = d.ClearSessionProjectAssignment(ctx, "root")
	require.NoError(t, err)
	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE project = 'billing' AND root_path = '/work/shop/api'`).Scan(&count))
	assert.Zero(t, count)
}

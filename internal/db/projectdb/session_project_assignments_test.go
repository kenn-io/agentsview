package projectdb

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestAssignSessionProjectOverridesSyncAndFolderRules(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, database.DB, "session-a", "temp_project", func(session *db.Session) {
		session.Machine = "host-a.example"
		session.Cwd = "/tmp/agent-run"
	})
	_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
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

	coretest.InsertSession(t, database.DB, "session-a", "temp_project", func(session *db.Session) {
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

	coretest.InsertSession(t, database.DB, "session-a", "temporary", func(session *db.Session) {
		session.Machine = "host-a.example"
		session.Cwd = "/work/project/run"
	})
	_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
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
	databaseCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	database := New(databaseCore)
	coretest.InsertSession(t, database.DB, "session-a", "automatic_project", func(session *db.Session) {
		session.Machine = "host-a.example"
	})
	_, err = database.AssignSessionProject(ctx, "session-a", "manual-project")
	require.NoError(t, err)
	require.NoError(t, database.Close())

	coretest.ExecRawSQLite(t, path,
		`ALTER TABLE session_project_assignments DROP COLUMN inherited; ALTER TABLE session_project_assignments DROP COLUMN original_project`)
	databaseReopened101, err := db.Open(ctx, path)
	require.NoError(t, err)
	database = New(databaseReopened101)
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

	coretest.InsertSession(t, database.DB, "assigned-reference", "temporary", func(session *db.Session) {
		session.Machine = "host-a.example"
		session.Cwd = "/work/project/run"
		session.FilePath = &sharedPath
	})
	coretest.InsertSession(t, database.DB, "empty-cwd-sibling", "temporary", func(session *db.Session) {
		session.Machine = "host-a.example"
		session.FilePath = &sharedPath
	})
	_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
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
	coretest.AssertSessionProject(t, database.DB, "assigned-reference", "assigned_project")
	coretest.AssertSessionProject(t, database.DB, "empty-cwd-sibling", "folder_project")
}

func TestAssignSessionProjectFollowsSubagents(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	child := func(id, parent string) {
		coretest.SeedSubagentSession(t, d.DB, id, parent, "shop", nil)
	}
	check := func(id, project string, assigned bool) {
		t.Helper()
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, project, s.Project, id)
		assert.Equal(t, assigned, s.ProjectAssigned, id)
	}
	coretest.InsertSession(t, d.DB, "root", "shop")
	child("trashed", "root")
	require.NoError(t, d.SoftDeleteSession(ctx, "trashed"))
	child("child", "root")
	child("nested", "child")
	coretest.InsertSession(t, d.DB, "fork", "shop", func(s *db.Session) {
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
	coretest.InsertSession(t, d.DB, "launched", "shop")
	_, err = d.SetSessionExternalParent(ctx, "launched", "root")
	require.NoError(t, err)
	check("launched", "billing", false)
	_, err = d.ClearSessionProjectAssignment(ctx, "child")
	require.ErrorIs(t, err, sql.ErrNoRows)
	check("fork", "shop", false)
	child("late", "root")
	check("late", "billing", false)
	coretest.InsertSession(t, d.DB, "linked", "shop")
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "root", Role: "assistant", Content: "delegate", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolName: "subagent", Category: "Task", SubagentSessionID: "linked"}},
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

func TestInheritedProjectReachesMirrors(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "root", "shop")
	coretest.SeedSubagentSession(t, d.DB, "child", "root", "billing", nil)
	_, err := d.Writer().ExecContext(ctx, "UPDATE sessions SET created_at = '2024-01-01T00:00:00.000Z', local_modified_at = NULL")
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

	_, err = d.Writer().ExecContext(ctx, "UPDATE sessions SET local_modified_at = NULL")
	require.NoError(t, err)
	require.NoError(t, d.RestoreSubagentProjects(ctx))
	assert.Empty(t, changed(pushed), "an unchanged assignment must not be pushed again")
}

func TestResetSubagentAutomaticProjects(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "root", "shop")
	for _, id := range []string{"lib", "docs"} {
		coretest.InsertSession(t, d.DB, id, id, func(s *db.Session) {
			s.ParentSessionID = new("root")
			s.RelationshipType = "subagent"
			s.Machine = "local"
			s.Cwd = "/work/" + id
		})
	}
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	_, err = d.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/work/docs", Project: "manuals", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(ctx, "docs"))
	_, err = d.ClearSessionProjectAssignment(ctx, "root")
	require.NoError(t, err)
	_, err = d.RestoreSession(ctx, "docs")
	require.NoError(t, err)
	coretest.AssertSessionProject(t, d.DB, "lib", "lib")
	coretest.AssertSessionProject(t, d.DB, "docs", "manuals")
	_, err = d.AssignSessionProject(ctx, "lib", "billing")
	require.NoError(t, err)
	_, err = d.ClearSessionProjectAssignment(ctx, "lib")
	require.NoError(t, err)
	coretest.AssertSessionProject(t, d.DB, "lib", "lib")
}

func TestSubagentSharedProjectEvidence(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "root", "shop")
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, "shop", func(s *db.Session) {
			s.ParentSessionID = new("root")
			s.RelationshipType = "subagent"
			s.Machine = "local"
		})
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: id, Project: "shop", Machine: "local", RootPath: "/work/shop",
			GitRemote: "https://example.com/shop.git", ObservedAt: time.Now().UTC(),
		}))
	}
	_, err := d.Writer().ExecContext(ctx, `
		CREATE TABLE rebuilds(project TEXT);
		CREATE TRIGGER count_rebuilds AFTER INSERT ON project_identity_observations
		WHEN NEW.root_path = '/work/shop' BEGIN INSERT INTO rebuilds VALUES (NEW.project); END;`)
	require.NoError(t, err)
	_, err = d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	var count int
	require.NoError(t, d.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM rebuilds WHERE project = 'billing'").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestSubagentProjectEvidenceAfterSync(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "root", "shop")
	child := db.Session{ID: "child", Machine: "local", Agent: "claude", Project: "shop", ParentSessionID: new("root"), RelationshipType: "subagent"}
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
	_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session:             db.Session{ID: "late", Machine: "local", Agent: "claude", Project: "shop"},
		IdentityObservation: obs,
	}})
	require.NoError(t, err)

	var shop, billing int
	require.NoError(t, d.Reader().QueryRowContext(ctx, `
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
		coretest.InsertSession(t, d.DB, id, "shop", func(s *db.Session) {
			s.FilePath = &path
			if id == "trashed" {
				s.Cwd = "/work/docs"
			}
		})
	}
	require.NoError(t, d.SoftDeleteSession(ctx, "trashed"))
	_, err := d.AssignSessionProject(ctx, "live", "billing")
	require.NoError(t, err)
	_, err = d.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: coretest.DefaultMachine, PathPrefix: "/work/docs", Project: "manuals", Enabled: true,
	})
	require.NoError(t, err)
	_, err = d.ClearSessionProjectAssignment(ctx, "live")
	require.NoError(t, err)
	coretest.AssertSessionProject(t, d.DB, "live", "shop")
}

func TestInheritedProjectArchiveExcludesOlderWriters(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "root", "shop")
	coretest.SeedSubagentSession(t, d.DB, "child", "root", "shop", nil)
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	version, _, err := db.ReadUserVersion(ctx, d.Reader())
	require.NoError(t, err)
	assert.Greater(t, version, 249, "version 249 writers leave stale follower marks on independent moves")
}

func TestNewSubagentFolderEvidence(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "root", "shop")
	_, err := d.AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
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
	require.NoError(t, d.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM project_identity_observations
		WHERE project = 'billing' AND root_path = '/work/shop/api'`).Scan(&count))
	assert.Zero(t, count)
}

package rebuilddb

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
)

func TestCopySessionMetadataFromPreservesSessionProjectAssignment(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := db.Open(ctx, sourcePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	coretest.InsertSession(t, source, "session-a", "temporary", func(session *db.Session) {
		session.Machine = "host-a.example"
	})
	require.NoError(t, source.UpsertProjectIdentityObservation(
		ctx, export.ProjectIdentityObservation{
			SessionID: "session-a", Project: "temporary", Machine: "host-a.example",
			RootPath: "/work/project", GitRemote: "https://example.com/repository.git",
			ObservedAt: time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC),
		},
	))
	_, err = projectdb.New(source).AssignSessionProject(ctx, "session-a", "target-project")
	require.NoError(t, err)

	destinationPath := filepath.Join(dir, "destination.db")
	destinationCore, err := db.Open(ctx, destinationPath)
	require.NoError(t, err)
	destination := New(destinationCore)
	t.Cleanup(func() { _ = destination.Close() })
	coretest.InsertSession(t, destination.DB, "session-a", "reparsed", func(session *db.Session) {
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
	coretest.AssertSessionProject(t, destination.DB, "session-a", "target_project")
	observations, err := destination.ListProjectIdentityObservations(
		ctx, []string{"reparsed", "target_project"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	assert.Equal(t, "target_project", observations[0].Project)

	coretest.InsertSession(t, destination.DB, "session-a", "reparsed")
	coretest.AssertSessionProject(t, destination.DB, "session-a", "target_project")
	cleared, err := projectdb.New(destination.DB).ClearSessionProjectAssignment(ctx, "session-a")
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
			source := coretest.OpenUnmanaged(t, sourcePath, "source")
			t.Cleanup(func() { _ = source.Close() })
			pagePath := filepath.Join(dir, "rollout-2026-09-25T12-00-00-"+page[len("codex:"):]+".jsonl")
			withSource := func(session *db.Session) {
				session.Agent, session.Machine = "codex", "host-a.example"
				session.FilePath, session.Cwd = &pagePath, "/work/project/run"
			}
			coretest.InsertSession(t, source, thread, "automatic_project", withSource)
			observation := export.ProjectIdentityObservation{
				SessionID: thread, Project: "automatic_project", Machine: "host-a.example",
				RootPath: "/work/project", GitRemote: "https://example.com/repository.git",
				ObservedAt: time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC),
			}
			require.NoError(t, source.UpsertProjectIdentityObservation(ctx, observation))
			_, err := projectdb.New(source).AssignSessionProject(ctx, thread, "saved_project")
			require.NoError(t, err)
			const created = "2026-09-25T12:00:00.000Z"
			const updated = "2026-09-26T12:00:00.000Z"
			_, err = source.Writer().Exec(ctx, `UPDATE session_project_assignments SET created_at=?, updated_at=? WHERE session_id=?`, created, updated, thread)
			require.NoError(t, err)
			if tc.trashed {
				require.NoError(t, source.SoftDeleteSession(ctx, thread))
			}
			_, err = source.Writer().Exec(ctx, "PRAGMA user_version=126")
			require.NoError(t, err)
			require.NoError(t, source.Close())

			destination := testDB(t)
			require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), sourcePath))
			_, err = destination.CopyTrashedDataFrom(t.Context(), sourcePath)
			require.NoError(t, err)
			if tc.headExists {
				coretest.InsertSession(t, destination.DB, thread, "head_project", func(session *db.Session) {
					session.Agent = "codex"
					session.FilePath = new(filepath.Join(dir, "rollout-2026-09-25T11-00-00-"+thread[len("codex:"):]+".jsonl"))
				})
			}
			if tc.reparsed {
				coretest.InsertSession(t, destination.DB, page, "reparsed_project", withSource)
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
			var assignment projectdb.SessionProjectAssignment
			require.NoError(t, destination.Reader().QueryRowContext(ctx, `
				SELECT session_id, project, original_project, created_at, updated_at
				FROM session_project_assignments WHERE session_id=?`, assignedID).Scan(
				&assignment.SessionID, &assignment.Project, &assignment.OriginalProject,
				&assignment.CreatedAt, &assignment.UpdatedAt,
			))
			assert.Equal(t, projectdb.SessionProjectAssignment{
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
			_, err = projectdb.New(destination.DB).RestoreSessionProjectsFromIdentitySnapshots(ctx)
			require.NoError(t, err)
			coretest.AssertSessionProject(t, destination.DB, page, "saved_project")
			coretest.InsertSession(t, destination.DB, page, "reparsed_project", withSource)
			_, err = projectdb.New(destination.DB).CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
				Machine: "host-a.example", PathPrefix: "/work/project",
				Project: "folder_project", Enabled: true,
			})
			require.NoError(t, err)
			applied, err := projectdb.New(destination.DB).ApplyWorktreeProjectMappings(ctx, "host-a.example")
			require.NoError(t, err)
			assert.Zero(t, applied.MatchedSessions)
			coretest.AssertSessionProject(t, destination.DB, page, "saved_project")
		})
	}
}

func TestRebuildSubagentProjects(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "source.db")
	source := coretest.OpenUnmanaged(t, path, "source")
	t.Cleanup(func() { _ = source.Close() })
	child := func(s *db.Session) {
		s.ParentSessionID = new("root")
		s.RelationshipType = "subagent"
		s.Cwd = "/work/shop"
	}
	coretest.InsertSession(t, source, "root", "shop")
	coretest.InsertSession(t, source, "existing", "shop", child)
	_, err := projectdb.New(source).AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)

	d := testDB(t)
	coretest.InsertSession(t, d.DB, "root", "shop")
	coretest.InsertSession(t, d.DB, "existing", "shop", child)
	coretest.InsertSession(t, d.DB, "new", "shop", child)
	require.NoError(t, d.CopySessionMetadataFrom(ctx, path))
	require.NoError(t, projectdb.New(d.DB).RestoreSubagentProjects(ctx))
	_, err = projectdb.New(d.DB).CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: coretest.DefaultMachine, PathPrefix: "/work", Project: "mapped", Enabled: true,
	})
	require.NoError(t, err)
	result, err := projectdb.New(d.DB).ApplyWorktreeProjectMappings(ctx, coretest.DefaultMachine)
	require.NoError(t, err)
	assert.Zero(t, result.MatchedSessions)
	for _, id := range []string{"existing", "new"} {
		s, err := d.GetSessionFull(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, "billing", s.Project)
		assert.False(t, s.ProjectAssigned)
	}
	_, err = projectdb.New(d.DB).ClearSessionProjectAssignment(ctx, "root")
	require.NoError(t, err)
	result, err = projectdb.New(d.DB).ApplyWorktreeProjectMappings(ctx, coretest.DefaultMachine)
	require.NoError(t, err)
	assert.Equal(t, 2, result.MatchedSessions)
}

func TestRebuildDetachedSubagentProjects(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "source.db")
	source := coretest.OpenUnmanaged(t, path, "source")
	t.Cleanup(func() { _ = source.Close() })
	coretest.InsertSession(t, source, "root", "shop")
	coretest.InsertSession(t, source, "worker", "shop")
	_, err := source.SetSessionExternalParent(ctx, "worker", "root")
	require.NoError(t, err)
	_, err = projectdb.New(source).AssignSessionProject(ctx, "root", "billing")
	require.NoError(t, err)
	_, err = source.ClearSessionExternalParent(ctx, "worker")
	require.NoError(t, err)

	d := testDB(t)
	coretest.InsertSession(t, d.DB, "root", "shop")
	coretest.InsertSession(t, d.DB, "worker", "shop")
	coretest.SeedSubagentSession(t, d.DB, "new", "worker", "shop", nil)
	require.NoError(t, d.CopySessionMetadataFrom(ctx, path))
	require.NoError(t, projectdb.New(d.DB).RestoreSubagentProjects(ctx))
	coretest.AssertSessionProject(t, d.DB, "worker", "billing")
	coretest.AssertSessionProject(t, d.DB, "new", "billing")
}

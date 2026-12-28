package rebuilddb

import (
	"database/sql"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestRepositoryProjectRepairPreservesContentAndRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	d := coretest.OpenUnmanaged(t, sourcePath, "source")
	t.Cleanup(func() { _ = d.Close() })
	s, obs := coretest.RepositorySession("old", "pr123", "https://example.com/team/sample.git")
	require.NoError(t, projectdb.New(d).UpsertSessionWithProjectIdentity(ctx, s, obs, s.Project))
	// An archive written by the old importer retained the parser label.
	require.NoError(t, d.UpsertSession(ctx, s))
	legacyObs := obs
	legacyObs.SourceRecorded = false
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, legacyObs))
	stale, err := d.ListProjectIdentityObservations(ctx, []string{"pr123"})
	require.NoError(t, err)
	require.Len(t, stale, 1, "seed an actual stale aggregate for repair to remove")
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: s.ID, Ordinal: 0, Role: "user", Content: "Keep this transcript."}}))
	before, err := d.GetAllMessages(ctx, s.ID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	preview, err := projectdb.New(d).PreviewRepositoryProjects(ctx, "pr123")
	require.NoError(t, err)
	require.Equal(t, 1, preview.Sessions)
	require.Len(t, preview.Changes, 1)
	assert.Equal(t, "sample", preview.Changes[0].To)
	got, err := d.GetSessionFull(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, "pr123", got.Project, "preview is read-only")
	applied, err := projectdb.New(d).RepairRepositoryProjects(ctx, "pr123")
	require.NoError(t, err)
	assert.Equal(t, preview, applied)
	after, err := d.GetAllMessages(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, before, after, "metadata repair preserves content and message IDs")
	preview, err = projectdb.New(d).PreviewRepositoryProjects(ctx, "")
	require.NoError(t, err)
	assert.Zero(t, preview.Sessions)
	observations, err := d.ListProjectIdentityObservations(ctx, []string{"pr123"})
	require.NoError(t, err)
	assert.Empty(t, observations, "remove stale effective-project observations")
	require.NoError(t, d.Close())

	rebuilt := testDB(t)
	require.NoError(t, projectdb.New(rebuilt.DB).UpsertSessionWithProjectIdentity(ctx, s, obs, s.Project))
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), sourcePath))
	_, err = projectdb.New(rebuilt.DB).RestoreSessionProjectsFromIdentitySnapshots(ctx)
	require.NoError(t, err)
	got, err = rebuilt.GetSessionFull(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, "sample", got.Project)
	snapshots, err := projectdb.New(rebuilt.DB).ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
	require.NoError(t, err)
	assert.Equal(t, "pr123", snapshots[s.ID].Project)
}

func TestRepositoryProjectPreviewAndRebuildOfOlderArchive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sourcePath := filepath.Join(t.TempDir(), "old.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "old")
	t.Cleanup(func() { _ = source.Close() })
	main, mainObs := coretest.RepositorySession("main", "sample", "https://example.com/team/sample-dev.git")
	mainObs.RepositoryPath = main.Cwd
	mainObs.WorktreeRelationship = export.WorktreeMain
	require.NoError(t, projectdb.New(source).UpsertSessionWithProjectIdentity(ctx, main, mainObs, main.Project))
	s, obs := coretest.RepositorySession("old", "pr123", "https://example.com/team/sample-dev.git")
	require.NoError(t, projectdb.New(source).UpsertSessionWithProjectIdentity(ctx, s, obs, s.Project))
	require.NoError(t, source.UpsertSession(ctx, s))
	// Released archives have source snapshots but no automatic naming table.
	require.NoError(t, source.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DROP TABLE repository_project_names")
		return err
	}))
	require.NoError(t, source.Close())
	reader, err := db.OpenReadOnly(ctx, sourcePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	preview, err := projectdb.New(reader).PreviewRepositoryProjects(ctx, "")
	require.NoError(t, err)
	require.Len(t, preview.Changes, 1)
	assert.Equal(t, "sample", preview.Changes[0].To)
	require.NoError(t, reader.Close())

	rebuilt := testDB(t)
	// The first reparsed file cannot see the original checkout alias yet.
	require.NoError(t, projectdb.New(rebuilt.DB).UpsertSessionWithProjectIdentity(ctx, s, obs, s.Project))
	provisional, err := rebuilt.GetSessionFull(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, "sample_dev", provisional.Project)
	require.NoError(t, projectdb.New(rebuilt.DB).UpsertSessionWithProjectIdentity(ctx, main, mainObs, main.Project))
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), sourcePath))
	_, err = projectdb.New(rebuilt.DB).RestoreSessionProjectsFromIdentitySnapshots(ctx)
	require.NoError(t, err)
	got, err := rebuilt.GetSessionFull(ctx, s.ID)
	require.NoError(t, err)
	assert.Equal(t, "sample", got.Project, "complete historical evidence must replace provisional names")
}

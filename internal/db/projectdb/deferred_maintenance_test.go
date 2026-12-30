package projectdb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestRepositoryProjectRepairDoesNotQueueFullMaintenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	dCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := New(dCore)
	main, mainObs := coretest.RepositorySession("main", "sample", "https://example.com/team/sample.git")
	mainObs.RepositoryPath = main.Cwd
	mainObs.WorktreeRelationship = export.WorktreeMain
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, main, mainObs, main.Project))
	old, oldObs := coretest.RepositorySession("old", "pr123", "https://example.com/team/sample.git")
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, old, oldObs, old.Project))
	require.NoError(t, d.UpsertSession(ctx, old))
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM stats WHERE key = 'repository_projects_repaired'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	daemon, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	got, err := daemon.GetSessionFull(ctx, "old")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "sample", got.Project)
	var done bool
	require.NoError(t, daemon.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats WHERE key = 'repository_projects_repaired' AND value = 1)`).Scan(&done))
	assert.True(t, done)
	require.NoError(t, daemon.Close())
}

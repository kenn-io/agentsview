package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestPendingLauncherReplay(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	job := launchParentJob(dir, database, nil, nil)
	require.NoError(t, job.Run(t.Context()))
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	require.NoError(t, job.Run(t.Context()))
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:child"))
	assert.ErrorIs(t, err, os.ErrNotExist)

	_, err = database.SetSessionExternalParent(t.Context(), "codex:existing", "claude:chosen")
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(dir, "codex:existing", "claude:old"))
	require.NoError(t, savePendingLaunch(dir, "codex:cycle", "codex:cycle"))
	require.NoError(t, savePendingLaunch(dir, "codex:expired", "claude:old"))
	expired := service.PendingLauncherPath(dir, "codex:expired")
	old := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(expired, old, old))
	bad := service.PendingLauncherPath(dir, "codex:bad")
	require.NoError(t, os.WriteFile(bad, []byte("{"), 0o600))
	require.NoError(t, job.Run(t.Context()))
	link, err = database.GetSessionExternalParent(t.Context(), "codex:existing")
	require.NoError(t, err)
	assert.Equal(t, "claude:chosen", link.ParentSessionID)
	for _, id := range []string{"codex:existing", "codex:cycle", "codex:expired", "codex:bad"} {
		_, err := os.Stat(service.PendingLauncherPath(dir, id))
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	_, err = database.GetSessionExternalParent(t.Context(), "codex:expired")
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

func TestPendingLauncherReplayLiteralDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agents[work]")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
}

func TestPendingLauncherEditCancels(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
	for _, parent := range []string{"claude:chosen", ""} {
		require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:old"))
		_, err := backend.SetSessionParent(t.Context(), "codex:child", parent)
		require.NoError(t, err)
		_, err = os.Stat(service.PendingLauncherPath(dir, "codex:child"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestPendingLauncherClosedWriter(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	job := launchParentJob(dir, database, nil, nil)
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	require.NoError(t, database.CloseWriter())
	require.NoError(t, job.Run(t.Context()))
	_, err := os.Stat(service.PendingLauncherPath(dir, "codex:child"))
	require.NoError(t, err)
	require.NoError(t, database.ReopenWriter())
	require.NoError(t, job.Run(t.Context()))
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
}

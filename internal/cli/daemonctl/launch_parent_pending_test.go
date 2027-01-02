package daemonctl

import (
	"bytes"
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestPendingLauncherReplay(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	dbtest.SeedSession(t, database, "codex:child", "project")
	dbtest.SeedSession(t, database, "claude:parent", "project")
	emitter := &clitest.ScopedEmitter{Scopes: make(chan string, 4)}
	job := LaunchParentJob(dir, database, emitter, nil)
	require.NoError(t, SavePendingLaunch(dir, "codex:child", "claude:parent", time.Now()))
	require.NoError(t, job.Run(t.Context()))
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
	require.Len(t, emitter.Scopes, 1)
	assert.Equal(t, "sessions", <-emitter.Scopes)
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:child"))
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = database.SetSessionExternalParent(t.Context(), "codex:existing", "claude:chosen")
	require.NoError(t, err)
	require.NoError(t, SavePendingLaunch(dir, "codex:existing", "claude:old", time.Now()))
	_, err = database.SetSessionExternalParent(t.Context(), "claude:parent", "codex:cycle")
	require.NoError(t, err)
	require.NoError(t, SavePendingLaunch(dir, "codex:cycle", "claude:parent", time.Now()))
	require.NoError(t, SavePendingLaunch(dir, "codex:expired", "claude:old", time.Now().Add(-8*24*time.Hour)))
	expired := service.PendingLauncherPath(dir, "codex:expired")
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	require.NoError(t, job.Run(t.Context()))
	assert.Contains(t, output.String(), "discarding expired launcher link "+strconv.Quote(expired))
	assert.Empty(t, emitter.Scopes)
	link, err = database.GetSessionExternalParent(t.Context(), "codex:existing")
	require.NoError(t, err)
	assert.Equal(t, "claude:chosen", link.ParentSessionID)
	for _, id := range []string{"codex:existing", "codex:cycle", "codex:expired"} {
		_, err := os.Stat(service.PendingLauncherPath(dir, id))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	_, err = database.GetSessionExternalParent(t.Context(), "codex:expired")
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.NoError(t, SavePendingLaunch(dir, "codex:closed", "claude:parent", time.Now()))
	require.NoError(t, database.CloseWriter())
	require.NoError(t, job.Run(t.Context()))
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:closed"))
	require.NoError(t, err)
	require.NoError(t, database.ReopenWriter())
	require.NoError(t, job.Run(t.Context()))
	link, err = database.GetSessionExternalParent(t.Context(), "codex:closed")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)

	backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
	started := time.Now()
	_, err = backend.SetSessionParent(t.Context(), "codex:child", "")
	require.NoError(t, err)
	require.NoError(t, SavePendingLaunch(dir, "codex:child", "claude:launcher", started))
	require.NoError(t, job.Run(t.Context()))
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:child"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = database.GetSessionExternalParent(t.Context(), "codex:child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

func TestPendingLauncherReplaysOnDirectWrite(t *testing.T) {
	runtimetest.IsolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	require.NoError(t, SavePendingLaunch(cfg.DataDir, "codex:child", "claude:parent", time.Now()))
	database, lock, err := OpenWriteDB(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { CloseWriteDB(database, lock) })
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
}

func TestPendingLauncherKeepsOldEditMarker(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	path := service.PendingLauncherEditPath(dir, "codex:child")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	old := time.Now().Add(-2 * service.PendingLauncherLifetime)
	require.NoError(t, os.WriteFile(path, []byte(old.UTC().Format(time.RFC3339Nano)), 0o600))
	require.NoError(t, os.Chtimes(path, old, old))
	require.NoError(t, SavePendingLaunch(dir, "codex:child", "claude:parent", time.Now()))

	require.NoError(t, LaunchParentJob(dir, database, nil, nil).Run(t.Context()))
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
	_, err = os.Stat(path)
	assert.NoError(t, err, "an edit marker must outlive queued links so T3 cannot restore a cleared link")
}

package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func savePendingLaunch(dataDir, child, parent string) error {
	return savePendingLaunchStarted(dataDir, child, parent, time.Now())
}

func TestPendingLauncherReplay(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	job := launchParentJob(dir, database, nil, nil)
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	require.NoError(t, job.Run(t.Context()))
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:child"))
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = database.SetSessionExternalParent(t.Context(), "codex:existing", "claude:chosen")
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(dir, "codex:existing", "claude:old"))
	_, err = database.SetSessionExternalParent(t.Context(), "claude:parent", "codex:cycle")
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(dir, "codex:cycle", "claude:parent"))
	old := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, savePendingLaunchStarted(dir, "codex:expired", "claude:old", old))
	expired := service.PendingLauncherPath(dir, "codex:expired")
	// A user may manually edit a pending file into invalid JSON.
	bad := service.PendingLauncherPath(dir, "codex:bad")
	require.NoError(t, os.WriteFile(bad, []byte("{"), 0o600))
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	require.NoError(t, job.Run(t.Context()))
	assert.Contains(t, output.String(), "discarding expired launcher link "+strconv.Quote(expired))
	assert.Contains(t, output.String(), "discarding invalid launcher link "+strconv.Quote(bad))
	link, err = database.GetSessionExternalParent(t.Context(), "codex:existing")
	require.NoError(t, err)
	assert.Equal(t, "claude:chosen", link.ParentSessionID)
	for _, id := range []string{"codex:existing", "codex:cycle", "codex:expired", "codex:bad"} {
		_, err := os.Stat(service.PendingLauncherPath(dir, id))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	_, err = database.GetSessionExternalParent(t.Context(), "codex:expired")
	assert.ErrorIs(t, err, sql.ErrNoRows)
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

func TestPendingLauncherPreservesUnknownVersion(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	path := service.PendingLauncherPath(dir, "codex:child")
	require.NoError(t, os.WriteFile(path, []byte(`{"version":2,"session_id":"codex:child","parent_session_id":{"id":"claude:parent"}}`), 0o600))
	require.ErrorContains(t, launchParentJob(dir, database, nil, nil).Run(t.Context()), "unsupported launcher link version")
	_, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = os.Stat(path)
	require.NoError(t, err)
	old := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))
	require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	_, err = os.Stat(path)
	assert.True(t, os.IsNotExist(err))
}

func TestPendingLauncherReplaysOnDirectWrite(t *testing.T) {
	isolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(cfg.DataDir, "codex:child", "claude:parent"))
	database, lock, err := openWriteDB(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { closeWriteDB(database, lock) })
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
}

func TestPendingLauncherNoSyncEmitsSessionEvent(t *testing.T) {
	previous := launchParentPollInterval
	launchParentPollInterval = time.Second
	t.Cleanup(func() { launchParentPollInterval = previous })
	isolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.NoSync = true
	cfg.EventsCoalesceInterval = 0
	database, err := db.Open(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "codex:child", Agent: "codex", Project: "project"}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "claude:parent", Agent: "claude", Project: "project"}))
	require.NoError(t, database.Close())
	base := startRestartServe(t, cfg, serveOptions{})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	require.True(t, scanner.Scan())
	require.Contains(t, scanner.Text(), "events_ready")
	require.NoError(t, savePendingLaunch(cfg.DataDir, "codex:child", "claude:parent"))

	found := false
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), `"scope":"sessions"`) {
			found = true
			break
		}
	}
	assert.True(t, found, "replaying a link should notify open views: %v", scanner.Err())
}

func TestPendingLauncherSaveWhileReplayWaitsForArchive(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, savePendingLaunch(dir, "codex:first", "claude:parent"))
	locked := make(chan struct{})
	release := make(chan struct{})
	swapDone := make(chan error, 1)
	go func() {
		swapDone <- database.WithArchiveSwap(t.Context(), func(*db.ArchiveSwap) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	replayed := make(chan error, 1)
	t.Cleanup(func() {
		close(release)
		assert.NoError(t, <-swapDone)
		assert.NoError(t, <-replayed)
	})
	go func() {
		replayed <- replayPendingLaunch(context.WithoutCancel(t.Context()), service.PendingLauncherPath(dir, "codex:first"), database, nil)
	}()
	select {
	case err := <-replayed:
		replayed <- err
		require.FailNow(t, "replay returned while archive was locked", "%v", err)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: replay must wait for the locked archive.
	}
	err := errIfSaveFails(dir, nil, "codex:second", "claude:parent", time.Now(), nil)
	require.NoError(t, err)
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:second"))
	require.NoError(t, err)
}

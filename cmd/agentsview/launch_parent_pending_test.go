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
	"runtime"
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
	dir := filepath.Join(t.TempDir(), "agents[work]")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	job := launchParentJob(dir, database, nil, nil)
	edit := service.PendingLauncherEditPath(dir, "codex:old-edit")
	require.NoError(t, os.MkdirAll(filepath.Dir(edit), 0o700))
	require.NoError(t, os.WriteFile(edit, []byte("old"), 0o600))
	oldEdit := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(edit, oldEdit, oldEdit))
	require.NoError(t, job.Run(t.Context()))
	_, err := os.Stat(edit)
	assert.ErrorIs(t, err, os.ErrNotExist)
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
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	_, err = database.GetSessionExternalParent(t.Context(), "codex:expired")
	assert.ErrorIs(t, err, sql.ErrNoRows)
	t.Run("expired unreadable file", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("file permissions do not prevent reads")
		}
		require.NoError(t, savePendingLaunch(dir, "codex:unreadable", "claude:parent"))
		path := service.PendingLauncherPath(dir, "codex:unreadable")
		require.NoError(t, os.Chtimes(path, old, old))
		require.NoError(t, os.Chmod(path, 0))
		require.NoError(t, job.Run(t.Context()))
		_, err := os.Stat(path)
		assert.ErrorIs(t, err, os.ErrNotExist)
		assert.Contains(t, output.String(), "discarding expired launcher link "+strconv.Quote(path))
	})
}

func TestPendingLauncherClosedWriter(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	job := launchParentJob(dir, database, nil, nil)
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	require.NoError(t, database.CloseWriter())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- job.Run(ctx) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second): //nolint:kennlint // deadlinetest: replay must not wait for the closed writer
		cancel()
		<-done
		t.Fatal("replay waited for the closed writer")
	}
	cancel()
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
	assert.ErrorContains(t, launchParentJob(dir, database, nil, nil).Run(t.Context()), "unsupported launcher link version")
	_, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
	_, err = os.Stat(path)
	assert.NoError(t, err)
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

func TestPendingLauncherEditWithUnremovableFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not prevent removal")
	}
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	pendingDir := filepath.Dir(service.PendingLauncherPath(dir, "codex:child"))
	require.NoError(t, os.Chmod(pendingDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(pendingDir, 0o700) })
	backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
	_, err := backend.SetSessionParent(t.Context(), "codex:child", "")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(pendingDir, 0o700))
	require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	_, err = database.GetSessionExternalParent(t.Context(), "codex:child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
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
	path := service.PendingLauncherPath(cfg.DataDir, "codex:child")
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}, 10*time.Second, time.Second, "daemon should replay the link")
	database, err = db.OpenReadOnly(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
	found := false
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), `"scope":"sessions"`) {
			found = true
			break
		}
	}
	assert.True(t, found, "replaying a link should notify open views: %v", scanner.Err())
}

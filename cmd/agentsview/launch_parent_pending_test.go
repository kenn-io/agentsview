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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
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
	require.NoError(t, savePendingLaunch(dir, "", "claude:parent"))
	require.NoError(t, savePendingLaunch(dir, "codex:no-parent", ""))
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
	for _, id := range []string{"codex:existing", "codex:cycle", "", "codex:no-parent", "codex:expired", "codex:bad"} {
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

func TestPendingLauncherDoesNotWaitForWriter(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:old"))
	require.NoError(t, database.CloseWriter())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- launchParentJob(dir, database, nil, nil).Run(ctx) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second): //nolint:kennlint // deadlinetest: replay must not wait for the closed writer
		cancel()
		<-done
		t.Fatal("replay waited for the closed writer")
	}
	cancel()
	require.NoError(t, database.ReopenWriter())
	backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
	_, err := backend.SetSessionParent(t.Context(), "codex:child", "")
	require.NoError(t, err)
	require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	_, err = database.GetSessionExternalParent(t.Context(), "codex:child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

func TestPendingLauncherLongEditID(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "pending-launcher-links"), 0o700))
	backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
	_, err := backend.SetSessionParent(t.Context(), strings.Repeat("a", 260), "parent")
	require.NoError(t, err)
}

func TestPendingLauncherDiscardLog(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, savePendingLaunch(dir, "codex:expired", "parent"))
	path := service.PendingLauncherPath(dir, "codex:expired")
	old := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))
	bad := service.PendingLauncherPath(dir, "codex:bad")
	require.NoError(t, os.WriteFile(bad, []byte("{"), 0o600))
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	assert.Contains(t, output.String(), "expired")
	assert.Contains(t, output.String(), bad)
	assert.Contains(t, output.String(), "invalid")
}

func TestPendingLauncherExpiresUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	path := service.PendingLauncherPath(dir, "codex:child")
	old := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))
	require.NoError(t, os.Chmod(path, 0))
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	_, err := os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, output.String(), path)
	assert.Contains(t, output.String(), "expired")
}

func TestPendingLauncherEditWaitHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{})
	backend := service.NewDirectBackend(database, engine).(service.SessionAnnotator)
	require.NoError(t, database.CloseWriter())
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	waiting := make(chan struct{})
	ctx = db.WithWriterWaitNotice(ctx, func() { close(waiting) })
	go func() { _, err := backend.SetSessionParent(ctx, "first", "parent"); first <- err }()
	<-waiting
	secondCtx, secondCancel := context.WithCancel(t.Context())
	secondCancel()
	second := make(chan error, 1)
	go func() { _, err := backend.SetSessionParent(secondCtx, "second", "parent"); second <- err }()
	select {
	case err := <-second:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second): //nolint:kennlint // deadlinetest: canceled edit must not wait behind the first request
		cancel()
		<-first
		<-second
		t.Fatal("canceled edit waited behind another request")
	}
	cancel()
	<-first
	require.NoError(t, database.ReopenWriter())
}

func TestPendingLauncherExpiresDuringWriterHandoff(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	job := launchParentJob(dir, database, nil, nil)
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	path := service.PendingLauncherPath(dir, "codex:child")
	require.NoError(t, database.CloseWriter())
	require.NoError(t, job.Run(t.Context()))
	old := time.Now().Add(-8 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))
	require.NoError(t, database.ReopenWriter())
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	require.NoError(t, job.Run(t.Context()))
	_, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, output.String(), path)
	assert.Contains(t, output.String(), "expired")
}

func TestPendingLauncherNoSyncEmitsSessionEvent(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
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
	}, 70*time.Second, time.Second, "daemon should replay the link")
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

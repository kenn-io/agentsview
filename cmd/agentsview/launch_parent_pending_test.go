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

func TestPendingLauncherReplay(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	job := launchParentJob(dir, database, nil, nil)
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent", time.Now()))
	require.NoError(t, job.Run(t.Context()))
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:child"))
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = database.SetSessionExternalParent(t.Context(), "codex:existing", "claude:chosen")
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(dir, "codex:existing", "claude:old", time.Now()))
	_, err = database.SetSessionExternalParent(t.Context(), "claude:parent", "codex:cycle")
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(dir, "codex:cycle", "claude:parent", time.Now()))
	require.NoError(t, savePendingLaunch(dir, "codex:expired", "claude:old", time.Now().Add(-8*24*time.Hour)))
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
	require.ErrorIs(t, err, sql.ErrNoRows)
	require.NoError(t, savePendingLaunch(dir, "codex:closed", "claude:parent", time.Now()))
	require.NoError(t, database.CloseWriter())
	require.NoError(t, job.Run(t.Context()))
	_, err = os.Stat(service.PendingLauncherPath(dir, "codex:closed"))
	require.NoError(t, err)
	require.NoError(t, database.ReopenWriter())
	require.NoError(t, job.Run(t.Context()))
	link, err = database.GetSessionExternalParent(t.Context(), "codex:closed")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
}

func TestPendingLauncherReplaysOnDirectWrite(t *testing.T) {
	isolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(cfg.DataDir, "codex:child", "claude:parent", time.Now()))
	database, lock, err := openWriteDB(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { closeWriteDB(database, lock) })
	link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
	require.NoError(t, err)
	assert.Equal(t, "claude:parent", link.ParentSessionID)
}

func TestPendingLauncherNoSyncEmitsSessionEvent(t *testing.T) {
	previous := launchParentPollInterval
	launchParentPollInterval = time.Millisecond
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
	require.NoError(t, savePendingLaunch(cfg.DataDir, "codex:child", "claude:parent", time.Now()))

	found := false
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), `"scope":"sessions"`) {
			found = true
			break
		}
	}
	assert.True(t, found, "replaying a link should notify open views: %v", scanner.Err())
}

// TestPendingLauncherReplayKeepsLaterEdit covers a link the hook saved just
// after a parent edit that started later than the hook.
func TestPendingLauncherReplayKeepsLaterEdit(t *testing.T) {
	for _, parent := range []string{"claude:chosen", ""} {
		t.Run(parent, func(t *testing.T) {
			dir := t.TempDir()
			database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
			backend := service.NewDirectBackend(database, nil).(service.SessionAnnotator)
			started := time.Now()
			_, err := backend.SetSessionParent(t.Context(), "codex:child", parent)
			require.NoError(t, err)
			require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:launcher", started))
			require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
			_, err = os.Stat(service.PendingLauncherPath(dir, "codex:child"))
			require.ErrorIs(t, err, os.ErrNotExist)
			link, err := database.GetSessionExternalParent(t.Context(), "codex:child")
			if parent == "" {
				assert.ErrorIs(t, err, sql.ErrNoRows)
			} else {
				require.NoError(t, err)
				assert.Equal(t, parent, link.ParentSessionID)
			}
		})
	}
}

func TestPendingLauncherCleanupKeepsFreshEdit(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	path := service.PendingLauncherEditPath(dir, "codex:child")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
	old := time.Now().Add(-2 * service.PendingLauncherLifetime)
	require.NoError(t, os.Chtimes(path, old, old))

	locked := make(chan struct{})
	release := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- database.WithSessionParentWriter(t.Context(), func(*db.SessionParentWriter) error {
			close(locked)
			<-release
			return os.WriteFile(path, []byte("fresh"), 0o600)
		})
	}()
	<-locked
	jobDone := make(chan error, 1)
	go func() { jobDone <- launchParentJob(dir, database, nil, nil).Run(t.Context()) }()
	select {
	case err := <-jobDone:
		close(release)
		<-writerDone
		require.FailNow(t, "cleanup ran while the archive writer was held", "%v", err)
	case <-time.After(time.Second): //nolint:kennlint // deadlinetest: verify cleanup waits for the held writer
	}
	close(release)
	require.NoError(t, <-writerDone)
	require.NoError(t, <-jobDone)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "fresh", string(data))
	require.NoError(t, os.Chtimes(path, old, old))
	require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

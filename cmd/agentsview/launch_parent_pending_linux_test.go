package main

import (
	"bytes"
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"golang.org/x/sys/unix"
)

func TestPendingLauncherExpiresDuringArchiveSwap(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	path := service.PendingLauncherPath(dir, "codex:child")
	now := time.Now()
	expires := now.Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, now, expires.Add(-7*24*time.Hour)))
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, unix.Close(fd)) })
	_, err = unix.InotifyAddWatch(fd, path, unix.IN_ACCESS)
	require.NoError(t, err)
	locked := make(chan struct{})
	release := make(chan struct{})
	swapped := make(chan error, 1)
	go func() {
		swapped <- database.WithArchiveSwap(t.Context(), func(*db.ArchiveSwap) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	done := make(chan error, 1)
	go func() { done <- launchParentJob(dir, database, nil, nil).Run(t.Context()) }()
	read := assert.Eventually(t, func() bool {
		var events [4096]byte
		n, err := unix.Read(fd, events[:])
		return err == nil && n > 0
	}, 10*time.Second, 50*time.Millisecond) //nolint:kennlint // deadlinetest: wait for replay to read the file while the swap holds the archive
	if read {
		<-time.After(time.Until(expires) + time.Second)
	}
	close(release)
	require.NoError(t, <-swapped)
	require.NoError(t, <-done)
	_, err = database.GetSessionExternalParent(t.Context(), "codex:child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, output.String(), "expired")
}

func TestPendingLauncherExpiresDuringBlockedWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	database := dbtest.OpenTestDBAt(t, path)
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, raw.Close()) })
	conn, err := raw.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	require.NoError(t, savePendingLaunch(dir, "codex:child", "claude:parent"))
	pending := service.PendingLauncherPath(dir, "codex:child")
	expires := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(pending, time.Now(), expires.Add(-7*24*time.Hour)))
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, unix.Close(fd)) })
	_, err = unix.InotifyAddWatch(fd, pending, unix.IN_ACCESS)
	require.NoError(t, err)
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	done := make(chan error, 1)
	go func() { done <- launchParentJob(dir, database, nil, nil).Run(t.Context()) }()
	read := assert.Eventually(t, func() bool {
		var events [4096]byte
		n, err := unix.Read(fd, events[:])
		return err == nil && n > 0
	}, 10*time.Second, 50*time.Millisecond) //nolint:kennlint // deadlinetest: wait for replay to read the pending link
	if read {
		<-time.After(time.Until(expires) + time.Second)
	}
	_, err = conn.ExecContext(t.Context(), "ROLLBACK")
	require.NoError(t, err)
	if err := <-done; err != nil {
		assert.ErrorContains(t, err, "database is locked")
		require.NoError(t, launchParentJob(dir, database, nil, nil).Run(t.Context()))
	}
	_, err = database.GetSessionExternalParent(t.Context(), "codex:child")
	assert.ErrorIs(t, err, sql.ErrNoRows)
	_, err = os.Stat(pending)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, output.String(), "expired")
}

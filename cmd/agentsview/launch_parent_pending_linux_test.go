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

func TestPendingLauncherExpiresDuringArchiveWrite(t *testing.T) {
	for _, mode := range []string{"archive swap", "blocked write"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "sessions.db")
			database := dbtest.OpenTestDBAt(t, dbPath)
			var release func()
			if mode == "archive swap" {
				locked := make(chan struct{})
				unblock := make(chan struct{})
				swapped := make(chan error, 1)
				go func() {
					swapped <- database.WithArchiveSwap(t.Context(), func(*db.ArchiveSwap) error {
						close(locked)
						<-unblock
						return nil
					})
				}()
				<-locked
				release = func() { close(unblock); require.NoError(t, <-swapped) }
			} else {
				locked := make(chan struct{})
				unblock := make(chan struct{})
				written := make(chan error, 1)
				go func() {
					written <- database.Update(t.Context(), func(*sql.Tx) error {
						close(locked)
						<-unblock
						return nil
					})
				}()
				<-locked
				release = func() { close(unblock); require.NoError(t, <-written) }
			}
			expires := time.Now().Add(2 * time.Second)
			require.NoError(t, savePendingLaunchStarted(dir, "codex:child", "claude:parent", expires.Add(-7*24*time.Hour)))
			path := service.PendingLauncherPath(dir, "codex:child")
			require.NoError(t, os.Chtimes(path, time.Now(), expires.Add(-7*24*time.Hour)))
			fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, unix.Close(fd)) })
			_, err = unix.InotifyAddWatch(fd, path, unix.IN_ACCESS)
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
			release()
			require.NoError(t, <-done)
			_, err = database.GetSessionExternalParent(t.Context(), "codex:child")
			assert.ErrorIs(t, err, sql.ErrNoRows)
			_, err = os.Stat(path)
			assert.ErrorIs(t, err, os.ErrNotExist)
			assert.Contains(t, output.String(), "expired")
		})
	}
}

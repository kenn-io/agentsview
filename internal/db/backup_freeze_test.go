package db_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func noRecovery() (bool, error) { return false, nil }

func TestHoldForBackupHoldsWritesAndReadsUntilRelease(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "before", "project")

	release, err := d.HoldForBackup(t.Context(), noRecovery)
	require.NoError(t, err)
	t.Cleanup(release)
	wal, err := os.Stat(d.Path() + "-wal")
	require.NoError(t, err)
	assert.Zero(t, wal.Size(), "every committed write must be in the database file")

	wrote, read := make(chan error, 1), make(chan error, 1)
	go func() {
		wrote <- d.UpsertSession(t.Context(), db.Session{ID: "during", Project: "project", Machine: "m", Agent: "claude"})
	}()
	go func() {
		var n int
		read <- d.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&n)
	}()
	//nolint:kennlint // deadlinetest: the timer shows that neither call returns while the freeze holds
	select {
	case <-wrote:
		require.FailNow(t, "a write finished during the freeze")
	case <-read:
		require.FailNow(t, "a read finished during the freeze")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	require.NoError(t, <-wrote)
	require.NoError(t, <-read)
	again, err := d.HoldForBackup(t.Context(), noRecovery)
	require.NoError(t, err)
	again()
}

func TestHoldForBackupGivesUpOnARunningReadAndServesAgain(t *testing.T) {
	db.ShortenBackupDrainForTest(t)
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "first", "project")
	rows, err := d.Reader().Query(t.Context(), "SELECT id FROM sessions")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rows.Close() })
	require.True(t, rows.Next())
	require.NoError(t, rows.Err())
	coretest.InsertSession(t, d, "second", "project")

	_, err = d.HoldForBackup(t.Context(), noRecovery)
	require.ErrorIs(t, err, db.ErrWALCheckpointBusy)

	coretest.InsertSession(t, d, "third", "project")
	var n int
	require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&n))
	assert.Equal(t, 3, n)
	var busyTimeout int
	require.NoError(t, d.Writer().QueryRow(t.Context(), "PRAGMA busy_timeout").Scan(&busyTimeout))
	assert.Equal(t, 5000, busyTimeout, "a failed freeze must not leave writes without their wait")
	require.NoError(t, rows.Close())
	release, err := d.HoldForBackup(t.Context(), noRecovery)
	require.NoError(t, err)
	release()
}

// Freshness writes skip the archive's write lock and wait for the writer
// connection, so they can meet the freeze at any point.
func TestHoldForBackupKeepsOutWritesThatSkipTheWriteLock(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	release, err := d.HoldForBackup(t.Context(), noRecovery)
	require.NoError(t, err)
	t.Cleanup(release)
	wrote := make(chan error, 1)
	go func() { wrote <- d.UpsertProviderStatHash(t.Context(), "claude", "/a", 1) }()
	//nolint:kennlint // deadlinetest: the timer shows that the write does not return while the freeze holds
	select {
	case <-wrote:
		require.FailNow(t, "a write finished during the freeze")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	require.NoError(t, <-wrote)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var writers sync.WaitGroup
	for i := range 4 {
		writers.Go(func() {
			for n := uint64(0); ctx.Err() == nil; n++ {
				_ = d.UpsertProviderStatHash(ctx, "claude", fmt.Sprintf("/%d", i), n)
			}
		})
	}
	frozen := make(chan error, 1)
	go func() {
		for range 50 {
			release, err := d.HoldForBackup(t.Context(), noRecovery)
			if err != nil {
				frozen <- err
				return
			}
			release()
		}
		frozen <- nil
	}()
	select {
	case err := <-frozen:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the freeze and a write wait for each other")
	}
	stop()
	writers.Wait()
}

// A read that waits for a free connection holds a lock that closing the pools
// needs. The backup must not wait for that lock while it holds back writes.
func TestHoldForBackupStopsWaitingBehindAQueuedRead(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "one", "project")
	pool := d.RawReader()
	for range pool.Stats().MaxOpenConnections {
		conn, err := pool.Conn(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = conn.ExecContext(t.Context(), "BEGIN")
		require.NoError(t, err)
		var n int
		require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT count(*) FROM sessions").Scan(&n))
	}
	coretest.InsertSession(t, d, "two", "project")
	queuedCtx, endQueued := context.WithCancel(t.Context())
	queued := make(chan struct{})
	go func() {
		defer close(queued)
		var n int
		_ = d.Reader().QueryRow(queuedCtx, "SELECT count(*) FROM sessions").Scan(&n)
	}()
	require.Eventually(t, func() bool { return pool.Stats().WaitCount > 0 }, 10*time.Second, time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() {
		_, err := d.HoldForBackup(ctx, noRecovery)
		stopped <- err
	}()
	// Cancel once the backup holds back writes.
	require.Eventually(t, func() bool {
		if !d.Mu.TryLock() {
			return true
		}
		d.Mu.Unlock()
		return false
	}, 10*time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-stopped:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the backup ignores cancellation behind a queued read")
	}
	endQueued()
	<-queued
}

func TestHoldForBackupRefusesAnUnfinishedCompaction(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	require.NoError(t, d.CloseWriter())
	_, err := d.HoldForBackup(t.Context(), func() (bool, error) { return true, nil })
	require.ErrorIs(t, err, db.ErrCompactionUnfinished)
	require.NoError(t, d.ReopenWriter())
	release, err := d.HoldForBackup(t.Context(), noRecovery)
	require.NoError(t, err)
	release()
}

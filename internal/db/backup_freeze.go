package db

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

var (
	// ErrMaintenanceRunning means compaction or another backup holds the archive.
	ErrMaintenanceRunning = errors.New("another archive maintenance operation is already running")

	backupDrainTimeout    = 10 * time.Second
	backupDrainRetryDelay = 5 * time.Second
)

const (
	backupDrainAttempts     = 6
	backupDrainPollInterval = 20 * time.Millisecond
)

// FreezeForBackup holds back writes and new reads, waits for running reads, and
// moves the whole WAL into the database file. Until release runs, a backup
// process can pin a read snapshot that is exactly the content of that file.
// It gives running reads backupDrainTimeout to finish. If one is still running,
// it lets the archive serve for a moment before it tries again, so one slow
// read cannot hold up every other.
func (db *DB) FreezeForBackup(ctx context.Context) (release func(), err error) {
	if db.readOnly {
		return nil, ErrReadOnly
	}
	if !db.CompactMu.TryLock() {
		return nil, ErrMaintenanceRunning
	}
	db.PauseBackground()
	resume := func() {
		if err := db.ResumeBackground(); err != nil {
			log.Printf("backup: restarting background work: %v", err)
		}
		db.CompactMu.Unlock()
	}
	for attempt := 1; ; attempt++ {
		thaw, err := db.drainForBackup(ctx)
		if err == nil {
			return sync.OnceFunc(func() { thaw(); resume() }), nil
		}
		if !errors.Is(err, ErrWALCheckpointBusy) || attempt == backupDrainAttempts {
			resume()
			return nil, err
		}
		select {
		case <-ctx.Done():
			resume()
			return nil, ctx.Err()
		case <-time.After(backupDrainRetryDelay):
		}
	}
}

func (db *DB) drainForBackup(ctx context.Context) (_ func(), err error) {
	for {
		if err := db.WaitForWriter(ctx); err != nil {
			return nil, err
		}
		if err := db.LockWriterCtx(ctx); err != nil {
			return nil, err
		}
		// A sync worker can take the writer over between the wait and the lock.
		if !db.WriterClosed() {
			break
		}
		db.Mu.Unlock()
	}
	thaw := db.Mu.Unlock
	defer func() {
		if err != nil {
			thaw()
		}
	}()
	conn, err := db.Writer().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("checkpoint before backup: %w", err)
	}
	defer conn.Close()
	// Copy most of the WAL while reads continue, so the pause stays short.
	if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		return nil, fmt.Errorf("checkpoint before backup: %w", err)
	}
	// SQLite ignores cancellation while it waits for a busy reader, so poll.
	var busyTimeout int
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		return nil, fmt.Errorf("checkpoint before backup: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		return nil, fmt.Errorf("checkpoint before backup: %w", err)
	}
	defer func() {
		restore := fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout)
		if _, restoreErr := conn.ExecContext(context.WithoutCancel(ctx), restore); restoreErr != nil {
			log.Printf("backup: restoring the writer's busy timeout: %v", restoreErr)
		}
	}()

	resumeReads := db.PauseReadsLocked()
	thaw = func() { resumeReads(); db.Mu.Unlock() }
	timeout := time.NewTimer(backupDrainTimeout)
	defer timeout.Stop()
	for {
		var busy, logPages, checkpointedPages int
		if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").
			Scan(&busy, &logPages, &checkpointedPages); err != nil {
			return nil, fmt.Errorf("checkpoint before backup: %w", err)
		}
		if busy == 0 {
			return thaw, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return nil, fmt.Errorf("a running read did not finish within %s: %w", backupDrainTimeout, ErrWALCheckpointBusy)
		case <-time.After(backupDrainPollInterval):
		}
	}
}

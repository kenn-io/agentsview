package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

var (
	// ErrMaintenanceRunning means compaction or another backup holds the archive.
	ErrMaintenanceRunning = errors.New("another archive maintenance operation is already running")

	backupDrainTimeout    = 5 * time.Second
	backupDrainRetryDelay = 10 * time.Second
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
	// A sync worker can hold the writer for minutes. Wait before anything is paused.
	if err := db.WaitForWriter(ctx); err != nil {
		return nil, err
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
	// Copy most of the WAL while reads continue, so the pause stays short.
	if _, err := db.Writer().ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		return nil, fmt.Errorf("checkpoint before backup: %w", err)
	}

	// Some writes skip db.Mu and wait for the only writer connection with
	// ConnMu held. Pausing and resuming reads need ConnMu too, so take the
	// connection after the pause and return it before the resume. Holding it in
	// between keeps those writes out as well.
	resumeReads := db.PauseReadsLocked()
	thaw = func() { resumeReads(); db.Mu.Unlock() }
	// Reads whose request already ended would only prolong the pause.
	db.cancelHeldFills()
	conn, err := db.Writer().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("checkpoint before backup: %w", err)
	}
	thaw = func() { _ = conn.Close(); resumeReads(); db.Mu.Unlock() }
	if err := checkpointWithoutBusyWait(ctx, conn); err != nil {
		return nil, err
	}
	return thaw, nil
}

// checkpointWithoutBusyWait polls, because SQLite ignores cancellation while it
// waits for a busy reader.
func checkpointWithoutBusyWait(ctx context.Context, conn *sql.Conn) error {
	var busyTimeout int
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		return fmt.Errorf("checkpoint before backup: %w", err)
	}
	defer func() {
		restore := fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout)
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), restore); err != nil {
			log.Printf("backup: replacing the writer connection: %v", err)
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		return fmt.Errorf("checkpoint before backup: %w", err)
	}
	timeout := time.NewTimer(backupDrainTimeout)
	defer timeout.Stop()
	for {
		var busy, logPages, checkpointedPages int
		if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").
			Scan(&busy, &logPages, &checkpointedPages); err != nil {
			return fmt.Errorf("checkpoint before backup: %w", err)
		}
		if busy == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return fmt.Errorf("a running read did not finish within %s: %w", backupDrainTimeout, ErrWALCheckpointBusy)
		case <-time.After(backupDrainPollInterval):
		}
	}
}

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

	// ErrCompactionUnfinished means that only a restart can recover the archive.
	ErrCompactionUnfinished = errors.New("archive compaction did not finish; restart agentsview to recover the archive, then back up again")

	backupDrainTimeout    = 5 * time.Second
	backupDrainRetryDelay = 10 * time.Second
)

const (
	backupDrainAttempts     = 6
	backupDrainPollInterval = 20 * time.Millisecond
)

// HoldForBackup holds back writes and new reads, waits for running reads, and
// moves the whole WAL into the database file. Until release runs, a backup
// process can pin a read snapshot that is exactly the content of that file.
// It gives running reads backupDrainTimeout to finish. If one is still running,
// it lets the archive serve for a moment before it tries again, so one slow
// read cannot hold up every other.
//
// recoveryPending reports a compaction that needs a restart to recover. The
// writer never comes back then, so there is nothing to wait for.
func (db *DB) HoldForBackup(
	ctx context.Context, recoveryPending func() (bool, error),
) (release func(), err error) {
	if db.readOnly {
		return nil, ErrReadOnly
	}
	// Compaction holds this lock until its recovery is settled or recorded.
	if !db.CompactMu.TryLock() {
		return nil, ErrMaintenanceRunning
	}
	resume := db.CompactMu.Unlock
	defer func() {
		if err != nil {
			resume()
		}
	}()
	pending, err := recoveryPending()
	if err != nil {
		return nil, fmt.Errorf("checking for an unfinished compaction: %w", err)
	}
	if pending {
		return nil, ErrCompactionUnfinished
	}
	// A sync worker can hold the writer for minutes. Wait before anything is paused.
	if err := db.WaitForWriter(ctx); err != nil {
		return nil, err
	}
	db.PauseBackground()
	resume = func() {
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
			return nil, err
		}
		select {
		case <-ctx.Done():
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
	drain, cancel := context.WithTimeoutCause(ctx, backupDrainTimeout, ErrWALCheckpointBusy)
	defer cancel()

	resumeReads := db.holdNewReads()
	thaw = func() { resumeReads(); db.Mu.Unlock() }
	// Reads whose request already ended would only prolong the pause.
	db.cancelHeldFills()
	// Some writes skip db.Mu. Keeping the only writer connection holds them too.
	conn, err := db.Writer().Conn(drain)
	if err != nil {
		return nil, drainError(drain, err)
	}
	thaw = func() { _ = conn.Close(); resumeReads(); db.Mu.Unlock() }
	if err := checkpointWithoutBusyWait(drain, conn); err != nil {
		return nil, drainError(drain, err)
	}
	return thaw, nil
}

// holdNewReads makes new reads wait until resume runs. It does not take ConnMu
// as PauseReadsLocked does: a read or write that waits for a free connection
// holds that lock, for as long as a slow query keeps the connection.
func (db *DB) holdNewReads() (resume func()) {
	ch := make(chan struct{})
	db.readPause.Store(&ch)
	return func() {
		if db.readPause.CompareAndSwap(&ch, nil) {
			close(ch)
		}
	}
}

// drainError names a used-up time limit, which SQLite reports as an interrupt.
func drainError(drain context.Context, err error) error {
	if cause := context.Cause(drain); errors.Is(cause, ErrWALCheckpointBusy) {
		return fmt.Errorf("a running read or write did not finish within %s: %w", backupDrainTimeout, cause)
	}
	return fmt.Errorf("checkpoint before backup: %w", err)
}

// checkpointWithoutBusyWait polls, because SQLite ignores cancellation while it
// waits for a busy reader.
func checkpointWithoutBusyWait(ctx context.Context, conn *sql.Conn) (err error) {
	var busyTimeout int
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		return err
	}
	defer func() {
		restore := fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout)
		if _, restoreErr := conn.ExecContext(context.WithoutCancel(ctx), restore); restoreErr != nil {
			// The pool replaces a discarded connection, and the new one is not held.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, fmt.Errorf("restoring the writer's busy timeout: %w", restoreErr))
		}
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		return err
	}
	for {
		var busy, logPages, checkpointedPages int
		if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").
			Scan(&busy, &logPages, &checkpointedPages); err != nil {
			return err
		}
		if busy == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backupDrainPollInterval):
		}
	}
}

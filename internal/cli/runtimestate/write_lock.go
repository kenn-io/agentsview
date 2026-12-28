package runtimestate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	"go.kenn.io/agentsview/internal/config"
)

const writeOwnerLockFile = "db.write.lock"

// VectorsWriteLockFile guards direct (non-daemon) writes to vectors.db —
// `embeddings build/activate/retire` take it via TryAcquireNamedLock so two
// concurrent direct-mode invocations cannot race each other. It is separate
// from writeOwnerLockFile because the two resources (sessions.db vs
// vectors.db) are written independently.
const VectorsWriteLockFile = "vectors.write.lock"

type WriteOwnerLock struct {
	path string
	lock *flock.Flock
}

func WriteOwnerLockPath(dataDir string) string {
	return filepath.Join(dataDir, writeOwnerLockFile)
}

func AcquireWriteOwnerLock(
	ctx context.Context,
	dataDir string,
) (*WriteOwnerLock, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	return TryAcquireWriteOwnerLock(dataDir)
}

func TryAcquireWriteOwnerLock(dataDir string) (*WriteOwnerLock, error) {
	return TryAcquireNamedLock(dataDir, writeOwnerLockFile)
}

// TryAcquireNamedLock acquires an exclusive flock named filename inside
// dataDir. It backs both TryAcquireWriteOwnerLock (db.write.lock, guarding
// direct sessions.db writes) and the embeddings CLI's direct path
// (vectors.write.lock, guarding direct vectors.db writes), so two direct
// (non-daemon) writers targeting the same resource cannot race each other.
// OS flock semantics release the lock when the owning process exits or
// crashes, which is the direct-writer recovery path after stale runtime
// records are ignored.
func TryAcquireNamedLock(dataDir, filename string) (*WriteOwnerLock, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating data dir for write lock: %w", err)
	}

	path := filepath.Join(dataDir, filename)
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquiring write lock %s: %w", path, err)
	}
	if !locked {
		return nil, WriteOwnerLockHeldError{path: path}
	}
	return &WriteOwnerLock{path: path, lock: lock}, nil
}

func (l *WriteOwnerLock) Close() error {
	if l == nil || l.lock == nil {
		return nil
	}
	if err := l.lock.Unlock(); err != nil {
		return fmt.Errorf("releasing write lock %s: %w", l.path, err)
	}
	return nil
}

// Release yields the write lock for a worker maintenance pass while keeping the
// lock handle so Reacquire can retake the same path. Unlike Close, the owner is
// expected to reacquire.
func (l *WriteOwnerLock) Release() error {
	if l == nil || l.lock == nil {
		return errors.New("release on nil write lock")
	}
	if err := l.lock.Unlock(); err != nil {
		return fmt.Errorf("releasing write lock %s: %w", l.path, err)
	}
	return nil
}

// Reacquire retakes the write lock after a worker maintenance pass. It fails if
// another process grabbed the lock while it was released.
func (l *WriteOwnerLock) Reacquire() error {
	if l == nil || l.lock == nil {
		return errors.New("reacquire on nil write lock")
	}
	locked, err := l.lock.TryLock()
	if err != nil {
		return fmt.Errorf("reacquiring write lock %s: %w", l.path, err)
	}
	if !locked {
		return WriteOwnerLockHeldError{path: l.path}
	}
	return nil
}

type WriteOwnerLockHeldError struct {
	path string
}

func (e WriteOwnerLockHeldError) Error() string {
	return fmt.Sprintf(
		"write lock %s is held by another process; if `agentsview daemon "+
			"status` shows a daemon, run `agentsview daemon stop`; otherwise "+
			"find the agentsview process holding %s, then wait for it to "+
			"finish or stop it",
		e.path, e.path,
	)
}

// WaitForStoppedDaemonWriter waits for the database lock and daemon owner lock
// after process exit. Windows releases a killed process's file locks
// asynchronously, so observing its exit status alone does not make the archive
// ready for a replacement.
// See https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-lockfileex.
func WaitForStoppedDaemonWriter(ctx context.Context, cfg config.Config) error {
	ctx, cancel := context.WithTimeout(ctx, ServeStopGraceTimeout)
	defer cancel()
	dataDir := WriteLockDataDir(cfg)
	if err := waitForLockRelease(ctx, WriteOwnerLockPath(dataDir), "write lock", true); err != nil {
		return err
	}
	return waitForLockRelease(ctx, DaemonOwnerLockPath(dataDir), "daemon owner lock", false)
}

func waitForLockRelease(ctx context.Context, path, label string, create bool) error {
	var opts []flock.Option
	if !create {
		opts = append(opts, flock.SetFlag(OwnerLockOpenFlag()))
	}
	lock := flock.New(path, opts...)
	// The lock library waits for actual ownership, with cancellation between probes.
	_, err := lock.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil {
		if !create && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("waiting for stopped daemon to release %s %s: %w", label, path, err)
	}
	return lock.Unlock()
}

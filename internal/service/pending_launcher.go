package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/agentsview/internal/lockctx"
)

// PendingLauncherLifetime bounds how long queued links and edit markers remain.
const PendingLauncherLifetime = 7 * 24 * time.Hour

// PendingLauncherDir holds queued launcher links.
func PendingLauncherDir(dataDir string) string { return filepath.Join(dataDir, "pending-launcher-links") }

// PendingLauncherPath names the pending launcher link for a session.
func PendingLauncherPath(dataDir, id string) string {
	return filepath.Join(PendingLauncherDir(dataDir), url.QueryEscape(strings.TrimSpace(id))+".json")
}

// PendingLauncherEditPath names the last explicit parent edit for a session.
func PendingLauncherEditPath(dataDir, id string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(id)))
	return filepath.Join(PendingLauncherEditDir(dataDir), hex.EncodeToString(sum[:]))
}

// PendingLauncherEditDir holds recent explicit parent edits.
func PendingLauncherEditDir(dataDir string) string {
	return filepath.Join(dataDir, "pending-launcher-edits")
}

// PendingLauncherEditedAfter reports whether a later parent edit was recorded.
func PendingLauncherEditedAfter(dataDir, id string, started time.Time) (bool, error) {
	data, err := os.ReadFile(PendingLauncherEditPath(dataDir, id))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	edited, err := time.Parse(time.RFC3339Nano, string(data))
	if err != nil {
		return false, err
	}
	return !edited.Before(started), nil
}

var pendingLauncherMu sync.Mutex

// WithPendingLauncherLock serializes replay, hook saves, and edits across processes.
func WithPendingLauncherLock(ctx context.Context, dataDir string, fn func() error) error {
	if err := lockctx.Lock(ctx, &pendingLauncherMu); err != nil {
		return err
	}
	defer pendingLauncherMu.Unlock()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(dataDir, "pending-launcher.lock"))
	ok, err := lock.TryLockContext(ctx, 50*time.Millisecond)
	if err != nil {
		return err
	}
	if !ok {
		return ctx.Err()
	}
	defer lock.Unlock()
	return fn()
}

package service

import (
	"net/url"
	"path/filepath"
	"strings"
	"sync"
)

// PendingLauncherPath names the pending launcher link for a session.
func PendingLauncherPath(dataDir, id string) string {
	return filepath.Join(dataDir, "pending-launcher-links", url.QueryEscape(strings.TrimSpace(id))+".json")
}

var pendingLauncherMu sync.Mutex

// WithPendingLauncherLock serializes replay with parent edits in this process.
func WithPendingLauncherLock(fn func() error) error {
	pendingLauncherMu.Lock()
	defer pendingLauncherMu.Unlock()
	return fn()
}

package service

import (
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// PendingLauncherLifetime bounds how long queued links remain.
const PendingLauncherLifetime = 7 * 24 * time.Hour

// PendingLauncherDir holds queued launcher links.
func PendingLauncherDir(dataDir string) string {
	return filepath.Join(dataDir, "pending-launcher-links")
}

// PendingLauncherPath names the pending launcher link for a session.
func PendingLauncherPath(dataDir, id string) string {
	return filepath.Join(PendingLauncherDir(dataDir), url.QueryEscape(strings.TrimSpace(id))+".json")
}

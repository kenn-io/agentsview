package service

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
)

// PendingLauncherLifetime bounds how long queued links remain. Edit markers
// are kept: sources such as T3 state never expire, so dropping a marker would
// restore a link the user cleared.
const PendingLauncherLifetime = 7 * 24 * time.Hour

// PendingLauncherDir holds queued launcher links.
func PendingLauncherDir(dataDir string) string {
	return filepath.Join(dataDir, "pending-launcher-links")
}

// PendingLauncherPath names the pending launcher link for a session.
func PendingLauncherPath(dataDir, id string) string {
	return filepath.Join(PendingLauncherDir(dataDir), url.QueryEscape(strings.TrimSpace(id))+".json")
}

// PendingLauncherEditPath records when the session's last explicit parent
// edit started, so launcher writes begun before it leave the edit alone.
func PendingLauncherEditPath(dataDir, id string) string {
	return strings.TrimSuffix(PendingLauncherPath(dataDir, id), ".json") + ".edit"
}

// PendingLauncherEditedSince reports whether a parent edit that started at or
// after started has succeeded.
func PendingLauncherEditedSince(dataDir, id string, started time.Time) bool {
	data, err := os.ReadFile(PendingLauncherEditPath(dataDir, id))
	if err != nil {
		return false
	}
	edited, err := time.Parse(time.RFC3339Nano, string(data))
	return err == nil && !edited.Before(started)
}

func recordPendingLauncherEdit(dataDir, id string, started time.Time) error {
	path := PendingLauncherEditPath(dataDir, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteFile(path, []byte(started.UTC().Format(time.RFC3339Nano)), atomicfile.WithPerm(0o600))
}

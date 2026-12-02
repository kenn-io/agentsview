package service

import (
	"net/url"
	"path/filepath"
	"strings"
)

// PendingLauncherPath names the pending launcher link for a session.
func PendingLauncherPath(dataDir, id string) string {
	return filepath.Join(dataDir, "pending-launcher-links", url.QueryEscape(strings.TrimSpace(id))+".json")
}

// Package promo holds the one-time notice about the Kenn app private beta.
package promo

import (
	"errors"
	"os"
	"path/filepath"
)

const (
	// Text and URL are the whole notice, shared by the terminal and the web UI.
	Text = "AgentsView works even better with the Kenn app. Join the private beta:"
	// The tag in URL tells kenn.io which app sent the visitor.
	URL = "https://kenn.io/?utm_source=agentsview#waitlist"

	seenFilename = "desktop-beta-notice-seen"
)

// Claim reports whether the caller should show the notice now. It records the
// notice as seen first, so only one caller per data directory ever gets true,
// and a directory that cannot be written never shows it. People who have Kenn
// desktop never see it.
func Claim(dataDir string) bool {
	if desktopInstalled() {
		return false
	}
	f, err := os.OpenFile(filepath.Join(dataDir, seenFilename), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

// desktopInstalled looks for the folder that the Kenn app creates in the user's
// config directory on every platform, even when its profile lives elsewhere. See
// https://docs.kenn.io/reference/data-storage/. An unreadable location counts
// as installed, so a failed check skips the notice.
func desktopInstalled() bool {
	dir, err := os.UserConfigDir()
	if err != nil {
		return true
	}
	_, err = os.Stat(filepath.Join(dir, "Kenn"))
	return !errors.Is(err, os.ErrNotExist)
}

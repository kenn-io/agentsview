//go:build !windows

package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// PrivateTempDir creates a temporary directory whose files are private to the user.
func PrivateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// Secret-file checks walk every parent, and the test's own folder above
	// the returned one takes the host umask, so tighten both.
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatalf("chmod private temp dir: %v", err)
		}
	}
	return dir
}

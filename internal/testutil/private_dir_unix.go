//go:build !windows

package testutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// PrivateTempDir creates a temporary directory whose files are private to the user.
func PrivateTempDir(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	// Secret-file checks walk every parent, and the test's own folder above
	// the returned one takes the host umask, so tighten both.
	for _, d := range []string{dir, filepath.Dir(dir)} {
		require.NoError(tb, os.Chmod(d, 0o700))
	}
	return dir
}

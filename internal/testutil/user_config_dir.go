package testutil

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// IsolateUserConfigDir points os.UserConfigDir at a temporary location and
// returns it, so a test does not see the applications installed on its host.
func IsolateUserConfigDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, home)
	}
	dir, err := os.UserConfigDir()
	require.NoError(t, err)
	return dir
}

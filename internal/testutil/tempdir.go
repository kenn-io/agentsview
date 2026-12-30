package testutil

import "testing"

// SetTempDirEnv points every temp-dir variable os.TempDir reads on any
// platform at dir, restoring them when the test ends.
func SetTempDirEnv(t *testing.T, dir string) {
	t.Helper()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP", "SystemTemp"} {
		t.Setenv(key, dir)
	}
}

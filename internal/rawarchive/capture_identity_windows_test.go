package rawarchive

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectoryIdentityUnavailable(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "source"), []byte("data"), 0o600))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	missing, err := directoryIdentityUnavailable(root, ".")
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	entryInfo, err := entries[0].Info()
	require.NoError(t, err)
	file, err := root.Open("source")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	opened, err := file.Stat()
	require.NoError(t, err)
	assert.Equal(t, missing, !os.SameFile(entryInfo, opened))
	_, err = directoryIdentityUnavailable(root, "absent")
	assert.Error(t, err)
}

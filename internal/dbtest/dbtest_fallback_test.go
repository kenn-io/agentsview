package dbtest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
)

func TestOpenTestDBFirstReadInSynctest(t *testing.T) {
	t.Parallel()
	d := OpenTestDB(t)
	synctest.Test(t, func(t *testing.T) {
		_, err := d.GetSession(t.Context(), "missing")
		require.NoError(t, err)
	})
}

func TestOpenTestDBAtInitializesExistingEmptyFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "test.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	d := OpenTestDBAt(t, path)
	SeedSession(t, d, "existing", "project")
}

func TestEnsureTestDBAtFallsBackWhenTemplateUnavailable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	// Simulate a poisoned template build that also left a partial
	// copy behind: the fallback must discard it and still produce a
	// usable current-schema database.
	copied := ensureTestDBAtWith(t, path, func(dst string) error {
		require.NoError(t, os.WriteFile(dst, []byte("garbage"), 0o600),
			"writing partial template copy")
		return errors.New("template poisoned")
	})
	require.False(t, copied)

	d, err := archivedb.Wrap(db.Open(t.Context(), path))
	require.NoError(t, err, "opening fallback test db")
	require.NoError(t, d.Close(), "closing fallback test db")
}

func TestEnsureTestDBAtLeavesExistingFileIntact(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	require.True(t, ensureTestDBAt(t, path))
	info, err := os.Stat(path)
	require.NoError(t, err, "statting created test db")

	// A second call must not rebuild or replace the existing file,
	// and must not consult the template at all.
	copied := ensureTestDBAtWith(t, path, func(string) error {
		require.Fail(t, "copyTemplate must not run for an existing file")
		return nil
	})
	require.False(t, copied)
	again, err := os.Stat(path)
	require.NoError(t, err, "statting test db after second ensure")
	require.Equal(t, info.ModTime(), again.ModTime(),
		"existing test db was modified")
}

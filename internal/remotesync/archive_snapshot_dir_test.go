package remotesync

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSQLiteSnapshotDirectory(t *testing.T) {
	cache := t.TempDir()
	explicit := t.TempDir()
	stateDB := filepath.Join(t.TempDir(), "state.db")
	writeHermesImportStateDB(t, stateDB)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("HOME", cache)
	t.Setenv("LocalAppData", cache)
	t.Setenv("TMPDIR", "")
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", "")
		t.Setenv("TEMP", "")
	}
	cacheRoot, err := os.UserCacheDir()
	require.NoError(t, err)
	cacheRoot = filepath.Join(cacheRoot, "agentsview", "tmp")

	original := writeSQLiteSnapshotFile
	var snapshotDir string
	writeSQLiteSnapshotFile = func(ctx context.Context, dst, src string) error {
		snapshotDir = filepath.Dir(dst)
		return original(ctx, dst, src)
	}
	t.Cleanup(func() { writeSQLiteSnapshotFile = original })
	write := func(t *testing.T, delta bool, wantRoot string) {
		t.Helper()
		targets := TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentHermes: {stateDB}}}
		var archive bytes.Buffer
		var err error
		if delta {
			err = WriteArchiveFiles(t.Context(), &archive, targets, []string{stateDB})
		} else {
			err = WriteArchive(t.Context(), &archive, targets)
		}
		require.NoError(t, err)
		assert.Equal(t, filepath.Clean(wantRoot), filepath.Clean(filepath.Dir(snapshotDir)))
		assert.NotEmpty(t, archiveEntries(t, archive.Bytes()))
		assert.NoDirExists(t, snapshotDir)
	}

	t.Run("cache", func(t *testing.T) { write(t, false, cacheRoot) })
	t.Run("unwritable cache", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod does not make directories unwritable on Windows")
		}
		require.NoError(t, os.Chmod(cacheRoot, 0o500))
		t.Cleanup(func() { require.NoError(t, os.Chmod(cacheRoot, 0o700)) })
		probe := filepath.Join(cacheRoot, "probe")
		err := os.Mkdir(probe, 0o700)
		if err == nil {
			require.NoError(t, os.Remove(probe))
			t.Skip("cache directory remains writable")
		}
		for _, delta := range []bool{false, true} {
			write(t, delta, os.TempDir()) //nolint:usetesting // Verify the platform fallback location.
		}
	})
	overrides := []string{"TMPDIR"}
	if runtime.GOOS == "windows" {
		overrides = []string{"TMP", "TEMP"}
	}
	for _, name := range overrides {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, explicit)
			write(t, false, explicit)
		})
	}
}

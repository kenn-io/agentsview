package remotesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

func TestSQLiteSnapshotWriteFallback(t *testing.T) {
	cache := t.TempDir()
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
	tempRoot := os.TempDir() //nolint:usetesting // Check the actual fallback location.
	original := writeSQLiteSnapshotFile
	t.Cleanup(func() { writeSQLiteSnapshotFile = original })
	cacheErr := errors.New("cache full")
	tempErr := errors.New("temporary directory full")
	for _, delta := range []bool{false, true} {
		for _, failBoth := range []bool{false, true} {
			name := fmt.Sprintf("delta=%t/both=%t", delta, failBoth)
			t.Run(name, func(t *testing.T) {
				var dirs []string
				writeSQLiteSnapshotFile = func(ctx context.Context, dst, src string) error {
					dirs = append(dirs, filepath.Dir(dst))
					if len(dirs) == 1 || failBoth {
						require.NoError(t, os.WriteFile(dst, []byte("partial"), 0o600))
						if len(dirs) == 1 {
							return cacheErr
						}
						return tempErr
					}
					return original(ctx, dst, src)
				}
				targets := TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentHermes: {stateDB}}}
				var archive bytes.Buffer
				var err error
				if delta {
					err = WriteArchiveFiles(t.Context(), &archive, targets, []string{stateDB})
				} else {
					err = WriteArchive(t.Context(), &archive, targets)
				}
				if failBoth {
					require.ErrorIs(t, err, tempErr)
				} else {
					require.NoError(t, err)
					assert.NotEmpty(t, archiveEntries(t, archive.Bytes()))
				}
				require.Len(t, dirs, 2)
				assert.Equal(t, filepath.Clean(cacheRoot), filepath.Clean(filepath.Dir(dirs[0])))
				assert.Equal(t, filepath.Clean(tempRoot), filepath.Clean(filepath.Dir(dirs[1])))
				for _, dir := range dirs {
					assert.NoDirExists(t, dir)
				}
			})
		}
	}
	for _, scenario := range []string{"cancelled", "source removed", "explicit temp"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if scenario == "explicit temp" {
				name := "TMPDIR"
				if runtime.GOOS == "windows" {
					name = "TMP"
				}
				t.Setenv(name, t.TempDir())
			}
			var dirs []string
			writeSQLiteSnapshotFile = func(_ context.Context, dst, src string) error {
				dirs = append(dirs, filepath.Dir(dst))
				require.NoError(t, os.WriteFile(dst, []byte("partial"), 0o600))
				switch scenario {
				case "cancelled":
					cancel()
				case "source removed":
					require.NoError(t, os.Remove(src))
				}
				return cacheErr
			}
			targets := TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentHermes: {stateDB}}}
			var archive bytes.Buffer
			err := WriteArchive(ctx, &archive, targets)
			switch scenario {
			case "cancelled":
				require.ErrorIs(t, err, context.Canceled)
			case "source removed":
				require.NoError(t, err)
				assert.Empty(t, archiveEntries(t, archive.Bytes()))
			case "explicit temp":
				require.ErrorIs(t, err, cacheErr)
			}
			require.Len(t, dirs, 1)
			assert.NoDirExists(t, dirs[0])
			if scenario == "source removed" {
				writeHermesImportStateDB(t, stateDB)
			}
		})
	}
}

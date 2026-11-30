package remotesync

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSQLiteSnapshotDestinations(t *testing.T) {
	tests := []struct {
		name, override, failure string
		delta                   bool
	}{
		{name: "override write full", override: "temp", failure: "write"},
		{name: "override write delta", override: "temp", failure: "write", delta: true},
		{name: "cache write full", failure: "write"},
		{name: "cache write delta", failure: "write", delta: true},
		{name: "cache preferred"},
		{name: "temp preferred", override: "temp"},
		{name: "cache creation fails", failure: "cache creation"},
		{name: "temp creation fails", override: "temp", failure: "temp creation"},
		{name: "both writes fail", failure: "both"},
		{name: "cancelled", failure: "cancel"},
		{name: "source removed", failure: "remove source"},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests,
			struct {
				name, override, failure string
				delta                   bool
			}{name: "TEMP preferred", override: "TEMP"},
			struct {
				name, override, failure string
				delta                   bool
			}{name: "SystemTemp preferred", override: "SystemTemp"},
		)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := t.TempDir()
			temp := t.TempDir()
			stateDB := filepath.Join(t.TempDir(), "state.db")
			writeHermesImportStateDB(t, stateDB)
			t.Setenv("XDG_CACHE_HOME", cache)
			t.Setenv("HOME", cache)
			t.Setenv("LocalAppData", cache)
			t.Setenv("TMPDIR", "")
			if runtime.GOOS == "windows" {
				t.Setenv("TMP", "")
				t.Setenv("TEMP", "")
				t.Setenv("SystemTemp", "")
			}
			if tt.override != "" {
				name := "TMPDIR"
				if runtime.GOOS == "windows" {
					name = "TMP"
					if tt.override != "temp" {
						name = tt.override
					}
				}
				if tt.failure == "temp creation" {
					temp = filepath.Join(temp, "missing")
				}
				t.Setenv(name, temp)
			}
			cacheRoot, err := os.UserCacheDir()
			require.NoError(t, err)
			cacheRoot = filepath.Join(cacheRoot, "agentsview", "tmp")
			if tt.failure == "cache creation" {
				require.NoError(t, os.MkdirAll(filepath.Dir(cacheRoot), 0o700))
				require.NoError(t, os.WriteFile(cacheRoot, nil, 0o600))
			}
			tempRoot := os.TempDir() //nolint:usetesting // Check the platform-selected destination.
			first, second := cacheRoot, tempRoot
			if tt.override != "" {
				first, second = tempRoot, cacheRoot
			}
			firstErr, secondErr := errors.New("first snapshot failed"), errors.New("second snapshot failed")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			original := writeSQLiteSnapshotFile
			t.Cleanup(func() { writeSQLiteSnapshotFile = original })
			var dirs []string
			writeSQLiteSnapshotFile = func(ctx context.Context, dst, src string) error {
				dirs = append(dirs, filepath.Dir(dst))
				if tt.failure == "write" && len(dirs) == 1 || tt.failure == "both" || tt.failure == "cancel" || tt.failure == "remove source" {
					require.NoError(t, os.WriteFile(dst, []byte("partial"), 0o600))
					if tt.failure == "cancel" {
						cancel()
					}
					if tt.failure == "remove source" {
						require.NoError(t, os.Remove(src))
					}
					if len(dirs) > 1 {
						return secondErr
					}
					return firstErr
				}
				return original(ctx, dst, src)
			}
			targets := TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentHermes: {stateDB}}}
			var archive bytes.Buffer
			if tt.delta {
				err = WriteArchiveFiles(ctx, &archive, targets, []string{stateDB})
			} else {
				err = WriteArchive(ctx, &archive, targets)
			}
			switch tt.failure {
			case "both":
				require.ErrorIs(t, err, firstErr)
				require.ErrorIs(t, err, secondErr)
			case "cancel":
				require.ErrorIs(t, err, context.Canceled)
			case "remove source":
				require.NoError(t, err)
				assert.Empty(t, archiveEntries(t, archive.Bytes()))
			default:
				require.NoError(t, err)
				assert.Contains(t, archiveEntries(t, archive.Bytes()), archiveNameForTest(t, stateDB))
			}
			if tt.failure == "cache creation" || tt.failure == "temp creation" {
				first = second
			}
			want := []string{first}
			if tt.failure == "write" || tt.failure == "both" {
				want = append(want, second)
			}
			require.Len(t, dirs, len(want))
			for i, dir := range dirs {
				assert.Equal(t, filepath.Clean(want[i]), filepath.Clean(filepath.Dir(dir)))
				assert.NoDirExists(t, dir)
			}
		})
	}
}

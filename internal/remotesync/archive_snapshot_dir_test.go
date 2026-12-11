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
	const (
		cacheDir = iota
		tempDir
	)
	type testCase struct {
		name         string
		override     string
		cacheBlocked bool
		tempMissing  bool
		failWrites   int
		cancel       bool
		wantRoots    []int
	}
	tests := []testCase{
		{name: "override write", override: "temp", failWrites: 1, wantRoots: []int{tempDir, cacheDir}},
		{name: "cache write", failWrites: 1, wantRoots: []int{cacheDir, tempDir}},
		{name: "cache preferred", wantRoots: []int{cacheDir}},
		{name: "cache creation fails", cacheBlocked: true, wantRoots: []int{tempDir}},
		{name: "temp creation fails", override: "temp", tempMissing: true, wantRoots: []int{cacheDir}},
		{name: "both writes fail", failWrites: 2, wantRoots: []int{cacheDir, tempDir}},
		{name: "cancelled", cancel: true, wantRoots: []int{cacheDir}},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests,
			testCase{name: "TEMP preferred", override: "TEMP", wantRoots: []int{tempDir}},
			testCase{name: "SystemTemp preferred", override: "SystemTemp", wantRoots: []int{tempDir}},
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
				if tt.tempMissing {
					temp = filepath.Join(temp, "missing")
				}
				t.Setenv(name, temp)
			}
			cacheRoot, err := os.UserCacheDir()
			require.NoError(t, err)
			cacheRoot = filepath.Join(cacheRoot, "agentsview", "tmp")
			if tt.cacheBlocked {
				require.NoError(t, os.MkdirAll(filepath.Dir(cacheRoot), 0o700))
				require.NoError(t, os.WriteFile(cacheRoot, nil, 0o600))
			}
			tempRoot := os.TempDir() //nolint:usetesting // Check the platform-selected destination.
			if tempRoot == "" {
				// MkdirTemp joins an empty TempDir to the path separator.
				tempRoot = string(os.PathSeparator)
			}
			roots := []string{cacheRoot, tempRoot}
			errs := []error{errors.New("first snapshot failed"), errors.New("second snapshot failed")}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			original := writeSQLiteSnapshotFile
			t.Cleanup(func() { writeSQLiteSnapshotFile = original })
			var dirs []string
			writeSQLiteSnapshotFile = func(ctx context.Context, dst, src string) error {
				dirs = append(dirs, filepath.Dir(dst))
				if len(dirs) <= tt.failWrites || tt.cancel {
					require.NoError(t, os.WriteFile(dst, []byte("partial"), 0o600))
					if tt.cancel {
						cancel()
					}
					return errs[len(dirs)-1]
				}
				return original(ctx, dst, src)
			}
			targets := TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentHermes: {stateDB}}}
			var archive bytes.Buffer
			err = WriteArchive(ctx, &archive, targets)
			if tt.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else if tt.failWrites == 2 {
				require.ErrorIs(t, err, errs[0])
				require.ErrorIs(t, err, errs[1])
			} else {
				require.NoError(t, err)
				assert.Contains(t, archiveEntries(t, archive.Bytes()), archiveNameForTest(t, stateDB))
			}
			require.Len(t, dirs, len(tt.wantRoots))
			for i, dir := range dirs {
				assert.Equal(t, filepath.Clean(roots[tt.wantRoots[i]]), filepath.Clean(filepath.Dir(dir)))
				assert.NoDirExists(t, dir)
			}
		})
	}
}

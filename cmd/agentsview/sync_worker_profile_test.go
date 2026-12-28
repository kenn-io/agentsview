package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/parser"
	"golang.org/x/exp/trace"
)

// TestSyncWorkerProfilesActualPass runs the real sync-worker command in a
// subprocess and checks both the sync outcome and the profiling artifacts the
// worker leaves behind for each environment setting.
func TestSyncWorkerProfilesActualPass(t *testing.T) {
	if testing.Short() {
		t.Skip("real-spawn worker test re-execs the binary; skipped in -short")
	}
	for _, tc := range []struct {
		name         string
		trace        string
		disabled     bool
		badDirectory bool
		wantFiles    []string
	}{
		{name: "default disabled", disabled: true},
		{name: "profiles", wantFiles: []string{"cpu.pprof", "memory.pprof"}},
		{name: "trace disabled explicitly", trace: "false", wantFiles: []string{"cpu.pprof", "memory.pprof"}},
		{name: "trace", trace: "true", wantFiles: []string{"cpu.pprof", "memory.pprof", "runtime.trace"}},
		{name: "invalid trace", trace: "invalid"},
		{name: "unwritable directory", badDirectory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			root := filepath.Join(t.TempDir(), "profiles")
			if tc.badDirectory {
				// A regular file where the profile root belongs makes the
				// directory impossible to create.
				require.NoError(t, os.WriteFile(root, []byte("occupied"), 0o600))
			}

			cmd := exec.CommandContext(t.Context(),
				os.Args[0],
				"-test.run=^TestSyncWorkerMainHelperProcess$",
				"--",
				"sync-worker", "--mode", "startup",
			)
			// Isolated home and temp directories; Windows reads USERPROFILE,
			// TMP, and TEMP where Unix reads HOME and TMPDIR.
			home, temp := t.TempDir(), t.TempDir()
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + home, "USERPROFILE=" + home,
				"TMPDIR=" + temp, "TMP=" + temp, "TEMP=" + temp,
				"AGENTSVIEW_SYNC_WORKER_MAIN_HELPER=1",
				"AGENTSVIEW_DATA_DIR=" + cfg.DataDir,
				"CLAUDE_PROJECTS_DIR=" + cfg.AgentDirs[parser.AgentClaude][0],
				syncutil.SyncWorkerProfileTraceEnv + "=" + tc.trace,
			}
			cmd.Env = append(cmd.Env, testRuntimeRootEnv()...)
			if value := os.Getenv("SYSTEMROOT"); value != "" {
				cmd.Env = append(cmd.Env, "SYSTEMROOT="+value)
			}
			if !tc.disabled {
				cmd.Env = append(cmd.Env, syncutil.SyncWorkerProfileDirEnv+"="+root)
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run(),
				"profiling settings must not fail the pass; stderr:\n%s", stderr.String())

			// Profiling diagnostics must stay off stdout: every line still
			// decodes as a worker protocol record.
			result := decodeSingleResult(t, &stdout)
			assert.Equal(t, "ok", result.Status)
			assert.Equal(t, 3, result.Synced)

			if len(tc.wantFiles) == 0 {
				if !tc.badDirectory {
					assert.NoFileExists(t, root, "disabled capture must not create output")
					assert.NoDirExists(t, root, "disabled capture must not create output")
				}
				return
			}

			dirs, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Len(t, dirs, 1, "one private directory per worker")
			assert.True(t, strings.HasPrefix(dirs[0].Name(), "sync-worker-startup-"),
				"worker directory %q is named for its mode", dirs[0].Name())
			dir := filepath.Join(root, dirs[0].Name())
			if runtime.GOOS != "windows" {
				info, err := os.Stat(dir)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
			}

			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			names := make([]string, 0, len(files))
			for _, file := range files {
				names = append(names, file.Name())
			}
			assert.ElementsMatch(t, tc.wantFiles, names)

			for _, name := range []string{"cpu.pprof", "memory.pprof"} {
				data, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				compressed, err := gzip.NewReader(bytes.NewReader(data))
				require.NoError(t, err, "%s must be a complete gzip-encoded profile", name)
				profile, err := io.ReadAll(compressed)
				require.NoError(t, err, "%s must be flushed before the worker exits", name)
				assert.NotEmpty(t, profile, "%s must survive worker shutdown", name)
			}
			if tc.trace == "true" {
				trace, err := os.ReadFile(filepath.Join(dir, "runtime.trace"))
				require.NoError(t, err)
				assert.NotEmpty(t, trace)
			}
		})
	}
}

// TestSyncProfileTraceExcludesHeapSnapshotGC checks that the forced GC taken
// for the final heap profile happens after tracing stops, so profiling cleanup
// does not appear as work done by the measured operation.
func TestSyncProfileTraceExcludesHeapSnapshotGC(t *testing.T) {
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "runtime.trace")
	memPath := filepath.Join(dir, "memory.pprof")
	stop := syncutil.StartProfile(syncutil.Config{Trace: tracePath, MemProfile: memPath})
	stop()

	require.FileExists(t, memPath, "heap snapshot must still be written")
	recorded, err := os.Open(tracePath)
	require.NoError(t, err)
	defer recorded.Close()
	reader, err := trace.NewReader(recorded)
	require.NoError(t, err)
	for {
		event, err := reader.ReadEvent()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err, "the trace must decode to its end")
		for frame := range event.Stack().Frames() {
			require.NotEqual(t, "runtime.GC", frame.Func,
				"the trace must end before the heap snapshot's forced GC")
		}
	}
}

// TestHeapSnapshotsLeaveProfileBeforeStop checks that a worker which never
// reaches its deferred profile writer, because it was killed, still leaves a
// complete heap profile, including when it is killed before the first tick.
func TestHeapSnapshotsLeaveProfileBeforeStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "memory.pprof")
		stop := syncutil.StartHeapSnapshots(path, time.Minute)
		defer stop()

		requireGzipProfile(t, path)

		for range 2 {
			// Each tick must replace the previous profile, not keep it.
			require.NoError(t, os.WriteFile(path, []byte("stale"), 0o600))
			time.Sleep(time.Minute)
			synctest.Wait()
			requireGzipProfile(t, path)
		}
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1, "snapshots replace the profile without leaving temporary files")
	})
}

func requireGzipProfile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err, "%s must be a complete gzip-encoded profile", path)
	profile, err := io.ReadAll(compressed)
	require.NoError(t, err)
	assert.NotEmpty(t, profile)
}

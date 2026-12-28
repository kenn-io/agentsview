// Package coretest opens archive cores for tests. Packages below archivedb use
// it, because dbtest imports archivedb and would close an import cycle.
package coretest

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
	_ "time/tzdata" // Windows has no zone database, and -trimpath hides the one in GOROOT.

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

// MkdirTempWithCleanup creates a temporary directory and registers
// a cleanup that retries os.RemoveAll on Windows where SQLite WAL
// and mmap'd database files can remain briefly locked after the
// owning *sql.DB has been closed. When the first removal fails, a
// runtime.GC() runs so any finalizer-driven stmt cleanup in
// mattn/go-sqlite3 releases its file handles before the retries.
func MkdirTempWithCleanup(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	tb.Cleanup(func() {
		if os.RemoveAll(dir) == nil {
			return
		}
		runtime.GC()
		assert.EventuallyWithT(tb, func(collect *assert.CollectT) {
			assert.NoError(collect, os.RemoveAll(dir))
		}, 10*time.Second, 25*time.Millisecond, "removing temp dir %s", dir)
	})
	return dir
}

// Open creates a temporary archive and closes it when the test completes.
func Open(tb testing.TB) *db.DB {
	tb.Helper()
	RouteBenchmarkLogs(tb)
	return OpenAt(tb, filepath.Join(MkdirTempWithCleanup(tb), "test.db"))
}

// RouteBenchmarkLogs sends the package's global log output through the
// benchmark's own output for its duration. go test prints a benchmark's
// name before the timed loop and its numbers after, so a log line
// written straight to stderr in between (the slow InsertMessages
// warning during fixture seeding on a busy runner) splits the result
// line and the bench gate rejects the capture. Output written through
// b.Output is printed after the result line instead. Tests are left
// alone: parallel tests share the one global logger, so a per-test swap
// could point it at a test that has already finished.
func RouteBenchmarkLogs(tb testing.TB) {
	tb.Helper()
	b, ok := tb.(*testing.B)
	if !ok {
		return
	}
	prev := log.Writer()
	log.SetOutput(b.Output())
	b.Cleanup(func() { log.SetOutput(prev) })
}

// OpenAt opens the archive at path, creating it from the shared current-schema
// template when it does not exist. It closes the archive when the test completes.
func OpenAt(tb testing.TB, path string) *db.DB {
	tb.Helper()
	d := OpenUnmanaged(tb, path, "test db")
	tb.Cleanup(func() { require.NoError(tb, d.Close()) })
	return d
}

// OpenUnmanaged opens the archive at path like OpenAt and leaves closing it to
// the caller. label names the archive in a failure.
func OpenUnmanaged(tb testing.TB, path, label string) *db.DB {
	tb.Helper()
	open := func() (*db.DB, error) { return db.Open(tb.Context(), path) }
	if ensureAt(tb, path) {
		open = func() (*db.DB, error) { return db.OpenPreparedTestDB(path) }
	}
	d, err := open()
	require.NoError(tb, err, "opening %s", label)
	return d
}

// FixtureDir holds fixtures that tests of one package share. Main removes it.
var FixtureDir string

// Main runs a package's tests with the usage cache in a directory of their own.
func Main(m *testing.M) {
	var err error
	FixtureDir, err = os.MkdirTemp("", "agentsview-db-fixtures-*")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("CACHE_DIRECTORY", filepath.Join(FixtureDir, "cache")); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(FixtureDir)
	os.Exit(code)
}

// EnsureAt creates a current-schema SQLite test database at path when it
// does not already exist. Existing files are left intact so callers can reopen
// and add more fixture rows without losing earlier writes.
func EnsureAt(tb testing.TB, path string) {
	tb.Helper()
	ensureAt(tb, path)
}

// Only a fresh template copy can skip migrations on its first open.
func ensureAt(tb testing.TB, path string) bool {
	tb.Helper()
	return ensureAtWith(tb, path, func(path string) error {
		return CopyTemplate(tb, path)
	})
}

func ensureAtWith(
	tb testing.TB, path string, copyTemplate func(string) error,
) bool {
	tb.Helper()
	_, err := os.Stat(path)
	if err == nil {
		return false
	}
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(tb, err, "checking test db %s", path)
	}
	if err := copyTemplate(path); err != nil {
		// The shared template is only a setup-cost optimization.
		// Never let a template failure poison every test in the
		// binary; build this database from scratch instead.
		tb.Logf("test db template unavailable, creating %s from scratch: %v",
			path, err)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(path + suffix)
		}
		d, openErr := db.Open(tb.Context(), path)
		require.NoError(tb, openErr, "creating test db from scratch")
		if closeErr := d.Close(); closeErr != nil {
			require.NoError(tb, closeErr, "closing scratch test db")
		}
		return false
	}
	return true
}

var (
	templateOnce  sync.Once
	templateFiles map[string][]byte
	errTemplate   error
)

// CopyTemplate writes a new archive with the current schema to dst.
func CopyTemplate(tb testing.TB, dst string) error {
	tb.Helper()
	templateOnce.Do(func() {
		templateFiles, errTemplate = buildTemplate(tb.Context())
	})
	if errTemplate != nil {
		return errTemplate
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("creating test db dir: %w", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, ok := templateFiles[suffix]
		if !ok {
			continue
		}
		if err := os.WriteFile(dst+suffix, data, 0o600); err != nil {
			return fmt.Errorf("writing test db copy %s: %w", dst+suffix, err)
		}
	}
	return nil
}

func buildTemplate(ctx context.Context) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "agentsview-coretest-template-*")
	if err != nil {
		return nil, fmt.Errorf("creating db template dir: %w", err)
	}
	defer os.RemoveAll(dir)

	path := filepath.Join(dir, "test.db")
	template, err := db.Open(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("opening db template: %w", err)
	}
	// Checkpointing keeps the copied template compact, but it is best-effort:
	// the copy below carries the -wal/-shm files along, so a checkpoint that
	// cannot finish in time must not fail the build. The generous deadline only
	// guards against a hung checkpoint on slow Windows CI disks.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := template.CheckpointWALTruncate(ctx); err != nil {
		fmt.Fprintf(os.Stderr,
			"coretest: template wal checkpoint failed, copying wal as-is: %v\n",
			err)
	}
	if err := template.Close(); err != nil {
		return nil, fmt.Errorf("closing db template: %w", err)
	}

	files := make(map[string][]byte, 3)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("reading db template %s: %w", path+suffix, err)
		}
		files[suffix] = data
	}
	return files, nil
}

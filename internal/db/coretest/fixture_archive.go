package coretest

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// Fixture is an archive that the tests of one package seed once and then copy.
type Fixture struct {
	Name string
	Seed func(testing.TB, *db.DB)

	once sync.Once
	path string
}

// Open opens a copy of the seeded archive and closes it when the test ends.
func (f *Fixture) Open(tb testing.TB) *db.DB {
	tb.Helper()
	d := f.OpenAt(tb, filepath.Join(tb.TempDir(), "test.db"))
	tb.Cleanup(func() { require.NoError(tb, d.Close()) })
	return d
}

// OpenAt copies the seeded archive to dst and opens it. The caller closes it.
func (f *Fixture) OpenAt(tb testing.TB, dst string) *db.DB {
	tb.Helper()
	f.once.Do(func() { f.path = f.build(tb) })
	for _, suffix := range []string{"", "-wal", "-shm"} {
		require.NoError(tb,
			CopyTemplateDBFile(f.path+suffix, dst+suffix, suffix == ""),
			"copy %s fixture %q", f.Name, suffix)
	}
	d, err := db.OpenPreparedTestDB(dst)
	require.NoError(tb, err, "open %s fixture", f.Name)
	return d
}

func (f *Fixture) build(tb testing.TB) string {
	tb.Helper()
	dir := filepath.Join(FixtureDir, f.Name)
	require.NoError(tb, os.MkdirAll(dir, 0o700), "create %s fixture dir", f.Name)
	path := filepath.Join(dir, "test.db")
	require.NoError(tb, CopyTemplate(tb, path), "copy base db template for %s fixture", f.Name)
	d, err := db.OpenPreparedTestDB(path)
	require.NoError(tb, err, "open %s template", f.Name)
	f.Seed(tb, d)
	ctx, cancel := context.WithTimeout(tb.Context(), 30*time.Second)
	defer cancel()
	require.NoError(tb, d.CheckpointWALTruncate(ctx), "checkpoint %s template", f.Name)
	require.NoError(tb, d.Close(), "close %s template", f.Name)
	return path
}

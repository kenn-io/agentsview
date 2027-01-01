package archivebackup

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestFreezerRefusesASnapshotThatMissesAWrite(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "before", "project")
	endedEarly := func(ctx context.Context) (func(), error) {
		release, err := d.HoldForBackup(ctx, func() (bool, error) { return false, nil })
		if err == nil {
			release()
		}
		return func() {}, err
	}
	link := filepath.Join(t.TempDir(), "sessions.db")
	if err := os.Symlink(d.Path(), link); err != nil {
		t.Logf("not testing a symlinked database: %v", err)
		link = d.Path()
	}
	for i, path := range []string{d.Path(), link} {
		f := &freezer{freeze: endedEarly, dbPath: path, collect: nothingToCollect}
		require.NoError(t, f.Begin(t.Context()))
		require.NoError(t, f.End(t.Context()))

		require.NoError(t, f.Begin(t.Context()))
		coretest.InsertSession(t, d, fmt.Sprintf("during-%d", i), "project")
		require.ErrorContains(t, f.End(t.Context()), "the archive changed")
	}
}

func TestCollectFilesKeepsImagesThatAgentsViewRemovesLater(t *testing.T) {
	t.Parallel()
	dataDir, files := t.TempDir(), filepath.Join(t.TempDir(), "files")
	assets := filepath.Join(dataDir, "assets")
	require.NoError(t, os.Mkdir(assets, 0o700))
	image := filepath.Join(assets, "image.png")
	for path, content := range map[string]string{
		filepath.Join(dataDir, identityName): "identity", image: "image", image + ".tmp-123": "half an im",
	} {
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	for range 2 {
		later, err := collectFiles(dataDir, files)
		require.NoError(t, err)
		require.NoError(t, later())
	}
	live, err := os.ReadFile(image)
	require.NoError(t, err)
	require.Equal(t, "image", string(live))

	require.NoError(t, os.Remove(image))
	kept, err := os.ReadFile(filepath.Join(files, "assets", "image.png"))
	require.NoError(t, err)
	require.Equal(t, "image", string(kept))
	require.NoFileExists(t, filepath.Join(files, "assets", "image.png.tmp-123"))
	require.FileExists(t, filepath.Join(files, identityName))
}

func nothingToCollect() (func() error, error) { return func() error { return nil }, nil }

func TestFreezerCollectsFilesBeforeAgentsViewCanRemoveThem(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	var steps []string
	f := &freezer{
		dbPath: d.Path(),
		freeze: func(context.Context) (func(), error) {
			return func() { steps = append(steps, "release") }, nil
		},
		collect: func() (func() error, error) {
			steps = append(steps, "link")
			return func() error { steps = append(steps, "copy"); return nil }, nil
		},
	}
	require.NoError(t, d.CheckpointWALTruncate(t.Context()))
	require.NoError(t, f.Begin(t.Context()))
	require.NoError(t, f.End(t.Context()))
	require.Equal(t, []string{"link", "release", "copy"}, steps)
}

func TestOpenOrInitNeverTouchesFilesItDidNotCreate(t *testing.T) {
	t.Parallel()
	taken := t.TempDir()
	marker := filepath.Join(taken, markerName)
	require.NoError(t, os.WriteFile(marker, []byte("my notes"), 0o600))
	_, err := openOrInit(taken)
	require.ErrorContains(t, err, "not a repository")
	content, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "my notes", string(content))
}

func TestOpenOrInitFinishesAnInterruptedCreation(t *testing.T) {
	t.Parallel()
	path := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(path, "."+markerName+".tmp-1"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(path, markerName), []byte(markerContent), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(path, "snapshots"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(path, "staging"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "staging", "config.toml.tmp-1"), []byte("repo"), 0o600))
	_, err := openOrInit(path)
	require.NoError(t, err)
	_, err = open(path)
	require.NoError(t, err)
}

func TestRestoreRefusesATableWithMissingRows(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	conn, err := sql.Open(db.SQLiteArchiveDriverName, path)
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE messages (id INTEGER PRIMARY KEY, session_id TEXT, content TEXT);
		CREATE INDEX messages_session ON messages (session_id);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 10)
		INSERT INTO messages SELECT i, 's', 'text' FROM n;`)
	require.NoError(t, err)
	var root, pageSize int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		"SELECT rootpage, (SELECT page_size FROM pragma_page_size) FROM sqlite_master WHERE name = 'messages'").Scan(&root, &pageSize))
	require.NoError(t, conn.Close())
	require.NoError(t, finishCopy(t.Context(), path))

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{0, 7}, (root-1)*pageSize+3) // the number of rows in the page
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.ErrorContains(t, finishCopy(t.Context(), path), "table messages holds 7 rows, but its index messages_session lists 10")
}

func TestLinkImagesFindsTheMarkerOfAnImageRemovedMeanwhile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	image := filepath.Join(dir, "image.png")
	require.NoError(t, os.WriteFile(image, []byte("image"), 0o600))
	var linked []string
	require.NoError(t, linkImages(dir, func(name string) error {
		if len(linked) == 0 && filepath.Base(name) == "image.png" {
			require.NoError(t, os.WriteFile(image+".evicted", nil, 0o600))
			require.NoError(t, os.Remove(image))
			return os.ErrNotExist
		}
		linked = append(linked, filepath.Base(name))
		return nil
	}))
	require.Equal(t, []string{"image.png.evicted"}, linked)
}

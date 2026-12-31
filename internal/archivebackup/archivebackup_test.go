package archivebackup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestFreezerRefusesASnapshotThatMissesAWrite(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "before", "project")
	endedEarly := func(ctx context.Context) (func(), error) {
		release, err := d.FreezeForBackup(ctx)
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
		f := &freezer{freeze: endedEarly, dbPath: path, frozen: func() error { return nil }}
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
		require.NoError(t, collectFiles(dataDir, files))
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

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
		f := &freezer{freeze: endedEarly, dbPath: path}
		require.NoError(t, f.Begin(t.Context()))
		require.NoError(t, f.End(t.Context()))

		require.NoError(t, f.Begin(t.Context()))
		coretest.InsertSession(t, d, fmt.Sprintf("during-%d", i), "project")
		require.ErrorContains(t, f.End(t.Context()), "the archive changed")
	}
}

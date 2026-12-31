package archivebackup

import (
	"context"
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
	f := &freezer{freeze: endedEarly, wal: d.Path() + "-wal"}

	require.NoError(t, f.Begin(t.Context()))
	require.NoError(t, f.End(t.Context()))

	require.NoError(t, f.Begin(t.Context()))
	coretest.InsertSession(t, d, "during", "project")
	require.ErrorContains(t, f.End(t.Context()), "the archive changed")
}

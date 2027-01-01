package db

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchRepairYieldsToChangedPaths(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d, err := Open(ctx, filepath.Join(t.TempDir(), "archive.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, d.Close()) })
		d.MessageFTSRepairPending.Store(true)
		batches := 0
		d.SetRepairBatchHookForTest(func() {
			batches++
			if batches == 1 {
				d.MessageFTSRepairPending.Store(true)
			}
		})
		release := d.HoldSearchRepair()
		defer release()
		inner := d.HoldSearchRepair()
		done := make(chan error, 1)
		go func() { done <- d.RepairMessageFTS(ctx) }()
		synctest.Wait()
		inner()
		synctest.Wait()
		assert.Zero(t, batches)

		// End one save and start the next before the repair can recheck.
		g := &d.searchRepair
		g.mu.Lock()
		close(g.released)
		g.released = make(chan struct{})
		g.mu.Unlock()
		synctest.Wait()
		assert.Equal(t, 1, batches)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

package sync

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func sessionIDs(sessions []db.Session) []string {
	ids := make([]string, 0, len(sessions))
	for _, s := range sessions {
		ids = append(ids, s.ID)
	}
	return ids
}

func runSyncAndAssert(t *testing.T, engine *Engine, want SyncStats) SyncStats {
	t.Helper()
	stats := engine.SyncAll(t.Context(), nil)
	diff := cmp.Diff(want, stats, cmpopts.IgnoreUnexported(SyncStats{}))
	require.Empty(t, diff, "SyncAll() mismatch (-want +got):\n%s", diff)
	return stats
}

package artifact

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepeatExportReportsRejection(t *testing.T) {
	t.Parallel()
	database := testExportDB(t)
	store := newTestArtifactStore(t)
	seedSession(t, database, "invalid~native", "alpha")
	first, _, err := drainArtifactSyncExports(t.Context(), database, store, contractOrigin, false)
	require.NoError(t, err)
	require.Len(t, first.Omitted, 1)
	next, _, err := drainArtifactSyncExports(t.Context(), database, store, contractOrigin, false)
	require.NoError(t, err)
	require.Equal(t, first.Omitted, next.Omitted)
}

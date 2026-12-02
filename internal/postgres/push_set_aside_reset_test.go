package postgres

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestWatermarkResetPreservesSetAside(t *testing.T) {
	local, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "local.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, local.SetSyncState(t.Context(), setAsideStateKey, `{"session":{"Failures":2}}`))
	require.NoError(t, clearPushState(t.Context(), local))
	entries, err := readSetAsideSessions(t.Context(), local)
	require.NoError(t, err)
	require.Equal(t, 2, entries["session"].Failures)
	require.NoError(t, clearPushIdentityState(t.Context(), local))
	entries, err = readSetAsideSessions(t.Context(), local)
	require.NoError(t, err)
	require.Empty(t, entries)
}

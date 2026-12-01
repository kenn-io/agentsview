package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRemoteSyncStatusPersistsAndRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	database, err := Open(t.Context(), path)
	require.NoError(t, err)
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), "host-a", first, ""))
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), "host-a", first.Add(time.Hour), "failed"))
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), "host-b", first, "offline"))
	require.NoError(t, database.Close())
	database, err = Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	statuses, err := database.RemoteSyncStatuses(t.Context(), []string{"host-a", " host-a ", "host-b", "host-c"})
	require.NoError(t, err)
	require.Equal(t, RemoteSyncStatus{LastSync: first.Format(time.RFC3339), LastError: "failed"}, statuses["host-a"])
	require.Equal(t, statuses["host-a"], statuses[" host-a "])
	require.Equal(t, RemoteSyncStatus{LastError: "offline"}, statuses["host-b"])
	require.NotContains(t, statuses, "host-c")
	second := first.Add(2 * time.Hour)
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), "host-a", second, ""))
	statuses, err = database.RemoteSyncStatuses(t.Context(), []string{"host-a"})
	require.NoError(t, err)
	require.Equal(t, RemoteSyncStatus{LastSync: second.Format(time.RFC3339)}, statuses["host-a"])
}

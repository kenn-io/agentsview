package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRemoteSyncStatusHonorsCanceledWriter(t *testing.T) {
	database, err := Open(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	database.mu.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() { done <- database.RecordRemoteSyncOutcome(ctx, "host-a", time.Now(), "failed") }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		database.mu.Unlock()
		<-done
		t.Fatal("status write waited on the lock after cancellation")
	}
	database.mu.Unlock()
}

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
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.Equal(t, RemoteSyncStatus{LastSync: first.Format(time.RFC3339), LastError: "failed"}, statuses["host-a"])
	require.Equal(t, RemoteSyncStatus{LastError: "offline"}, statuses["host-b"])
	require.NotContains(t, statuses, "host-c")
	second := first.Add(2 * time.Hour)
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), "host-a", second, ""))
	statuses, err = database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.Equal(t, RemoteSyncStatus{LastSync: second.Format(time.RFC3339)}, statuses["host-a"])
}

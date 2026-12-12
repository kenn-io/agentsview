package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckoutRemoteSnapshotMigration(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	path := source.Path()
	s, observation := repositorySession("migration-session", "sample", "https://example.com/team/sample.git")
	require.NoError(t, source.UpsertSessionWithProjectIdentity(ctx, s, observation, s.Project))
	var remote string
	require.NoError(t, source.Reader().QueryRowContext(ctx, `SELECT checkout_remote FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote))
	require.NoError(t, source.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `ALTER TABLE session_project_identity_snapshots DROP COLUMN checkout_remote`)
		return err
	}))
	require.NoError(t, source.Close())

	// Rebuilds read old archives before a writable open can migrate them.
	destination := testDB(t)
	require.NoError(t, destination.UpsertSession(ctx, s))
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	require.NoError(t, destination.Reader().QueryRowContext(ctx, `SELECT checkout_remote FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote))
	require.Empty(t, remote)
	copied, err := destination.ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
	require.NoError(t, err)
	require.Equal(t, observation.GitRemote, copied[s.ID].GitRemote)

	upgraded, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	require.NoError(t, upgraded.Reader().QueryRowContext(ctx, `SELECT checkout_remote FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote))
	require.Empty(t, remote)
	snapshots, err := upgraded.ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
	require.NoError(t, err)
	require.Contains(t, snapshots, s.ID)
	require.Equal(t, observation.GitRemote, snapshots[s.ID].GitRemote)
}

package db

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCopyOrphanedSnapshotsKeepsPathExact(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, path, "source")
	for _, id := range []string{"verified", "legacy"} {
		require.NoError(t, source.UpsertSession(ctx, Session{ID: id, Project: "app", Machine: "local", Agent: "codex"}))
	}
	_, err := source.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET path_exact = 1 WHERE session_id = 'verified'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	destination := testDBAtPath(t, filepath.Join(dir, "destination.db"), "destination")
	_, err = destination.CopyOrphanedDataFrom(ctx, path)
	require.NoError(t, err)
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	for id, want := range map[string]int{"verified": 1, "legacy": 0} {
		var got int
		require.NoError(t, destination.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&got))
		require.Equal(t, want, got, id)
	}
}

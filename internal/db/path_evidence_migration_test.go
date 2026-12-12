package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacySnapshotPathEvidenceRemainsUnknown(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "legacy")
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "legacy", Project: "app", Machine: "local", Agent: "codex", Cwd: "/old/app"}))
	require.NoError(t, d.Close())
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `ALTER TABLE session_project_identity_snapshots DROP COLUMN path_exact`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	d, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	var exact bool
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = 'legacy'`).Scan(&exact))
	require.False(t, exact)
}

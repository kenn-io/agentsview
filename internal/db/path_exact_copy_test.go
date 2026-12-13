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
	// A legacy Codex page copies under a new ID, so its snapshot is inserted
	// from the source's by the mapped-orphan path.
	insertSession(t, source, "codex:"+legacyRoll1, "app", func(s *Session) {
		s.Agent = "codex"
		s.Cwd = "/work/app"
		s.FilePath = legacyPageFile(legacyRoll1)
	})
	_, err := source.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET path_exact = 1 WHERE session_id = ?`, "codex:"+legacyRoll1)
	require.NoError(t, err)
	// A partially reparsed archive can have the new column while retaining its
	// old data version; version 133 still requires legacy page ID mapping.
	_, err = source.getWriter().ExecContext(ctx, `PRAGMA user_version = 133`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	destination := testDBAtPath(t, filepath.Join(dir, "destination.db"), "destination")
	t.Cleanup(func() { _ = destination.Close() })
	insertSession(t, destination, "codex:"+legacyThread, "app", func(s *Session) { s.Agent = "codex" })
	_, err = destination.CopyOrphanedDataFrom(ctx, path)
	require.NoError(t, err)
	var mapped int
	require.NoError(t, destination.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, "codex:"+legacyThread+"_"+legacyRoll1).Scan(&mapped))
	require.Equal(t, 1, mapped)
}

// A rebuild writes fresh snapshots, then copies the archive's over them. A
// verified fresh row keeps its proof only where the archive holds the same root.
func TestCopySnapshotsKeepsFreshPathExactForSameRoot(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, path, "source")
	destination := testDBAtPath(t, filepath.Join(dir, "destination.db"), "destination")
	t.Cleanup(func() { _ = destination.Close() })
	for id, tc := range map[string]struct{ archived, repo string }{
		"same": {"/work/app", ""}, "moved": {"/work/old", ""}, "checkout": {"/work/app", "/work/app"},
	} {
		require.NoError(t, source.UpsertSession(ctx, Session{ID: id, Project: "app", Machine: "local", Agent: "claude", Cwd: "/work/app"}))
		_, err := source.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = ?, repository_path = ?, path_exact = 0 WHERE session_id = ?`, tc.archived, tc.repo, id)
		require.NoError(t, err)
		require.NoError(t, destination.UpsertSession(ctx, Session{ID: id, Project: "app", Machine: "local", Agent: "claude", Cwd: "/work/app"}))
		_, err = destination.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = '/work/app', path_exact = 1 WHERE session_id = ?`, id)
		require.NoError(t, err)
	}
	for _, id := range []string{"verified-orphan", "legacy-orphan"} {
		require.NoError(t, source.UpsertSession(ctx, Session{ID: id, Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}))
	}
	_, err := source.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET path_exact = 1 WHERE session_id = 'verified-orphan'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	_, err = destination.CopyOrphanedDataFrom(ctx, path)
	require.NoError(t, err)
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	for id, want := range map[string]int{"same": 1, "moved": 0, "checkout": 0, "verified-orphan": 1, "legacy-orphan": 0} {
		var got int
		require.NoError(t, destination.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&got))
		require.Equal(t, want, got, id)
	}
}

func TestCopySnapshotsKeepsSourceRemoteOverCheckout(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, path, "source")
	destination := testDBAtPath(t, filepath.Join(dir, "destination.db"), "destination")
	t.Cleanup(func() { _ = destination.Close() })
	oldURL := "https://example.com/old/repo.git"
	newURL := "https://example.com/new/repo.git"
	for _, tc := range []struct{ id, recorded, want string }{
		{"checkout", "", newURL},
		{"already-recorded", newURL, newURL},
		{"different-source", oldURL, oldURL},
	} {
		session := Session{ID: tc.id, Project: tc.id, Machine: "local", Agent: "codex", Cwd: "/work/app"}
		require.NoError(t, source.UpsertSession(ctx, session))
		_, err := source.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = ?, git_remote = ?, recorded_git_remote = ?, remote_resolution = 'resolved', path_exact = 0 WHERE session_id = ?`, session.Cwd, oldURL, tc.recorded, tc.id)
		require.NoError(t, err)
		require.NoError(t, destination.UpsertSession(ctx, session))
		_, err = destination.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = ?, git_remote = ?, recorded_git_remote = ?, remote_resolution = 'resolved', path_exact = 1 WHERE session_id = ?`, session.Cwd, newURL, newURL, tc.id)
		require.NoError(t, err)
	}
	require.NoError(t, source.Close())
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	for id, want := range map[string]string{"checkout": newURL, "already-recorded": newURL, "different-source": oldURL} {
		var remote, recorded string
		require.NoError(t, destination.getReader().QueryRowContext(ctx, `SELECT git_remote, recorded_git_remote FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&remote, &recorded))
		require.Equal(t, want, remote, id)
		require.Equal(t, want, recorded, id)
	}
}

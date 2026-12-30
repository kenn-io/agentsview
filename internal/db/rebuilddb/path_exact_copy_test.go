package rebuilddb

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// A rebuild writes fresh snapshots, then copies the archive's over them. A
// verified fresh row keeps its proof only where the archive holds the same root.
func TestCopySnapshotsKeepsFreshPathExactForSameRoot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, path, "source")
	destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "destination"))
	t.Cleanup(func() { _ = destination.Close() })
	type pathCase struct {
		archived, repo, freshRoot, freshRepo, freshWorktree, wantRoot string
		wantExact                                                     int
	}
	cases := map[string]pathCase{
		"same":              {archived: "/work/app", freshRoot: "/work/app", wantRoot: "/work/app", wantExact: 1},
		"moved":             {archived: "/work/old", freshRoot: "/work/app", wantRoot: "/work/old"},
		"checkout":          {archived: "/work/app", repo: "/work/app", freshRoot: "/work/app", wantRoot: "/work/app"},
		"verified-checkout": {archived: "/work/app", repo: "/work/app", freshRoot: "/work/app", freshRepo: "/work/app", freshWorktree: "/work/app", wantRoot: "/work/app", wantExact: 1},
	}
	if runtime.GOOS != "windows" {
		cases["backslash"] = pathCase{archived: `/work/a\b`, freshRoot: "/work/a", freshRepo: "/work/a", wantRoot: `/work/a\b`}
		cases["child"] = pathCase{archived: "/work/a/b", freshRoot: "/work/a", freshRepo: "/work/a", wantRoot: "/work/a", wantExact: 1}
	}
	for id, tc := range cases {
		require.NoError(t, source.UpsertSession(ctx, db.Session{ID: id, Project: "app", Machine: "local", Agent: "grok", Cwd: tc.archived}))
		_, err := source.Writer().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = ?, repository_path = ?, path_exact = 0 WHERE session_id = ?`, tc.archived, tc.repo, id)
		require.NoError(t, err)
		require.NoError(t, destination.UpsertSession(ctx, db.Session{ID: id, Project: "app", Machine: "local", Agent: "grok", Cwd: tc.freshRoot}))
		_, err = destination.Writer().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = ?, repository_path = ?, worktree_root_path = ?, path_exact = 1 WHERE session_id = ?`, tc.freshRoot, tc.freshRepo, tc.freshWorktree, id)
		require.NoError(t, err)
	}
	for _, id := range []string{"verified-orphan", "legacy-orphan"} {
		require.NoError(t, source.UpsertSession(ctx, db.Session{ID: id, Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}))
	}
	_, err := source.Writer().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET path_exact = 1 WHERE session_id = 'verified-orphan'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	_, err = destination.CopyOrphanedDataFrom(ctx, path)
	require.NoError(t, err)
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	for id, tc := range cases {
		var root string
		var got int
		require.NoError(t, destination.Reader().QueryRowContext(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&root, &got))
		require.Equal(t, tc.wantRoot, root, id)
		require.Equal(t, tc.wantExact, got, id)
	}
	for id, want := range map[string]int{"verified-orphan": 1, "legacy-orphan": 0} {
		var got int
		require.NoError(t, destination.Reader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&got))
		require.Equal(t, want, got, id)
	}
}

func TestCopySnapshotsKeepsSourceRemoteOverCheckout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, path, "source")
	destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "destination.db"), "destination"))
	t.Cleanup(func() { _ = destination.Close() })
	oldURL := "https://example.com/old/repo.git"
	newURL := "https://example.com/new/repo.git"
	cases := []struct {
		id, recorded, want, wantRecorded string
		archivedExact, freshExact        bool
	}{
		{id: "checkout", want: newURL, wantRecorded: newURL, archivedExact: true, freshExact: true},
		{id: "already-recorded", recorded: newURL, want: newURL, wantRecorded: newURL, freshExact: true},
		{id: "different-source", recorded: oldURL, want: oldURL, wantRecorded: oldURL, freshExact: true},
		{id: "nested-unverified", want: newURL, wantRecorded: newURL},
		{id: "verified-archive", want: oldURL, wantRecorded: newURL, archivedExact: true},
	}
	for _, tc := range cases {
		cwd := "/work/app"
		if !tc.freshExact {
			cwd += "/sub"
		}
		session := db.Session{ID: tc.id, Project: tc.id, Machine: "local", Agent: "codex", Cwd: cwd}
		require.NoError(t, source.UpsertSession(ctx, session))
		_, err := source.Writer().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = '/work/app', git_remote = ?, recorded_git_remote = ?, remote_resolution = 'resolved', path_exact = ? WHERE session_id = ?`, oldURL, tc.recorded, tc.archivedExact, tc.id)
		require.NoError(t, err)
		require.NoError(t, destination.UpsertSession(ctx, session))
		_, err = destination.Writer().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = '/work/app', git_remote = ?, recorded_git_remote = ?, remote_resolution = 'resolved', path_exact = ? WHERE session_id = ?`, newURL, newURL, tc.freshExact, tc.id)
		require.NoError(t, err)
		if tc.id == "nested-unverified" {
			require.NoError(t, db.ReconcileProjectIdentityAggregateKeyExec(ctx, source.Writer(), "local", "/work/app", oldURL, []string{tc.id}))
			require.NoError(t, db.ReconcileProjectIdentityAggregateKeyExec(ctx, destination.Writer(), "local", "/work/app", newURL, []string{tc.id}))
		}
	}
	require.NoError(t, source.Close())
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	for _, tc := range cases {
		var remote, recorded string
		require.NoError(t, destination.Reader().QueryRowContext(ctx, `SELECT git_remote, recorded_git_remote FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&remote, &recorded))
		require.Equal(t, tc.want, remote, tc.id)
		require.Equal(t, tc.wantRecorded, recorded, tc.id)
	}
	observations, err := destination.ListProjectIdentityObservations(ctx, []string{"nested-unverified"})
	require.NoError(t, err)
	require.Len(t, observations, 1)
	require.Equal(t, newURL, observations[0].GitRemote)
}

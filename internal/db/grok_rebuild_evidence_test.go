//go:build !windows

package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestGrokRebuildSeparatesBackslashFolderFromChild(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, path, "source")
	destination := testDBAtPath(t, filepath.Join(dir, "destination.db"), "destination")
	t.Cleanup(func() { _ = destination.Close() })
	for id, archived := range map[string]string{"backslash": `/work/a\b`, "child": "/work/a/b"} {
		s := Session{ID: id, Project: "app", Machine: "local", Agent: "grok", Cwd: archived}
		require.NoError(t, source.UpsertSession(ctx, s))
		_, err := source.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = ?, path_exact = 0 WHERE session_id = ?`, archived, id)
		require.NoError(t, err)
		if id == "backslash" {
			s.Cwd = "/work/a"
		}
		require.NoError(t, destination.UpsertSession(ctx, s))
		_, err = destination.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path = '/work/a', repository_path = '/work/a', worktree_root_path = '', path_exact = 1 WHERE session_id = ?`, id)
		require.NoError(t, err)
	}
	require.NoError(t, source.Close())
	require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
	for id, want := range map[string]string{"backslash": `/work/a\b`, "child": "/work/a"} {
		var got string
		require.NoError(t, destination.getReader().QueryRowContext(ctx, `SELECT root_path FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&got))
		assert.Equal(t, want, got, id)
	}
}

func TestGrokSourceRootRecoversFilesystemRoot(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	s := Session{ID: "grok:root", Project: "root", Machine: "local", Agent: "grok", Cwd: "/work/project"}
	legacy := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, legacy, s.Project))
	recorded := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: "/", RepositoryPath: "/", PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, recorded))
	var root, repo string
	var exact bool
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT root_path, repository_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&root, &repo, &exact))
	require.Equal(t, "/", root)
	require.Equal(t, "/", repo)
	require.True(t, exact)
}

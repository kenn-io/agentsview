//go:build !windows

package projectdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestGrokSourceRootRecoversFilesystemRoot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	s := db.Session{ID: "grok:root", Project: "root", Machine: "local", Agent: "grok", Cwd: "/work/project"}
	legacy := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, legacy, s.Project))
	recorded := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: "/", RepositoryPath: "/", PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, recorded))
	var root, repo string
	var exact bool
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT root_path, repository_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&root, &repo, &exact))
	require.Equal(t, "/", root)
	require.Equal(t, "/", repo)
	require.True(t, exact)
}

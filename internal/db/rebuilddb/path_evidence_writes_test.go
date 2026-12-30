package rebuilddb

import (
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestOriginMetadataClearsChangedPathEvidence(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	s := db.Session{ID: "devbox~source", Project: "project", Machine: "devbox", Agent: "codex", Cwd: "/old"}
	obs := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, projectdb.New(d.DB).UpsertSessionWithProjectIdentity(ctx, s, obs, s.Project))
	applied, err := d.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{
		Available: true, DatabaseID: "source", Revision: 1, Full: true,
		Sessions: []db.RemoteOriginSessionIdentity{{SessionID: "source", Project: "project", RootPath: "/new", RepositoryPath: "/new"}},
	}, true)
	require.NoError(t, err)
	require.Equal(t, 1, applied)
	var root string
	var exact bool
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&root, &exact))
	require.Equal(t, "/new", root)
	require.False(t, exact)
}

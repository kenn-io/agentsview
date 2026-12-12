package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestPathEvidenceClearedByChangedWrites(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"devbox~incremental", "devbox~imported"} {
		s := Session{ID: id, Project: "project", Machine: "devbox", Agent: "claude", Cwd: "/old"}
		obs := export.ProjectIdentityObservation{SessionID: id, Project: "project", Machine: "devbox", RootPath: "/old", PathExact: true, ObservedAt: time.Now()}
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, obs, "project"))
	}
	obs := export.ProjectIdentityObservation{SessionID: "devbox~incremental", Project: "project", Machine: "devbox", RootPath: "/new", GitRemote: "https://example.com/org/repo.git", SourceRecorded: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	_, err := d.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{Available: true, DatabaseID: "source", Revision: 1, Full: true, Sessions: []RemoteOriginSessionIdentity{{SessionID: "imported", Project: "project", RootPath: "/new", RepositoryPath: "/new"}}}, true)
	require.NoError(t, err)
	for _, id := range []string{"devbox~incremental", "devbox~imported"} {
		var root string
		var exact bool
		require.NoError(t, d.getReader().QueryRow(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&root, &exact))
		require.Equal(t, "/new", root, id)
		require.False(t, exact, id)
	}
}

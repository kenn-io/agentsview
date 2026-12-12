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
	imported := export.ProjectIdentityObservation{SessionID: "devbox~imported", Project: "project", Machine: "devbox", RootPath: "/new", PathExact: true, OriginImported: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, imported))
	for _, id := range []string{"devbox~incremental", "devbox~imported"} {
		var root string
		var exact bool
		require.NoError(t, d.getReader().QueryRow(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, id).Scan(&root, &exact))
		require.Equal(t, "/new", root, id)
		require.False(t, exact, id)
	}
}

// A stored path that matches what the source records is verified by that
// source; one the source contradicts stays unknown.
func TestExactObservationVerifiesMatchingStoredRoot(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct {
		id, stored, observed string
		withRemote           bool
		want                 bool
	}{
		{id: "same", stored: "/work/app", observed: "/work/app", want: true},
		{id: "same-remote", stored: "/work/app", observed: "/work/app", withRemote: true, want: true},
		{id: "relocated", stored: "/work/old", observed: "/work/app", want: false},
	} {
		require.NoError(t, d.UpsertSession(ctx, Session{ID: tc.id, Project: "app", Machine: "local", Agent: "claude", Cwd: tc.observed}))
		legacy := export.ProjectIdentityObservation{SessionID: tc.id, Project: "app", Machine: "local", RootPath: tc.stored, ObservedAt: time.Now()}
		if tc.withRemote {
			legacy.GitRemote, legacy.GitRemoteName = "https://example.com/org/app.git", "origin"
			legacy.RemoteResolution = export.ProjectResolutionResolved
		}
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, legacy))
		exact := legacy
		exact.RootPath, exact.PathExact = tc.observed, true
		exact.ObservedAt = legacy.ObservedAt.Add(time.Hour)
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, exact))
		var root string
		var got bool
		require.NoError(t, d.getReader().QueryRow(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&root, &got))
		require.Equal(t, tc.want, got, tc.id)
		require.Equal(t, tc.stored, root, tc.id+": a write never replaces the stored root")
	}
}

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
	s := Session{ID: "devbox~incremental", Project: "project", Machine: "devbox", Agent: "grok", Cwd: "/old"}
	obs := export.ProjectIdentityObservation{SessionID: s.ID, Project: "project", Machine: "devbox", RootPath: "/old", PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, obs, "project"))
	obs = export.ProjectIdentityObservation{SessionID: s.ID, Project: "project", Machine: "devbox", RootPath: "/new", GitRemote: "https://example.com/org/repo.git", SourceRecorded: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	var root string
	var exact bool
	require.NoError(t, d.getReader().QueryRow(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&root, &exact))
	require.Equal(t, "/new", root)
	require.False(t, exact)
}

// A stored path that matches what the source records is verified by that
// source; one the source contradicts stays unknown.
func TestExactObservationVerifiesMatchingStoredRoot(t *testing.T) {
	const stored, renamed = "https://example.com/org/app.git", "https://example.com/org/renamed.git"
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct {
		id, stored, observed string
		withRemote, renamed  bool
		want                 bool
	}{
		{id: "same", stored: "/work/app", observed: "/work/app", want: true},
		{id: "same-remote", stored: "/work/app", observed: "/work/app", withRemote: true, want: true},
		{id: "relocated", stored: "/work/old", observed: "/work/app", want: false},
		{id: "relocated-remote", stored: "/work/old", observed: "/work/app", renamed: true, want: false},
		{id: "trailing-space", stored: "/work/app", observed: "/work/app ", renamed: true, want: false},
		{id: "same-renamed", stored: "/work/app", observed: "/work/app", renamed: true, want: true},
	} {
		require.NoError(t, d.UpsertSession(ctx, Session{ID: tc.id, Project: "app", Machine: "local", Agent: "claude", Cwd: tc.observed}))
		legacy := export.ProjectIdentityObservation{SessionID: tc.id, Project: "app", Machine: "local", RootPath: tc.stored, ObservedAt: time.Now()}
		if tc.renamed {
			legacy.GitRemote = stored
		}
		if tc.withRemote {
			legacy.GitRemote, legacy.GitRemoteName = "https://example.com/org/app.git", "origin"
			legacy.RemoteResolution = export.ProjectResolutionResolved
		}
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, legacy))
		exact := legacy
		exact.RootPath, exact.PathExact = tc.observed, true
		exact.ObservedAt = legacy.ObservedAt.Add(time.Hour)
		if tc.renamed {
			exact.GitRemote, exact.GitRemoteName = renamed, "origin"
		}
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, exact))
		var root, remote string
		var got bool
		require.NoError(t, d.getReader().QueryRow(ctx, `SELECT root_path, git_remote, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&root, &remote, &got))
		require.Equal(t, tc.want, got, tc.id)
		require.Equal(t, tc.stored, root, tc.id+": a write never replaces the stored root")
		switch {
		case !tc.renamed:
		case tc.want:
			require.Equal(t, renamed, remote, tc.id+": a verified path takes the new remote")
		default:
			require.Equal(t, stored, remote, tc.id+": an unverified path keeps the stored remote")
		}
	}
}

// The remote a source recorded is kept apart from the checkout's remote.
func TestSourceRecordedRemoteStaysBesideVerifiedCheckout(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "recorded", Project: "app", Machine: "local", Agent: "claude"}))
	obs := export.ProjectIdentityObservation{SessionID: "recorded", Project: "app", Machine: "local", RootPath: "/work/app", GitRemote: "https://example.com/org/app.git", ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	exact := obs
	exact.GitRemote, exact.GitRemoteName, exact.PathExact = "https://example.com/org/new.git", "origin", true
	exact.ObservedAt = obs.ObservedAt.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, exact))
	obs.SourceRecorded = true
	obs.GitRemote = "https://example.com/org/recorded.git"
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	var recorded, remote string
	var verified bool
	require.NoError(t, d.getWriter().QueryRow(ctx, `SELECT recorded_git_remote, git_remote, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, obs.SessionID).Scan(&recorded, &remote, &verified))
	require.Equal(t, obs.GitRemote, recorded)
	require.Equal(t, "https://example.com/org/new.git", remote)
	require.True(t, verified)
}

func TestRemoteOriginChangeClearsPathEvidence(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	s := Session{ID: "devbox~s", Project: "app", Machine: "devbox", Agent: "claude", Cwd: "/old"}
	obs := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: "/old", PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, obs, "app"))
	tx, err := d.getWriter().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	changed, err := applyOriginSessionTx(ctx, tx, originSessionScope{machine: "devbox", idPrefix: "devbox~"}, nil, RemoteOriginSessionIdentity{SessionID: "s", Project: "app", RootPath: "/new", RepositoryPath: "/new", GitRemote: "https://example.com/org/app.git"})
	require.NoError(t, err)
	require.True(t, changed)
	var root string
	var exact bool
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&root, &exact))
	require.Equal(t, "/new", root)
	require.False(t, exact)
}

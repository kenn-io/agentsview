package remotesync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
)

type directoryLookup struct {
	Source
	found map[string]db.RemoteOriginSessionIdentity
	asked [][]string
}

func (l *directoryLookup) DirectoryIdentities(
	_ context.Context, dirs []string,
) (map[string]db.RemoteOriginSessionIdentity, bool, error) {
	l.asked = append(l.asked, dirs)
	return l.found, true, nil
}

func linkedCheckout(project, remote string) db.RemoteOriginSessionIdentity {
	return db.RemoteOriginSessionIdentity{
		Project: project, RootPath: "/work/wt", RepositoryPath: "/work/" + project,
		WorktreeName: "wt", WorktreeRootPath: "/work/wt", WorktreeRelationship: export.WorktreeLinked,
		GitRemote: remote, GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, RemoteCandidateCount: 1,
	}
}

func TestDirectoryIdentitiesKeepWhatTheSessionRecorded(t *testing.T) {
	t.Parallel()
	const (
		widgets = "https://example.com/acme/widgets.git"
		gadgets = "https://example.com/acme/gadgets.git"
	)
	for _, tt := range []struct {
		name, project, recorded string
		wantProject, wantRepo   string
		wantRemote              string
	}{
		{"folder name", "wt", "", "widgets", "/work/widgets", widgets},
		{"name from the agent", "nightly-review", "", "nightly-review", "/work/widgets", widgets},
		{"same recorded remote", "wt", "git@example.com:acme/widgets.git", "widgets", "/work/widgets", widgets},
		{"folder reused by another repository", "wt", gadgets, "wt", "", gadgets},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			session := db.Session{ID: "devbox~s", Project: tt.project, Machine: "devbox", Agent: "codex", Cwd: "/work/wt"}
			obs := export.WithRecordedGitRemote(export.ProjectIdentityObservation{
				SessionID: session.ID, Project: tt.project, Machine: "devbox", RootPath: "/work/wt",
			}, tt.recorded)
			require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, session, obs, tt.project))
			source := &directoryLookup{found: map[string]db.RemoteOriginSessionIdentity{
				"/work/wt": linkedCheckout("widgets", widgets),
			}}
			prepared := &PreparedRemote{sync: RemoteSync{Host: "devbox", DB: database, Source: source}}

			_, err := prepared.resolveDirectoryIdentities(ctx)
			require.NoError(t, err)

			snapshots, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{session.ID})
			require.NoError(t, err)
			snapshot := snapshots[session.ID]
			assert.Equal(t, tt.wantProject, snapshot.Project)
			assert.Equal(t, tt.wantRepo, snapshot.RepositoryPath)
			want, ok := export.NormalizeGitRemote(tt.wantRemote)
			require.True(t, ok)
			got, ok := export.NormalizeGitRemote(snapshot.GitRemote)
			require.True(t, ok)
			assert.Equal(t, want, got)
		})
	}
}

func TestDirectoryIdentitiesAskAgainOnlyForChangedDirectories(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	add := func(id string) {
		t.Helper()
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: "devbox~" + id, Project: "notes", Machine: "devbox", Agent: "claude", Cwd: "/work/notes",
		}))
	}
	source := &directoryLookup{}
	resolve := func(full bool) {
		t.Helper()
		prepared := &PreparedRemote{sync: RemoteSync{Host: "devbox", DB: database, Source: source, Full: full}}
		_, err := prepared.resolveDirectoryIdentities(ctx)
		require.NoError(t, err)
	}
	add("first")
	resolve(false)
	add("second") // same directory
	resolve(false)
	assert.Len(t, source.asked, 1)
	resolve(true)
	assert.Len(t, source.asked, 2)

	// Once no session uses the directory, a later one asks afresh.
	for _, id := range []string{"first", "second"} {
		require.NoError(t, database.SoftDeleteSession(ctx, "devbox~"+id))
	}
	resolve(false)
	assert.Len(t, source.asked, 2, "nothing to ask")
	add("third")
	resolve(false)
	assert.Len(t, source.asked, 3)
}

// Grok records its checkout folder as the repository, which does not show
// that the folder is a linked worktree of a repository elsewhere.
func TestDirectoryIdentitiesVerifyRecordedCheckoutFolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	session := db.Session{ID: "devbox~grok:s", Project: "wt", Machine: "devbox", Agent: "grok", Cwd: "/work/wt"}
	require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, session, export.ProjectIdentityObservation{
		SessionID: session.ID, Project: "wt", Machine: "devbox", RootPath: "/work/wt",
		RepositoryPath: "/work/wt", WorktreeRootPath: "/work/wt", WorktreeName: "wt",
		WorktreeRelationship: export.WorktreeUnknown,
	}, "wt"))
	source := &directoryLookup{found: map[string]db.RemoteOriginSessionIdentity{
		"/work/wt": linkedCheckout("widgets", "https://example.com/acme/widgets.git"),
	}}
	prepared := &PreparedRemote{sync: RemoteSync{Host: "devbox", DB: database, Source: source}}

	for range 2 {
		_, err := prepared.resolveDirectoryIdentities(ctx)
		require.NoError(t, err)
	}

	stored, err := database.GetSessionFull(ctx, session.ID)
	require.NoError(t, err)
	assert.Equal(t, "widgets", stored.Project)
	snapshots, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{session.ID})
	require.NoError(t, err)
	assert.Equal(t, "/work/widgets", snapshots[session.ID].RepositoryPath)
	assert.Len(t, source.asked, 1, "a verified checkout is not looked up again")
}

func TestDirectoryIdentitiesReplaceEveryFolderName(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, project, cwd, branch, want string }{
		{"branch left in the name", "widgets_feat_login", "/work/widgets-feat-login", "feat/login", "widgets"},
		{"worktree of a subfolder", "wt", "/work/wt/cmd", "", "widgets"},
		{"unnormalized folder", "feature-one", "/work/feature-one", "", "widgets"},
		{"name from the agent", "nightly-review", "/work/wt/cmd", "", "nightly-review"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			items := directoryIdentityItems(t.Context(),
				[]db.RemoteSessionDirectory{{SessionID: "s", Cwd: tt.cwd, Project: tt.project, GitBranch: tt.branch}},
				map[string]db.RemoteOriginSessionIdentity{tt.cwd: linkedCheckout("widgets", "")})
			require.Len(t, items, 1)
			assert.Equal(t, tt.want, items[0].Project)
		})
	}
}

// An older session can keep a folder unresolved because it recorded another
// repository there. That must not hide the folder from a newer session.
func TestDirectoryIdentitiesResolveNewSessionInReusedFolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const widgets = "https://example.com/acme/widgets.git"
	database := dbtest.OpenTestDB(t)
	add := func(id, recorded string) {
		t.Helper()
		session := db.Session{ID: "devbox~" + id, Project: "wt", Machine: "devbox", Agent: "codex", Cwd: "/work/wt"}
		require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, session,
			export.WithRecordedGitRemote(export.ProjectIdentityObservation{
				SessionID: session.ID, Project: "wt", Machine: "devbox", RootPath: "/work/wt",
			}, recorded), "wt"))
	}
	source := &directoryLookup{found: map[string]db.RemoteOriginSessionIdentity{"/work/wt": linkedCheckout("widgets", widgets)}}
	prepared := &PreparedRemote{sync: RemoteSync{Host: "devbox", DB: database, Source: source}}

	add("old", "https://example.com/acme/gadgets.git")
	for range 2 {
		_, err := prepared.resolveDirectoryIdentities(ctx)
		require.NoError(t, err)
	}
	require.Len(t, source.asked, 1)
	add("new", widgets)
	_, err := prepared.resolveDirectoryIdentities(ctx)
	require.NoError(t, err)

	snapshots, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~old", "devbox~new"})
	require.NoError(t, err)
	assert.Equal(t, "/work/widgets", snapshots["devbox~new"].RepositoryPath)
	assert.Empty(t, snapshots["devbox~old"].RepositoryPath)
}

func TestRecordedAnotherRepository(t *testing.T) {
	t.Parallel()
	const widgets = "https://example.com/acme/widgets.git"
	ambiguous := linkedCheckout("gadgets", "")
	ambiguous.RemoteResolution, ambiguous.RemoteCandidateCount = export.ProjectResolutionAmbiguous, 2
	assert.False(t, recordedAnotherRepository(widgets, linkedCheckout("widgets", widgets)))
	assert.False(t, recordedAnotherRepository(widgets, linkedCheckout("widgets", "")), "no remote on disk")
	assert.True(t, recordedAnotherRepository(widgets, linkedCheckout("gadgets", "https://example.com/acme/gadgets.git")))
	assert.True(t, recordedAnotherRepository(widgets, ambiguous), "several remotes and no clear choice")
	assert.False(t, recordedAnotherRepository("", ambiguous), "the session recorded nothing")
}

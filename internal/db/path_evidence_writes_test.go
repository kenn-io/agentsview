package db

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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

func TestLinkedObservationVerifiesStoredPaths(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name, repo, worktree  string
		exact, remote, linked bool
		checkoutRemote        string
	}{
		{name: "live probe", repo: "/main", worktree: "/work", linked: true},
		{name: "verified root", repo: "/work", exact: true, linked: true},
		{name: "different repository", repo: "/other"},
		{name: "verified repository differs from stored root", repo: "/main", exact: true},
		{name: "resolved remote", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/app", linked: true},
		{name: "missing checkout remote", repo: "/work", exact: true, remote: true},
		{name: "conflicting checkout remote", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Session{ID: tc.name, Project: "app", Machine: "local", Agent: "grok", Cwd: "/work"}
			started := time.Now().UTC().Format(time.RFC3339)
			s.StartedAt, s.MessageCount = &started, 1
			stored := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: "/work", RepositoryPath: tc.repo, WorktreeRootPath: tc.worktree, PathExact: tc.exact, ObservedAt: time.Now()}
			if tc.remote {
				stored.GitRemote, stored.GitRemoteName = "https://example.com/org/app.git", "origin"
				stored.RemoteResolution = export.ProjectResolutionResolved
			}
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, stored, s.Project))
			reference := func() export.ProjectReference {
				t.Helper()
				result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
				require.NoError(t, err)
				for _, row := range result.Rows {
					if row.ID == s.ID {
						require.NotNil(t, row.ProjectReference.Identity)
						return row.ProjectReference
					}
				}
				require.FailNow(t, "session missing from export")
				return export.ProjectReference{}
			}
			var remoteKey string
			if tc.remote {
				remoteKey = reference().Identity.RepositoryKey
				require.NotEmpty(t, remoteKey)
			}
			incoming := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: "/work", RepositoryPath: "/main", WorktreeRootPath: "/work", WorktreeRelationship: export.WorktreeLinked, PathExact: true, GitRemote: "https://" + tc.checkoutRemote + ".git", ObservedAt: stored.ObservedAt.Add(time.Hour)}
			if tc.checkoutRemote == "" {
				incoming.GitRemote = ""
			} else {
				incoming.RemoteResolution = export.ProjectResolutionResolved
				incoming.GitRemoteName = "origin"
			}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, incoming))
			var repo, worktree, relationship string
			var exact bool
			require.NoError(t, d.getReader().QueryRow(ctx, `SELECT repository_path, worktree_root_path, worktree_relationship, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&repo, &worktree, &relationship, &exact))
			if tc.linked {
				require.True(t, exact)
				require.Equal(t, "/main", repo)
				require.Equal(t, "/work", worktree)
				require.Equal(t, string(export.WorktreeLinked), relationship)
				if tc.remote {
					ref := reference()
					require.Equal(t, remoteKey, ref.Identity.RepositoryKey)
					require.Equal(t, remoteKey, ref.Worktree.RepositoryKey)
				}
			} else {
				require.Equal(t, tc.exact, exact)
				require.Equal(t, tc.repo, repo)
				require.Equal(t, tc.worktree, worktree)
				require.Equal(t, string(export.WorktreeUnknown), relationship)
			}
		})
	}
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

func TestRecordedCwdDoesNotVerifyCheckoutPaths(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name, repo, worktree string
		want                 bool
	}{
		{name: "cwd only", want: true},
		{name: "repository", repo: "/work/app"},
		{name: "worktree", worktree: "/work/app"},
		{name: "both", repo: "/work/app", worktree: "/work/app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Session{ID: tc.name, Project: tc.name, Machine: "local", Agent: "codex", Cwd: "/work/app"}
			old := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, RepositoryPath: tc.repo, WorktreeRootPath: tc.worktree, ObservedAt: time.Now()}
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, old, s.Project))
			fresh := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, PathExact: true, ObservedAt: time.Now()}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, fresh))
			var exact bool
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact))
			require.Equal(t, tc.want, exact)
		})
	}
}

func TestSourceRemoteReplacesUnverifiedCheckout(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	oldURL := "https://example.com/new/repo.git"
	recordedURL := "https://example.com/old/repo.git"
	started := time.Now().UTC().Format(time.RFC3339)
	for _, id := range []string{"reparsed", "other"} {
		s := Session{ID: id, Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app", StartedAt: &started, MessageCount: 1}
		obs := export.ProjectIdentityObservation{SessionID: id, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, RepositoryPath: s.Cwd, WorktreeRootPath: s.Cwd, GitRemote: oldURL, ObservedAt: time.Now()}
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, obs, "app"))
	}
	fresh := export.ProjectIdentityObservation{SessionID: "reparsed", Project: "app", Machine: "local", RootPath: "/work/app", GitRemote: recordedURL, SourceRecorded: true, PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, fresh))
	for _, tc := range []struct {
		id, remote, repo string
		exact            bool
	}{{"reparsed", recordedURL, "", true}, {"other", oldURL, "/work/app", false}} {
		var remote, repo string
		var exact bool
		require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT git_remote, repository_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&remote, &repo, &exact))
		require.Equal(t, tc.remote, remote, tc.id)
		require.Equal(t, tc.repo, repo, tc.id)
		require.Equal(t, tc.exact, exact, tc.id)
	}
	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE project = 'app' AND git_remote = ?`, oldURL).Scan(&count))
	require.Equal(t, 1, count, "the other session still supports the old aggregate")
	exported, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, exported.Rows, 2)
	for _, row := range exported.Rows {
		require.NotNil(t, row.ProjectReference.Identity)
		if row.ID == "reparsed" {
			require.Equal(t, "example.com/old/repo", row.ProjectReference.Identity.NormalizedRemote)
		} else {
			require.Equal(t, "example.com/new/repo", row.ProjectReference.Identity.NormalizedRemote)
			require.Empty(t, row.ProjectReference.Identity.RootKey)
		}
	}
	// A previous reparse may have saved the source URL alongside the old checkout.
	_, err = d.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET recorded_git_remote = ? WHERE session_id = 'other'`, recordedURL)
	require.NoError(t, err)
	fresh.SessionID = "other"
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, fresh))
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE project = 'app' AND git_remote = ?`, oldURL).Scan(&count))
	require.Zero(t, count, "the old aggregate has no supporting session")
}

func TestSourceRemotePreservesEarlierSourceRemote(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	s := Session{ID: "source", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}
	first := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, GitRemote: "https://example.com/old/repo.git", SourceRecorded: true, PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, first, s.Project))
	later := first
	later.GitRemote = "https://example.com/new/repo.git"
	later.ObservedAt = first.ObservedAt.Add(time.Hour)
	for range 2 {
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, later))
	}
	var remote, recorded string
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT git_remote, recorded_git_remote FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote, &recorded))
	require.Equal(t, first.GitRemote, remote)
	require.Equal(t, first.GitRemote, recorded)
}

func TestRecordedCwdClearsReplacementCheckoutIdentity(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	started := time.Now().UTC().Format(time.RFC3339)
	s := Session{ID: "legacy", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app", StartedAt: &started, MessageCount: 1}
	checkout := export.ProjectIdentityObservation{
		SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd,
		RepositoryPath: s.Cwd, WorktreeRootPath: s.Cwd, WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/replacement/repo.git", GitRemoteName: "origin", ObservedAt: time.Now(),
	}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, checkout, s.Project))
	recorded := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, recorded))

	var remote, repo, worktree string
	var exact bool
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT git_remote, repository_path, worktree_root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote, &repo, &worktree, &exact))
	assert.Empty(t, remote)
	assert.Empty(t, repo)
	assert.Empty(t, worktree)
	assert.True(t, exact)

	var count int
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE project = ? AND git_remote = ?`, s.Project, checkout.GitRemote).Scan(&count))
	assert.Zero(t, count, "an unsupported checkout must not remain in project aggregates")
	exported, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, exported.Rows, 1)
	assert.Nil(t, exported.Rows[0].ProjectReference.Identity)
}

func TestGrokRecordedRootClearsReplacementCheckout(t *testing.T) {
	for _, origin := range []bool{false, true} {
		t.Run(strconv.FormatBool(origin), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			s := Session{ID: "legacy", Project: "app", Machine: "local", Agent: "grok", Cwd: "/work/app"}
			checkout := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, RepositoryPath: s.Cwd, WorktreeRootPath: s.Cwd, WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/replacement/repo.git", GitRemoteName: "origin", ObservedAt: time.Now()}
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, checkout, s.Project))
			recorded := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, RepositoryPath: s.Cwd, PathExact: true, OriginMachine: origin, ObservedAt: time.Now()}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, recorded))
			var remote, repository, worktree string
			var exact bool
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT git_remote, repository_path, worktree_root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote, &repository, &worktree, &exact))
			if origin {
				assert.Equal(t, checkout.GitRemote, remote)
				assert.Equal(t, checkout.WorktreeRootPath, worktree)
			} else {
				assert.Empty(t, remote)
				assert.Empty(t, worktree)
				assert.True(t, exact)
			}
			assert.Equal(t, s.Cwd, repository)
		})
	}
}

func TestGrokRecordedRootVerifiesStoredRoot(t *testing.T) {
	for _, tc := range []struct {
		name, repository string
		want             bool
	}{
		{"matching", "/work/app", true},
		{"empty", "", true},
		{"different", "/other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			s := Session{ID: "legacy", Project: "app", Machine: "local", Agent: "grok", Cwd: "/work/app"}
			old := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, RepositoryPath: tc.repository, RemoteResolution: export.ProjectResolutionResolved, ObservedAt: time.Now()}
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, old, s.Project))
			recorded := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, RepositoryPath: s.Cwd, PathExact: true, ObservedAt: time.Now()}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, recorded))
			var exact bool
			var repository string
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact, repository_path FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact, &repository))
			assert.Equal(t, tc.want, exact)
			if tc.want {
				assert.Equal(t, s.Cwd, repository)
			} else {
				assert.Equal(t, tc.repository, repository)
			}
		})
	}
}

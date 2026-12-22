package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

// A stored path that matches what the source records is verified by that
// source; one the source contradicts stays unknown.
func TestExactObservationVerifiesMatchingStoredRoot(t *testing.T) {
	t.Parallel()
	const stored, renamed = "https://example.com/org/app.git", "https://example.com/org/renamed.git"
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct {
		id, stored, observed                   string
		withRemote, renamed, checkout, changed bool
		want                                   bool
	}{
		{id: "same", stored: "/work/app", observed: "/work/app", want: true},
		{id: "same-remote", stored: "/work/app", observed: "/work/app", withRemote: true, want: true},
		{id: "relocated", stored: "/work/old", observed: "/work/app", want: false},
		{id: "relocated-remote", stored: "/work/old", observed: "/work/app", renamed: true, want: true},
		{id: "same-renamed", stored: "/work/app", observed: "/work/app", renamed: true, want: true},
		{id: "stored-checkout", stored: "/work/app", observed: "/work/app", withRemote: true, checkout: true, want: true},
		{id: "changed", stored: "/old", observed: "/new", changed: true},
	} {
		require.NoError(t, d.UpsertSession(ctx, Session{ID: tc.id, Project: "app", Machine: "local", Agent: "codex", Cwd: tc.observed}))
		legacy := export.ProjectIdentityObservation{SessionID: tc.id, Project: "app", Machine: "local", RootPath: tc.stored, ObservedAt: time.Now()}
		legacy.PathExact = tc.changed
		if tc.checkout {
			legacy.RepositoryPath = tc.stored
		}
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
		if tc.checkout {
			exact.WorktreeRootPath = tc.observed
		}
		if tc.changed {
			exact.PathExact, exact.GitRemote, exact.SourceRecorded = false, "https://example.com/org/repo.git", true
		}
		if exact.GitRemote != "" {
			exact.GitRemoteName, exact.SourceRecorded = "", true
		}
		exact.ObservedAt = legacy.ObservedAt.Add(time.Hour)
		if tc.renamed {
			exact.GitRemote, exact.SourceRecorded = renamed, true
		}
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, exact))
		var root, remote string
		var got bool
		require.NoError(t, d.getReader().QueryRow(ctx, `SELECT root_path, git_remote, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, tc.id).Scan(&root, &remote, &got))
		require.Equal(t, tc.want, got, tc.id)
		wantRoot := tc.stored
		if tc.renamed || tc.changed {
			wantRoot = tc.observed
		}
		require.Equal(t, wantRoot, root, tc.id)
		if tc.renamed {
			require.Equal(t, renamed, remote, tc.id+": a verified path takes the new remote")
		}
	}
}

func TestLinkedObservationVerifiesStoredPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, repo, worktree                           string
		exact, remote, linked, legacyResolved, renamed bool
		nonExact, otherMachine, otherRoot, unlinked    bool
		relationship                                   export.WorktreeRelationship
		checkoutRemote                                 string
	}{
		{name: "verified root", repo: "/work", exact: true, legacyResolved: true, linked: true},
		{name: "different repository", repo: "/other", worktree: "/work", relationship: export.WorktreeLinked},
		{name: "resolved remote", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/app", linked: true},
		{name: "missing checkout remote", repo: "/work", exact: true, remote: true},
		{name: "conflicting checkout remote", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/other"},
		{name: "renamed linked checkout", repo: "/main", worktree: "/work", relationship: export.WorktreeLinked, exact: true, remote: true, checkoutRemote: "example.com/org/other", linked: true, renamed: true},
		{name: "different worktree root", repo: "/work", worktree: "/other", exact: true, remote: true, checkoutRemote: "example.com/org/app"},
		{name: "remote added", repo: "/work", legacyResolved: true, checkoutRemote: "example.com/org/app", linked: true},
		{name: "nonexact renamed checkout", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/other", linked: true, renamed: true, nonExact: true},
		{name: "existing exact different root", repo: "/main", exact: true, remote: true, checkoutRemote: "example.com/org/app"},
		{name: "different machine", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/app", otherMachine: true},
		{name: "different root", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/app", otherRoot: true},
		{name: "unlinked observation", repo: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/app", unlinked: true},
		{name: "existing worktree root", repo: "/work", worktree: "/work", exact: true, remote: true, checkoutRemote: "example.com/org/app", linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			s := Session{ID: tc.name, Project: "app", Machine: "local", Agent: "grok", Cwd: "/work"}
			started := time.Now().UTC().Format(time.RFC3339)
			s.StartedAt, s.MessageCount = &started, 1
			stored := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: "/work", RepositoryPath: tc.repo, WorktreeRootPath: tc.worktree, WorktreeRelationship: tc.relationship, PathExact: tc.exact, ObservedAt: time.Now()}
			if tc.relationship == export.WorktreeLinked || tc.legacyResolved {
				stored.RemoteResolution = export.ProjectResolutionResolved
			}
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
			incoming.RemoteResolution = export.ProjectResolutionResolved
			if tc.nonExact {
				incoming.PathExact = false
			}
			if tc.otherMachine {
				incoming.Machine = "other"
			}
			if tc.otherRoot {
				incoming.RootPath = "/other"
			}
			if tc.unlinked {
				incoming.WorktreeRelationship = export.WorktreeUnknown
			}
			if tc.checkoutRemote == "" {
				incoming.GitRemote = ""
			} else {
				incoming.GitRemoteName = "origin"
			}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, incoming))
			var repo, worktree, relationship string
			var exact bool
			require.NoError(t, d.getReader().QueryRow(ctx, `SELECT repository_path, worktree_root_path, worktree_relationship, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&repo, &worktree, &relationship, &exact))
			if tc.linked {
				require.Equal(t, !tc.nonExact, exact)
				require.Equal(t, "/main", repo)
				require.Equal(t, "/work", worktree)
				require.Equal(t, string(export.WorktreeLinked), relationship)
				if tc.legacyResolved && tc.checkoutRemote != "" {
					ref := reference()
					assert.Equal(t, tc.checkoutRemote, ref.Identity.NormalizedRemote)
				}
				if tc.renamed {
					assert.Equal(t, tc.checkoutRemote, reference().Identity.NormalizedRemote)
				} else if tc.remote {
					ref := reference()
					require.Equal(t, remoteKey, ref.Identity.RepositoryKey)
					require.Equal(t, remoteKey, ref.Worktree.RepositoryKey)
				}
			} else {
				require.Equal(t, tc.exact, exact)
				require.Equal(t, tc.repo, repo)
				require.Equal(t, tc.worktree, worktree)
				wantRelationship := tc.relationship
				if wantRelationship == "" {
					wantRelationship = export.WorktreeUnknown
				}
				require.Equal(t, string(wantRelationship), relationship)
			}
		})
	}
}

func TestOriginMetadataClearsChangedPathEvidence(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	s := Session{ID: "devbox~source", Project: "project", Machine: "devbox", Agent: "codex", Cwd: "/old"}
	obs := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, PathExact: true, ObservedAt: time.Now()}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, obs, s.Project))
	applied, err := d.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{
		Available: true, DatabaseID: "source", Revision: 1, Full: true,
		Sessions: []RemoteOriginSessionIdentity{{SessionID: "source", Project: "project", RootPath: "/new", RepositoryPath: "/new"}},
	}, true)
	require.NoError(t, err)
	require.Equal(t, 1, applied)
	var root string
	var exact bool
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT root_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&root, &exact))
	require.Equal(t, "/new", root)
	require.False(t, exact)
}

func TestRecordedCwdDoesNotVerifyCheckoutPaths(t *testing.T) {
	t.Parallel()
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
			if tc.name == "both" {
				old.GitRemote, old.GitRemoteName, old.WorktreeRelationship = "https://example.com/org/repo.git", "origin", export.WorktreeMain
			}
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, old, s.Project))
			fresh := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, PathExact: true, ObservedAt: time.Now()}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, fresh))
			var exact bool
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact))
			require.Equal(t, tc.want, exact)
			if tc.name == "both" {
				var remote, repo, worktree string
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT git_remote, repository_path, worktree_root_path FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&remote, &repo, &worktree))
				assert.Equal(t, old.GitRemote, remote)
				assert.Equal(t, s.Cwd, repo)
				assert.Equal(t, s.Cwd, worktree)
				var count int
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE project = ? AND git_remote = ?`, s.Project, old.GitRemote).Scan(&count))
				assert.Equal(t, 1, count)
			}
		})
	}
}

func TestSourceRecordedRemotePreservesCheckoutEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		verified, earlierSource bool
	}{
		{name: "verified checkout", verified: true},
		{name: "unverified checkout"},
		{name: "earlier source remote", verified: true, earlierSource: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			const oldURL = "https://example.com/new/repo.git"
			const recordedURL = "https://example.com/old/repo.git"
			s := Session{ID: "reparsed", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app"}
			old := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, GitRemote: oldURL, GitRemoteName: "origin", ObservedAt: time.Now()}
			if !tc.verified {
				old.RepositoryPath, old.WorktreeRootPath = s.Cwd, s.Cwd
			}
			if tc.earlierSource {
				old.SourceRecorded, old.PathExact, old.GitRemoteName = true, true, ""
			}
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, old, "app"))
			if tc.verified && !tc.earlierSource {
				exact := old
				exact.GitRemote, exact.GitRemoteName, exact.PathExact = "", "", true
				exact.ObservedAt = old.ObservedAt.Add(time.Hour)
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, exact))
			}
			if !tc.verified {
				other := old
				other.SessionID = "other"
				require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{ID: "other", Project: "app", Machine: "local", Agent: "codex", Cwd: s.Cwd}, other, "app"))
			}
			fresh := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: s.Cwd, GitRemote: recordedURL, SourceRecorded: true, PathExact: !tc.verified || tc.earlierSource, ObservedAt: old.ObservedAt.Add(time.Hour)}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, fresh))
			if tc.earlierSource {
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, fresh))
			}
			var recorded, remote, repo string
			var exact bool
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT recorded_git_remote, git_remote, repository_path, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&recorded, &remote, &repo, &exact))
			wantRemote, wantRecorded := oldURL, recordedURL
			if !tc.verified {
				wantRemote = recordedURL
			}
			if tc.earlierSource {
				wantRecorded = oldURL
			}
			require.Equal(t, wantRemote, remote)
			require.Equal(t, wantRecorded, recorded)
			require.Empty(t, repo)
			require.True(t, exact)
			if !tc.verified {
				var count int
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE project = 'app' AND git_remote = ?`, oldURL).Scan(&count))
				require.Equal(t, 1, count)
				_, err := d.getWriter().ExecContext(ctx, `UPDATE session_project_identity_snapshots SET recorded_git_remote = ? WHERE session_id = 'other'`, recordedURL)
				require.NoError(t, err)
				fresh.SessionID = "other"
				require.NoError(t, d.UpsertProjectIdentityObservation(ctx, fresh))
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE project = 'app' AND git_remote = ?`, oldURL).Scan(&count))
				require.Zero(t, count)
			}
		})
	}
}

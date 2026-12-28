package exportdb

import (
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestLinkedObservationVerifiesStoredPaths(t *testing.T) {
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
			s := db.Session{ID: tc.name, Project: "app", Machine: "local", Agent: "grok", Cwd: "/work"}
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
			require.NoError(t, projectdb.New(d.DB).UpsertSessionWithProjectIdentity(ctx, s, stored, s.Project))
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
			require.NoError(t, d.Reader().QueryRow(ctx, `SELECT repository_path, worktree_root_path, worktree_relationship, path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&repo, &worktree, &relationship, &exact))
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

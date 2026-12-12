package db

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestGrokOriginSnapshotPathEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		stored, same, remote, exact bool
	}{
		{name: "new"},
		{name: "new with remote", remote: true},
		{name: "changed paths", stored: true},
		{name: "equal paths", stored: true, same: true, exact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			started := time.Now().UTC().Format(time.RFC3339)
			s := Session{ID: "devbox~grok:session", Project: "repo", Machine: "devbox", Agent: "grok", Cwd: "/work/tree", StartedAt: &started, MessageCount: 1}
			if tc.stored {
				repo, wt := "/work/tree", ""
				if tc.same {
					repo, wt = "/work/repo", "/work/tree"
				}
				require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: "/work/tree", RepositoryPath: repo, WorktreeRootPath: wt, PathExact: true, ObservedAt: time.Now()}, "repo"))
				require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `INSERT INTO session_project_identity_snapshots (session_id, project, machine, root_path, repository_path, worktree_root_path, observed_at, path_exact) VALUES (?, ?, ?, ?, ?, ?, ?, 1) ON CONFLICT(session_id) DO UPDATE SET machine=excluded.machine, root_path=excluded.root_path, repository_path=excluded.repository_path, worktree_root_path=excluded.worktree_root_path, path_exact=1`, s.ID, s.Project, s.Machine, "/work/tree", repo, wt, started)
					return err
				}))
			} else {
				require.NoError(t, d.UpsertSession(ctx, s))
			}
			if tc.stored {
				before, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
				require.NoError(t, err)
				var exact bool
				require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact))
				require.True(t, exact)
				if tc.same {
					require.Equal(t, "/work/repo", before[s.ID].RepositoryPath)
					require.Equal(t, "/work/tree", before[s.ID].WorktreeRootPath)
				}
			}
			incoming := RemoteOriginSessionIdentity{SessionID: "grok:session", Project: "repo", RootPath: "/work/tree", RepositoryPath: "/work/repo", WorktreeRootPath: "/work/tree", WorktreeRelationship: export.WorktreeLinked, RemoteResolution: export.ProjectResolutionUnknown, ObservedAt: time.Now().UTC().Format(time.RFC3339)}
			if tc.remote {
				incoming.GitRemote = "https://example.com/org/repo.git"
				incoming.RemoteResolution = export.ProjectResolutionResolved
				incoming.RemoteCandidateCount = 1
			}
			_, err := d.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{Available: true, DatabaseID: "source", Revision: 1, Full: true, Sessions: []RemoteOriginSessionIdentity{incoming}}, false)
			require.NoError(t, err)
			var exact bool
			require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact))
			require.Equal(t, tc.exact, exact)
			result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
			require.NoError(t, err)
			require.Len(t, result.Rows, 1)
			ref := result.Rows[0].ProjectReference
			require.Equal(t, export.WorktreeLinked, ref.Worktree.Relationship)
			if tc.exact {
				require.NotEmpty(t, ref.Identity.RootKey)
				require.NotEmpty(t, ref.Identity.RepositoryKey)
			} else if tc.remote {
				require.NotEmpty(t, ref.Identity.RepositoryKey)
				require.Empty(t, ref.Identity.RootKey)
			} else if ref.Identity != nil {
				require.Empty(t, ref.Identity.RootKey)
				require.Empty(t, ref.Identity.RepositoryKey)
			}
		})
	}
}

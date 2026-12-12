package sync

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

type grokOriginProvider struct {
	identity db.RemoteOriginSessionIdentity
}

func (p grokOriginProvider) SessionIdentity(string) (db.RemoteOriginSessionIdentity, bool) {
	return p.identity, true
}
func (p grokOriginProvider) SessionIdentityByFilePath(string) (db.RemoteOriginSessionIdentity, bool) {
	return db.RemoteOriginSessionIdentity{}, false
}

func TestGrokFullParseImportedWorktreeIdentity(t *testing.T) {
	const root = "/workspace/worktrees/repo/task"
	const remote = "https://example.com/org/repo.git"
	for _, tc := range []struct {
		name                                                           string
		stored, storedRemote, incomingRemote, samePaths, exact, linked bool
	}{
		{name: "new", linked: true},
		{name: "unknown remote", stored: true, exact: true},
		{name: "resolved different paths", stored: true, incomingRemote: true, linked: true},
		{name: "resolved same paths", stored: true, incomingRemote: true, samePaths: true, exact: true, linked: true},
		{name: "stored remote different paths", stored: true, storedRemote: true, incomingRemote: true, exact: true},
		{name: "stored remote same paths", stored: true, storedRemote: true, incomingRemote: true, samePaths: true, exact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			archive := openTestDB(t)
			started := time.Now().UTC().Format(time.RFC3339)
			s := db.Session{ID: "grok:imported", Project: "repo", Machine: "remote", Agent: "grok", Cwd: root, StartedAt: &started, MessageCount: 1}
			if tc.stored {
				require.NoError(t, archive.UpsertSession(ctx, s))
				obs := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: s.Machine, RootPath: root, RepositoryPath: root, PathExact: true, ObservedAt: time.Now()}
				if tc.storedRemote {
					obs.GitRemote, obs.RemoteResolution = remote, export.ProjectResolutionResolved
				}
				require.NoError(t, archive.UpsertProjectIdentityObservation(ctx, obs))
				require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET path_exact = 1, repository_path = ? WHERE session_id = ?`, root, s.ID)
					return err
				}))
			}

			orig := db.RemoteOriginSessionIdentity{SessionID: s.ID, Project: s.Project, RootPath: root, RepositoryPath: "/workspace/repo", WorktreeRootPath: root, WorktreeRelationship: export.WorktreeLinked, RemoteResolution: export.ProjectResolutionUnknown}
			if tc.samePaths {
				orig.RepositoryPath, orig.WorktreeRootPath = root, ""
			}
			if tc.incomingRemote {
				orig.GitRemote, orig.RemoteResolution = remote, export.ProjectResolutionResolved
			}
			e := &Engine{db: archive, machine: s.Machine, originMetadata: grokOriginProvider{orig}}
			pw := pendingWrite{sess: parser.ParsedSession{Cwd: root, SourceRootPath: root, SourceRepositoryPath: "/workspace/repo", Project: s.Project}}
			_, err := e.upsertSessionPendingContentForWrite(ctx, pw, s)
			require.NoError(t, err)
			snaps, err := archive.ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
			require.NoError(t, err)
			snap := snaps[s.ID]
			var exact bool
			require.NoError(t, archive.Reader().QueryRow(ctx, `SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`, s.ID).Scan(&exact))
			require.Equal(t, tc.exact, exact)
			if tc.stored && (!tc.incomingRemote || tc.storedRemote) {
				require.Equal(t, root, snap.RootPath)
				require.Equal(t, root, snap.RepositoryPath)
				require.Empty(t, snap.WorktreeRootPath)
			}
			if tc.linked {
				require.Equal(t, export.WorktreeLinked, snap.WorktreeRelationship)
			} else {
				require.Equal(t, export.WorktreeUnknown, snap.WorktreeRelationship)
			}
			result, err := archive.ExportSessionSummaries(ctx, db.SessionExportOptions{Limit: 10})
			require.NoError(t, err)
			require.Len(t, result.Rows, 1)
			ref := result.Rows[0].ProjectReference
			require.Equal(t, snap.WorktreeRelationship, ref.Worktree.Relationship)
			if tc.incomingRemote || tc.storedRemote {
				require.NotNil(t, ref.Identity)
				require.NotEmpty(t, ref.Identity.RepositoryKey)
			} else if !tc.exact {
				require.Empty(t, ref.Worktree.RepositoryKey)
			}
			if tc.exact {
				require.NotNil(t, ref.Identity)
				require.NotEmpty(t, ref.Identity.RootKey)
			} else if ref.Identity != nil {
				require.Empty(t, ref.Identity.RootKey)
				require.Empty(t, ref.Worktree.WorktreeKey)
			}
		})
	}
}

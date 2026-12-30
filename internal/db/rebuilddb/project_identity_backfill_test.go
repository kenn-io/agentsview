package rebuilddb

import (
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestResyncOrphanCopyLeavesLegacySnapshotGapEligibleForBackfill(
	t *testing.T,
) {
	dir := t.TempDir()
	ctx := t.Context()
	sourcePath := filepath.Join(dir, "source.db")

	source, err := db.Open(ctx, sourcePath)
	require.NoError(t, err)
	for _, session := range []db.Session{
		{ID: "live", Project: "app", Machine: "local", Agent: "codex"},
		{ID: "legacy-orphan", Project: "app", Machine: "local", Agent: "codex"},
		{ID: "known-orphan", Project: "app", Machine: "local", Agent: "codex"},
	} {
		require.NoError(t, source.UpsertSession(ctx, session))
	}
	require.NoError(t, source.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "known-orphan", Project: "app", Machine: "local",
			RootPath:   "/historical/app",
			GitRemote:  "https://example.com/example/app.git",
			ObservedAt: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		}))
	_, err = source.Writer().ExecContext(ctx, `
		DELETE FROM session_project_identity_snapshots
		WHERE session_id IN ('live', 'legacy-orphan')`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := testDB(t)
	require.NoError(t, destination.UpsertSession(ctx, db.Session{
		ID: "live", Project: "app", Machine: "local", Agent: "codex",
		Cwd: "/fresh/app",
	}))

	copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	assert.Equal(t, 2, copied)
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	snapshots, err := projectdb.New(destination.DB).ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"known-orphan", "legacy-orphan", "live"},
	)
	require.NoError(t, err)
	require.Contains(t, snapshots, "known-orphan")
	assert.Equal(t, "https://example.com/example/app.git",
		snapshots["known-orphan"].GitRemote)
	assert.NotContains(t, snapshots, "legacy-orphan",
		"a legacy orphan without source evidence must remain backfill-eligible")
	require.Contains(t, snapshots, "live")
	assert.Equal(t, "/fresh/app", snapshots["live"].RootPath,
		"orphan cleanup must not touch sessions outside the copied batch")

	status, err := projectdb.New(destination.DB).ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.State)
	assert.Equal(t, 1, status.TotalItems)
}

func TestVersion76ResyncRejectsLegacyProjectIdentitySnapshots(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	sourcePath := filepath.Join(dir, "source.db")

	source, err := db.Open(ctx, sourcePath)
	require.NoError(t, err)
	for _, session := range []db.Session{
		{
			ID: "live", Project: "mapped-app", Machine: "local",
			Agent: "codex",
		},
		{
			ID: "orphan", Project: "mapped-app", Machine: "local",
			Agent: "codex",
		},
	} {
		require.NoError(t, source.UpsertSession(ctx, session))
		require.NoError(t, source.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID: session.ID, Project: "mapped-app", Machine: "local",
				RootPath:   "/legacy/mapped-app",
				GitRemote:  "https://example.com/legacy/mapped-app.git",
				ObservedAt: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			}))
	}
	_, err = source.Writer().ExecContext(ctx, `PRAGMA user_version = 76`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := testDB(t)
	require.NoError(t, destination.UpsertSession(ctx, db.Session{
		ID: "live", Project: "source-app", Machine: "local", Agent: "codex",
	}))
	require.NoError(t, destination.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "live", Project: "source-app", Machine: "local",
			RootPath:   "/fresh/source-app",
			GitRemote:  "https://example.com/source/source-app.git",
			ObservedAt: time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC),
		}))

	copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	assert.Equal(t, 1, copied)
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	snapshots, err := projectdb.New(destination.DB).ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"live", "orphan"},
	)
	require.NoError(t, err)
	require.Contains(t, snapshots, "live")
	assert.Equal(t, "source-app", snapshots["live"].Project)
	assert.Equal(t, "/fresh/source-app", snapshots["live"].RootPath)
	assert.Equal(t, "https://example.com/source/source-app.git",
		snapshots["live"].GitRemote)
	assert.NotContains(t, snapshots, "orphan",
		"an orphan must not inherit target-labelled version 76 evidence")
}

func TestResyncTrashedCopyLeavesLegacySnapshotGapEligibleForBackfill(
	t *testing.T,
) {
	dir := t.TempDir()
	ctx := t.Context()
	sourcePath := filepath.Join(dir, "source.db")

	source, err := db.Open(ctx, sourcePath)
	require.NoError(t, err)
	require.NoError(t, source.UpsertSession(ctx, db.Session{
		ID: "legacy-trashed", Project: "app", Machine: "local", Agent: "codex",
	}))
	_, err = source.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = 'legacy-trashed';
		DELETE FROM session_project_identity_snapshots
		WHERE session_id = 'legacy-trashed'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := testDB(t)
	copied, err := destination.CopyTrashedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	assert.Len(t, copied, 1)
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	snapshots, err := projectdb.New(destination.DB).ListSessionProjectIdentitySnapshotsByID(
		ctx, []string{"legacy-trashed"},
	)
	require.NoError(t, err)
	assert.NotContains(t, snapshots, "legacy-trashed")
	status, err := projectdb.New(destination.DB).ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.State)
	assert.Equal(t, 1, status.TotalItems)
}

func TestResyncWorktreeLinkRemoteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, archivedRemote, rebuiltRemote, machine, root, repo, worktree string
		resolution                                                         export.ProjectResolution
		relationship                                                       export.WorktreeRelationship
		exact, linked                                                      bool
	}{
		{name: "no remote", machine: "local", root: "/work", repo: "/work", exact: true, linked: true},
		{name: "same remote", machine: "local", root: "/work", repo: "/work", exact: true, archivedRemote: "https://example.com/org/app.git", rebuiltRemote: "https://example.com/org/app.git", linked: true},
		{name: "different remote", machine: "local", root: "/work", repo: "/work", exact: true, archivedRemote: "https://example.com/org/other.git", rebuiltRemote: "https://example.com/org/app.git"},
		{name: "missing rebuilt remote", machine: "local", root: "/work", repo: "/work", exact: true, archivedRemote: "https://example.com/org/other.git"},
		{name: "different machine", machine: "other", root: "/work", repo: "/work", exact: true},
		{name: "different root", machine: "local", root: "/other", repo: "/other", exact: true},
		{name: "different repository", machine: "local", root: "/work", repo: "/other", exact: true},
		{name: "different worktree", machine: "local", root: "/work", repo: "/work", worktree: "/other", exact: true},
		{name: "nested cwd", machine: "local", root: "/work/sub", worktree: "/work/sub", linked: true},
		{name: "nested remote", machine: "local", root: "/work/sub", worktree: "/work/sub", archivedRemote: "https://example.com/org/app.git", rebuiltRemote: "https://example.com/org/app.git"},
		{name: "outside root", machine: "local", root: "/outside/sub", worktree: "/outside/sub"},
		{name: "nested exact", machine: "local", root: "/work/sub", worktree: "/work/sub", exact: true},
		{name: "nested repository", machine: "local", root: "/work/sub", repo: "/other", worktree: "/work/sub"},
		{name: "nested worktree", machine: "local", root: "/work/sub", worktree: "/other"},
		{name: "archived linked", machine: "local", root: "/work", repo: "/work", worktree: "/work", relationship: export.WorktreeLinked, exact: true},
		{name: "ambiguous", machine: "local", root: "/work", resolution: export.ProjectResolutionAmbiguous, rebuiltRemote: "https://example.com/org/app.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "source.db")
			source, err := db.Open(ctx, path)
			require.NoError(t, err)
			s := db.Session{ID: "grok", Project: "app", Machine: "local", Agent: "grok", Cwd: tc.root}
			old := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: tc.machine, RootPath: tc.root, RepositoryPath: tc.repo, WorktreeRootPath: tc.worktree, WorktreeRelationship: tc.relationship, PathExact: tc.exact, GitRemote: tc.archivedRemote, RemoteResolution: tc.resolution, ObservedAt: time.Now()}
			if tc.archivedRemote != "" {
				old.RemoteResolution = export.ProjectResolutionResolved
			}
			if tc.resolution == export.ProjectResolutionAmbiguous {
				old.RemoteCandidateCount = 2
			}
			require.NoError(t, projectdb.New(source).UpsertSessionWithProjectIdentity(ctx, s, old, s.Project))
			require.NoError(t, source.Close())
			destination := testDB(t)
			linked := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: "local", RootPath: "/work", RepositoryPath: "/repo", WorktreeRootPath: "/work", WorktreeRelationship: export.WorktreeLinked, PathExact: true, GitRemote: tc.rebuiltRemote, RemoteResolution: export.ProjectResolutionResolved, ObservedAt: old.ObservedAt}
			if tc.rebuiltRemote != "" {
				linked.GitRemoteName = "origin"
			}
			require.NoError(t, projectdb.New(destination.DB).UpsertSessionWithProjectIdentity(ctx, s, linked, s.Project))
			require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
			snapshots, err := projectdb.New(destination.DB).ListSessionProjectIdentitySnapshotsByID(ctx, []string{s.ID})
			require.NoError(t, err)
			if tc.linked {
				assert.Equal(t, export.WorktreeLinked, snapshots[s.ID].WorktreeRelationship)
				assert.Equal(t, "/repo", snapshots[s.ID].RepositoryPath)
			} else {
				wantRelationship := tc.relationship
				if wantRelationship == "" {
					wantRelationship = export.WorktreeUnknown
				}
				assert.Equal(t, wantRelationship, snapshots[s.ID].WorktreeRelationship)
				assert.Equal(t, tc.repo, snapshots[s.ID].RepositoryPath)
				assert.Equal(t, tc.archivedRemote, snapshots[s.ID].GitRemote)
				if tc.resolution == export.ProjectResolutionAmbiguous {
					assert.Equal(t, tc.resolution, snapshots[s.ID].RemoteResolution)
					assert.Equal(t, 2, snapshots[s.ID].RemoteCandidateCount)
					assert.False(t, snapshots[s.ID].PathExact)
				}
			}
		})
	}
}

package db

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/export"
)

func TestProjectIdentityBackfillFailureRecording(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"pending", "not_needed", "completed"} {
		t.Run(state, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			if state == "pending" {
				require.NoError(t, d.UpsertSession(ctx, Session{ID: "missing", Project: "app", Machine: "local", Agent: "codex"}))
				_, err := d.getWriter().ExecContext(ctx, `DELETE FROM session_project_identity_snapshots WHERE session_id = 'missing'`)
				require.NoError(t, err)
			}
			if state == "completed" {
				_, err := d.getWriter().ExecContext(ctx, `INSERT INTO background_migrations (name, state) VALUES (?, 'completed')`, ProjectIdentityBackfillName)
				require.NoError(t, err)
			}
			require.NoError(t, d.FailProjectIdentityBackfill(ctx, errors.New("write failed")))
			status, err := d.ProjectIdentityBackfillStatus(ctx)
			require.NoError(t, err)
			if state == "pending" {
				assert.Equal(t, "failed", status.State)
				assert.Equal(t, "write failed", status.LastError)
			} else {
				assert.Equal(t, state, status.State)
			}
		})
	}
	t.Run("read-only", func(t *testing.T) {
		d := testDB(t)
		reader, err := OpenReadOnly(t.Context(), d.Path())
		require.NoError(t, err)
		defer reader.Close()
		require.ErrorIs(t, reader.FailProjectIdentityBackfill(t.Context(), errors.New("write failed")), ErrReadOnly)
	})
}

func TestWritableOpenPreservesFailedProjectIdentityBackfill(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "complete", Project: "app", Machine: "local", Agent: "codex"}))
	_, err := d.getWriter().ExecContext(ctx, `DELETE FROM session_project_identity_snapshots WHERE session_id = 'complete'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO background_migrations (name, state, last_error) VALUES (?, 'failed', 'completion failed')`, ProjectIdentityBackfillName)
	require.NoError(t, err)
	path := d.Path()
	require.NoError(t, d.Close())
	d, err = Open(ctx, path)
	require.NoError(t, err)
	defer d.Close()
	status, err := d.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "failed", status.State)
	assert.Equal(t, "completion failed", status.LastError)
}

func TestPendingProjectIdentityStatusAndProgress(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "missing", Project: "app", Machine: "local", Agent: "codex"}))
	_, err := d.getWriter().ExecContext(ctx, `DELETE FROM session_project_identity_snapshots WHERE session_id = 'missing'`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO background_migrations (name, state) VALUES (?, 'pending')`, ProjectIdentityBackfillName)
	require.NoError(t, err)
	status, err := d.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.State)
	assert.Equal(t, 1, status.TotalItems)
	d.rawReader().SetMaxOpenConns(1)
	conn, err := d.getReader().Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(interface {
			RegisterAuthorizer(func(int, string, string, string) int)
		}).RegisterAuthorizer(func(op int, table, _, _ string) int {
			if op == sqlite3.SQLITE_READ && table == "sessions" {
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	status, err = d.ProjectIdentityBackfillProgress(ctx)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.State)
}

func TestEnsureProjectIdentityBackfillRequeuesUnverifiedCompletedGap(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "missing-snapshot", Project: "app", Machine: "local",
		Agent: "codex",
	}))
	_, err := d.getWriter().ExecContext(ctx,
		`DELETE FROM session_project_identity_snapshots WHERE session_id = ?`,
		"missing-snapshot")
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `
		INSERT INTO background_migrations (
			name, state, total_items, completed_items, completed_at
		) VALUES (?, 'completed', 1, 1, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ON CONFLICT(name) DO UPDATE SET
			state = excluded.state,
			total_items = excluded.total_items,
			completed_items = excluded.completed_items,
			completed_at = excluded.completed_at`,
		ProjectIdentityBackfillName)
	require.NoError(t, err)

	require.NoError(t, d.EnsureProjectIdentityBackfillQueued(ctx))
	status, err := d.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.State)
	assert.Equal(t, 1, status.TotalItems)
}

func TestEnsureProjectIdentityBackfillVerifiesCompleteSnapshotSetOnce(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `
		INSERT INTO background_migrations (
			name, state, total_items, completed_items, completed_at
		) VALUES (?, 'completed', 0, 0, strftime('%Y-%m-%dT%H:%M:%fZ','now'))`,
		ProjectIdentityBackfillName)
	require.NoError(t, err)

	require.NoError(t, d.EnsureProjectIdentityBackfillQueued(ctx))
	var verified string
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT value FROM stats WHERE key = ?`,
		projectIdentityBackfillVerifiedKey,
	).Scan(&verified))
	assert.Equal(t, "1", verified)
}

func TestSessionInsertCreatesUnknownProjectIdentitySnapshot(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "atomic-snapshot", Project: "app", Machine: "local",
		Agent: "codex", Cwd: "/tmp/app", GitBranch: "feature/test",
	}))

	snapshots, err := d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "atomic-snapshot", snapshots[0].SessionID)
	assert.Equal(t, export.ProjectResolutionUnknown, snapshots[0].RemoteResolution)
	assert.Equal(t, export.CheckoutBranch, snapshots[0].CheckoutState)
	assert.Equal(t, "feature/test", snapshots[0].GitBranch)

	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "atomic-snapshot", Project: "app", Machine: "local",
			RootPath: "/tmp/app", ObservedAt: time.Now().UTC(),
		}))
	snapshots, err = d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, export.ProjectIdentityKeySourceRootPath, snapshots[0].KeySource)
	assert.NotEmpty(t, snapshots[0].Key)
}

func TestResyncOrphanCopyLeavesLegacySnapshotGapEligibleForBackfill(
	t *testing.T,
) {
	dir := t.TempDir()
	ctx := t.Context()
	sourcePath := filepath.Join(dir, "source.db")

	source, err := Open(ctx, sourcePath)
	require.NoError(t, err)
	for _, session := range []Session{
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
	_, err = source.getWriter().ExecContext(ctx, `
		DELETE FROM session_project_identity_snapshots
		WHERE session_id IN ('live', 'legacy-orphan')`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := testDB(t)
	require.NoError(t, destination.UpsertSession(ctx, Session{
		ID: "live", Project: "app", Machine: "local", Agent: "codex",
		Cwd: "/fresh/app",
	}))

	copied, err := destination.CopyOrphanedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	assert.Equal(t, 2, copied)
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	snapshots, err := destination.listSessionProjectIdentitySnapshots(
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

	status, err := destination.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.State)
	assert.Equal(t, 1, status.TotalItems)
}

func TestVersion76ResyncRejectsLegacyProjectIdentitySnapshots(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	sourcePath := filepath.Join(dir, "source.db")

	source, err := Open(ctx, sourcePath)
	require.NoError(t, err)
	for _, session := range []Session{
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
	_, err = source.getWriter().ExecContext(ctx, `PRAGMA user_version = 76`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	destination := testDB(t)
	require.NoError(t, destination.UpsertSession(ctx, Session{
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

	snapshots, err := destination.listSessionProjectIdentitySnapshots(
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

	source, err := Open(ctx, sourcePath)
	require.NoError(t, err)
	require.NoError(t, source.UpsertSession(ctx, Session{
		ID: "legacy-trashed", Project: "app", Machine: "local", Agent: "codex",
	}))
	_, err = source.getWriter().ExecContext(ctx, `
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

	snapshots, err := destination.listSessionProjectIdentitySnapshots(
		ctx, []string{"legacy-trashed"},
	)
	require.NoError(t, err)
	assert.NotContains(t, snapshots, "legacy-trashed")
	status, err := destination.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.State)
	assert.Equal(t, 1, status.TotalItems)
}

func TestProjectIdentityBackfillBatchUsesKeysetAndAdvancesAtomically(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"batch-a", "batch-b", "batch-c"} {
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: id, Project: "app", Machine: "local", Agent: "codex",
		}))
	}
	_, err := d.getWriter().ExecContext(ctx,
		`DELETE FROM session_project_identity_snapshots`)
	require.NoError(t, err)
	require.NoError(t, d.EnsureProjectIdentityBackfillQueued(ctx))
	require.NoError(t, d.StartProjectIdentityBackfill(ctx))

	candidates, err := d.ProjectIdentityBackfillCandidatesAfter(ctx, "batch-a")
	require.NoError(t, err)
	require.Len(t, candidates, 2)
	assert.Equal(t, "batch-b", candidates[0].ID)
	assert.Equal(t, "batch-c", candidates[1].ID)

	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	batch := []export.ProjectIdentityObservation{
		{
			SessionID: "batch-b", Project: "app", Machine: "local",
			RootPath: "/tmp/app", ObservedAt: now,
		},
		{
			SessionID: "batch-c", Project: "app", Machine: "local",
			RootPath: "/tmp/app", ObservedAt: now,
		},
	}
	require.NoError(t, d.ApplyProjectIdentityBackfillBatch(ctx, batch))

	status, err := d.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, status.CompletedItems)
	snapshots, err := d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 2)
	assert.Equal(t, "batch-b", snapshots[0].SessionID)
	assert.Equal(t, "batch-c", snapshots[1].SessionID)
}

func TestProjectIdentityBackfillPersistsUnknownSnapshotForEmptyProject(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "unresolved", Machine: "local", Agent: "antigravity-cli",
	}))
	_, err := d.getWriter().ExecContext(ctx,
		`DELETE FROM session_project_identity_snapshots WHERE session_id = ?`,
		"unresolved")
	require.NoError(t, err)
	require.NoError(t, d.EnsureProjectIdentityBackfillQueued(ctx))
	require.NoError(t, d.StartProjectIdentityBackfill(ctx))

	require.NoError(t, d.ApplyProjectIdentityBackfillBatch(ctx,
		[]export.ProjectIdentityObservation{{
			SessionID: "unresolved", Machine: "local",
			ObservedAt: time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC),
		}}))
	require.NoError(t, d.CompleteProjectIdentityBackfill(ctx))

	snapshots, err := d.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "unresolved", snapshots[0].SessionID)
	assert.Empty(t, snapshots[0].Project)
	assert.Equal(t, export.ProjectResolutionUnknown,
		snapshots[0].RemoteResolution)
	status, err := d.ProjectIdentityBackfillStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, "completed", status.State)
}

func TestResyncWorktreeLinkRemoteEvidence(t *testing.T) {
	t.Parallel()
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
			source, err := Open(ctx, path)
			require.NoError(t, err)
			s := Session{ID: "grok", Project: "app", Machine: "local", Agent: "grok", Cwd: tc.root}
			old := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: tc.machine, RootPath: tc.root, RepositoryPath: tc.repo, WorktreeRootPath: tc.worktree, WorktreeRelationship: tc.relationship, PathExact: tc.exact, GitRemote: tc.archivedRemote, RemoteResolution: tc.resolution, ObservedAt: time.Now()}
			if tc.archivedRemote != "" {
				old.RemoteResolution = export.ProjectResolutionResolved
			}
			if tc.resolution == export.ProjectResolutionAmbiguous {
				old.RemoteCandidateCount = 2
			}
			require.NoError(t, source.UpsertSessionWithProjectIdentity(ctx, s, old, s.Project))
			require.NoError(t, source.Close())
			destination := testDB(t)
			linked := export.ProjectIdentityObservation{SessionID: s.ID, Project: s.Project, Machine: "local", RootPath: "/work", RepositoryPath: "/repo", WorktreeRootPath: "/work", WorktreeRelationship: export.WorktreeLinked, PathExact: true, GitRemote: tc.rebuiltRemote, RemoteResolution: export.ProjectResolutionResolved, ObservedAt: old.ObservedAt}
			if tc.rebuiltRemote != "" {
				linked.GitRemoteName = "origin"
			}
			require.NoError(t, destination.UpsertSessionWithProjectIdentity(ctx, s, linked, s.Project))
			require.NoError(t, destination.CopySessionMetadataFrom(ctx, path))
			snapshots, err := destination.listSessionProjectIdentitySnapshots(ctx, []string{s.ID})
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

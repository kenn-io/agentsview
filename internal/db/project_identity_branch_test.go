package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
)

func branchTestObs(
	id, root, remote string,
	state export.CheckoutState,
	branch string,
	at time.Time,
) export.ProjectIdentityObservation {
	res := export.ProjectResolutionResolved
	if state == export.CheckoutUnknown && remote == "" {
		res = export.ProjectResolutionUnknown
	}
	obs := export.ProjectIdentityObservation{
		SessionID:        id,
		Project:          "demo",
		Machine:          "local",
		RootPath:         root,
		RepositoryPath:   "/repos/demo",
		WorktreeRootPath: root,
		RemoteResolution: res,
		CheckoutState:    state,
		GitBranch:        branch,
		ObservedAt:       at,
	}
	if remote != "" {
		obs.GitRemoteName = "origin"
		obs.GitRemote = remote
	}
	return obs
}

func branchBatchWrite(id, agent, cwd, sessBranch string, obs export.ProjectIdentityObservation) SessionBatchWrite {
	return SessionBatchWrite{
		Session: Session{
			ID: id, Project: "demo", Machine: "local", Agent: agent, Cwd: cwd, GitBranch: sessBranch,
		},
		IdentityObservation: obs,
	}
}

func TestSessionGitBranchResolutionFromCheckoutIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("batch write populates blank git_branch and preserves history across checkout drift", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		wt := "/worktrees/demo/t3-1"
		remote := "git@github.com:org/demo.git"

		obs := branchTestObs("agy-1", wt, remote, export.CheckoutBranch, "feat/t3-worktree", now)
		obs.WorktreeRelationship = export.WorktreeLinked
		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-1", "antigravity-cli", wt, "", obs)})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", got.GitBranch)

		// Reparse after checkout switch, worktree deletion, and live remote rename.
		for i, next := range []export.ProjectIdentityObservation{
			branchTestObs("agy-1", wt, remote, export.CheckoutBranch, "main", now.Add(time.Minute)),
			branchTestObs("agy-1", wt, "", export.CheckoutUnknown, "", now.Add(2*time.Minute)),
			branchTestObs("agy-1", wt, "git@github.com:org/demo-renamed.git", export.CheckoutBranch, "main", now.Add(3*time.Minute)),
		} {
			_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-1", "antigravity-cli", wt, "", next)})
			require.NoError(t, err, "step %d", i)
			got, err = d.GetSession(ctx, "agy-1")
			require.NoError(t, err)
			assert.Equal(t, "feat/t3-worktree", got.GitBranch, "step %d", i)
		}
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-1"})
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", snaps["agy-1"].GitBranch)
		assert.Equal(t, export.CheckoutBranch, snaps["agy-1"].CheckoutState)
	})

	t.Run("parser-supplied branch wins and updates on reparse", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		obs := branchTestObs("codex-1", "/repos/demo", "", export.CheckoutBranch, "checkout-branch", now)

		for _, branch := range []string{"parser-branch-1", "parser-branch-2"} {
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
				ID: "codex-1", Project: "demo", Machine: "local", Agent: "codex", Cwd: "/repos/demo", GitBranch: branch,
			}, obs, "demo"))
			got, err := d.GetSession(ctx, "codex-1")
			require.NoError(t, err)
			assert.Equal(t, branch, got.GitBranch)
		}
	})

	t.Run("detached checkout stays blank across branch switch and source-recorded repair", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		det := branchTestObs("agy-det", "/repos/demo", "", export.CheckoutDetached, "", now)
		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-det", "antigravity-cli", "/repos/demo", "", det)})
		require.NoError(t, err)

		later := branchTestObs("agy-det", "/repos/demo", "git@github.com:org/demo.git", export.CheckoutBranch, "main", now.Add(time.Minute))
		later.SourceRecorded = true
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-det", "antigravity-cli", "/repos/demo", "", later)})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-det")
		require.NoError(t, err)
		assert.Empty(t, got.GitBranch)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-det"})
		require.NoError(t, err)
		assert.Equal(t, export.CheckoutDetached, snaps["agy-det"].CheckoutState)
		assert.Empty(t, snaps["agy-det"].GitBranch)
	})

	t.Run("resolved CheckoutUnknown snapshot adopts newly discovered branch and keeps it", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		remote := "git@github.com:org/demo.git"

		unknownHead := branchTestObs("agy-late", "/repos/demo", remote, export.CheckoutUnknown, "", now)
		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-late", "antigravity-cli", "/repos/demo", "", unknownHead)})
		require.NoError(t, err)

		discovered := branchTestObs("agy-late", "/repos/demo", remote, export.CheckoutBranch, "feat/discovered", now.Add(time.Minute))
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-late", "antigravity-cli", "/repos/demo", "", discovered)})
		require.NoError(t, err)

		switched := branchTestObs("agy-late", "/repos/demo", remote, export.CheckoutBranch, "main", now.Add(2*time.Minute))
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-late", "antigravity-cli", "/repos/demo", "", switched)})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-late")
		require.NoError(t, err)
		assert.Equal(t, "feat/discovered", got.GitBranch)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-late"})
		require.NoError(t, err)
		assert.Equal(t, "feat/discovered", snaps["agy-late"].GitBranch)
	})

	t.Run("unverified writes preserve recovered branch and empty snapshot project skips unbacked write", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		wt := "/worktrees/demo/t3-1"
		obs := branchTestObs("agy-unv", wt, "", export.CheckoutBranch, "feat/keep-me", now)
		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite("agy-unv", "antigravity-cli", wt, "", obs)})
		require.NoError(t, err)

		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "agy-unv", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: wt},
		}})
		require.NoError(t, err)
		got, err := d.GetSession(ctx, "agy-unv")
		require.NoError(t, err)
		assert.Equal(t, "feat/keep-me", got.GitBranch)

		_, err = d.UpsertSessionPendingContent(ctx, Session{
			ID: "agy-unv", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: wt,
		})
		require.NoError(t, err)
		got, err = d.GetSession(ctx, "agy-unv")
		require.NoError(t, err)
		assert.Equal(t, "feat/keep-me", got.GitBranch)

		emptySnap := ""
		write := branchBatchWrite("agy-nosnap", "antigravity-cli", "/repos/demo", "",
			branchTestObs("agy-nosnap", "/repos/demo", "", export.CheckoutBranch, "feat/unbacked", now))
		write.IdentitySnapshotProject = &emptySnap
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{write})
		require.NoError(t, err)
		nosnap, err := d.GetSession(ctx, "agy-nosnap")
		require.NoError(t, err)
		assert.Empty(t, nosnap.GitBranch)
	})

	t.Run("branch-emitting providers stay blank when parser omits git_branch inside a named checkout", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		for _, tc := range []struct {
			id    string
			agent string
		}{
			{id: "vibe-no-branch", agent: "vibe"},
			{id: "grok-no-branch", agent: "grok"},
			{id: "freebuff-no-branch", agent: "freebuff"},
		} {
			obs := branchTestObs(tc.id, "/repos/demo", "", export.CheckoutBranch, "feat/live-checkout", now)
			_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{branchBatchWrite(tc.id, tc.agent, "/repos/demo", "", obs)})
			require.NoError(t, err)
			got, err := d.GetSession(ctx, tc.id)
			require.NoError(t, err)
			assert.Empty(t, got.GitBranch, tc.agent)
		}
	})

	t.Run("standalone snapshot upsert heals blank git_branch and advances local_modified_at", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID: "inc-1", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-inc",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(ctx,
			branchTestObs("inc-1", "/worktrees/demo/t3-inc", "", export.CheckoutBranch, "feat/incremental", now), "demo"))

		got, err := d.GetSession(ctx, "inc-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/incremental", got.GitBranch)
		var modAt *string
		require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT local_modified_at FROM sessions WHERE id = 'inc-1'`).Scan(&modAt))
		require.NotNil(t, modAt)
		assert.NotEmpty(t, *modAt)
	})
}

func TestBackfillSessionGitBranchFromSnapshotsOnOpenAndDeferredMaintenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	seedLegacy := func(t *testing.T) (path, beforeMarker string, beforeUsageRev int64) {
		t.Helper()
		path = filepath.Join(t.TempDir(), "sessions.db")
		d, err := Open(ctx, path)
		require.NoError(t, err)
		for _, s := range []Session{
			{ID: "agy-legacy", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-legacy"},
			{ID: "claude-explicit", Project: "demo", Machine: "local", Agent: "claude", Cwd: "/repos/demo", GitBranch: "feat/claude"},
			{ID: "codex-detached", Project: "demo", Machine: "local", Agent: "codex", Cwd: "/repos/demo"},
			{ID: "vibe-no-meta", Project: "demo", Machine: "local", Agent: "vibe", Cwd: "/repos/demo"},
		} {
			require.NoError(t, d.UpsertSession(ctx, s))
		}
		_, err = d.getWriter().ExecContext(ctx, `
			UPDATE session_project_identity_snapshots SET checkout_state = 'branch', git_branch = 'feat/recovered', remote_resolution = 'resolved' WHERE session_id = 'agy-legacy';
			UPDATE session_project_identity_snapshots SET checkout_state = 'detached', git_branch = '', remote_resolution = 'resolved' WHERE session_id = 'codex-detached';
			UPDATE session_project_identity_snapshots SET checkout_state = 'branch', git_branch = 'feat/live', remote_resolution = 'resolved' WHERE session_id = 'vibe-no-meta';
			UPDATE sessions SET git_branch = '', created_at = '2026-01-01T00:00:00.000Z', local_modified_at = NULL WHERE id IN ('agy-legacy', 'codex-detached', 'vibe-no-meta');
			DELETE FROM stats WHERE key = ?`, sessionGitBranchBackfillStatsKey)
		require.NoError(t, err)
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'agy-legacy'`).Scan(&beforeMarker))
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT COALESCE((SELECT revision FROM usage_session_changes WHERE session_id = 'agy-legacy'), 0)`).Scan(&beforeUsageRev))
		require.NoError(t, d.Close())
		return path, beforeMarker, beforeUsageRev
	}

	t.Run("eager Open backfills blank git_branch and triggers usage and sync_marker", func(t *testing.T) {
		t.Parallel()
		path, beforeMarker, beforeUsageRev := seedLegacy(t)
		d, err := Open(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = d.Close() })

		agy, err := d.GetSession(ctx, "agy-legacy")
		require.NoError(t, err)
		assert.Equal(t, "feat/recovered", agy.GitBranch)
		claude, err := d.GetSession(ctx, "claude-explicit")
		require.NoError(t, err)
		assert.Equal(t, "feat/claude", claude.GitBranch)
		det, err := d.GetSession(ctx, "codex-detached")
		require.NoError(t, err)
		assert.Empty(t, det.GitBranch)
		vibe, err := d.GetSession(ctx, "vibe-no-meta")
		require.NoError(t, err)
		assert.Empty(t, vibe.GitBranch)

		var syncMarker string
		var usageRev int64
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'agy-legacy'`).Scan(&syncMarker))
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT revision FROM usage_session_changes WHERE session_id = 'agy-legacy'`).Scan(&usageRev))
		assert.Greater(t, syncMarker, beforeMarker)
		assert.Greater(t, usageRev, beforeUsageRev)
	})

	t.Run("daemon open queues and drains backfill in RunDeferredMaintenance", func(t *testing.T) {
		t.Parallel()
		path, _, _ := seedLegacy(t)
		daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = daemon.Close() })

		assert.True(t, daemon.DeferredMaintenancePending())
		require.NoError(t, daemon.RunDeferredMaintenance(ctx))
		assert.False(t, daemon.DeferredMaintenancePending())

		agy, err := daemon.GetSession(ctx, "agy-legacy")
		require.NoError(t, err)
		assert.Equal(t, "feat/recovered", agy.GitBranch)
		needed, err := daemon.deferredMaintenanceNeededLocked(ctx, daemon.getWriter())
		require.NoError(t, err)
		assert.False(t, needed)
	})
}

func TestCopySessionMetadataFromReconcilesRebuiltGitBranches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	remote := "git@github.com:org/demo.git"

	oldPath := filepath.Join(t.TempDir(), "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	_, err = oldDB.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		branchBatchWrite("agy-deleted", "antigravity-cli", "/wt/del", "", branchTestObs("agy-deleted", "/wt/del", remote, export.CheckoutBranch, "feat/deleted", now)),
		branchBatchWrite("agy-switched", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-switched", "/repos/demo", remote, export.CheckoutBranch, "feat/original", now)),
		branchBatchWrite("agy-detached", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-detached", "/repos/demo", remote, export.CheckoutDetached, "", now)),
		branchBatchWrite("agy-unknown-to-branch", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-unknown-to-branch", "/repos/demo", remote, export.CheckoutUnknown, "", now)),
		branchBatchWrite("agy-renamed", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-renamed", "/repos/demo", "git@github.com:org/demo-old.git", export.CheckoutBranch, "feat/before-rename", now)),
		branchBatchWrite("codex-detached", "codex", "/repos/demo", "", branchTestObs("codex-detached", "/repos/demo", remote, export.CheckoutDetached, "", now)),
		branchBatchWrite("codex-resumed", "codex", "/repos/demo", "", branchTestObs("codex-resumed", "/repos/demo", remote, export.CheckoutDetached, "", now)),
		branchBatchWrite("claude-upgraded", "claude", "/repos/demo", "feat/old-parse", branchTestObs("claude-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/old-parse", now)),
		branchBatchWrite("grok-upgraded", "grok", "/repos/demo", "feat/grok-old", branchTestObs("grok-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/grok-old", now)),
		branchBatchWrite("freebuff-upgraded", "freebuff", "/repos/demo", "feat/freebuff-old", branchTestObs("freebuff-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/freebuff-old", now)),
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.Close())

	newDB := testDB(t)
	later := now.Add(time.Hour)
	_, err = newDB.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		branchBatchWrite("agy-deleted", "antigravity-cli", "/wt/del", "", branchTestObs("agy-deleted", "/wt/del", "", export.CheckoutUnknown, "", later)),
		branchBatchWrite("agy-switched", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-switched", "/repos/demo", remote, export.CheckoutBranch, "main", later)),
		branchBatchWrite("agy-detached", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-detached", "/repos/demo", remote, export.CheckoutBranch, "main", later)),
		branchBatchWrite("agy-unknown-to-branch", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-unknown-to-branch", "/repos/demo", remote, export.CheckoutBranch, "feat/newly-found", later)),
		branchBatchWrite("agy-renamed", "antigravity-cli", "/repos/demo", "", branchTestObs("agy-renamed", "/repos/demo", "git@github.com:org/demo-new.git", export.CheckoutBranch, "main", later)),
		branchBatchWrite("codex-detached", "codex", "/repos/demo", "", branchTestObs("codex-detached", "/repos/demo", remote, export.CheckoutBranch, "main", later)),
		branchBatchWrite("codex-resumed", "codex", "/repos/demo", "feat/resumed", branchTestObs("codex-resumed", "/repos/demo", remote, export.CheckoutBranch, "feat/resumed", later)),
		branchBatchWrite("claude-upgraded", "claude", "/repos/demo", "feat/new-parse", branchTestObs("claude-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/new-parse", later)),
		branchBatchWrite("grok-upgraded", "grok", "/repos/demo", "feat/grok-new", branchTestObs("grok-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/grok-new", later)),
		branchBatchWrite("freebuff-upgraded", "freebuff", "/repos/demo", "feat/freebuff-new", branchTestObs("freebuff-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/freebuff-new", later)),
	})
	require.NoError(t, err)
	require.NoError(t, newDB.CopySessionMetadataFrom(ctx, oldPath))

	for id, want := range map[string]string{
		"agy-deleted":           "feat/deleted",
		"agy-switched":          "feat/original",
		"agy-detached":          "",
		"agy-unknown-to-branch": "feat/newly-found",
		"agy-renamed":           "feat/before-rename",
		"codex-detached":        "",
		"codex-resumed":         "feat/resumed",
		"claude-upgraded":       "feat/new-parse",
		"grok-upgraded":         "feat/grok-new",
		"freebuff-upgraded":     "feat/freebuff-new",
	} {
		got, err := newDB.GetSession(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, got.GitBranch, id)
	}
	snaps, err := newDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{
		"agy-detached", "agy-unknown-to-branch", "agy-renamed",
		"codex-detached", "codex-resumed", "claude-upgraded",
	})
	require.NoError(t, err)
	assert.Equal(t, export.CheckoutDetached, snaps["agy-detached"].CheckoutState)
	assert.Empty(t, snaps["agy-detached"].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snaps["agy-unknown-to-branch"].CheckoutState)
	assert.Equal(t, "feat/newly-found", snaps["agy-unknown-to-branch"].GitBranch)
	assert.Equal(t, "github.com:org/demo-new.git", snaps["agy-renamed"].GitRemote)
	assert.Equal(t, "feat/before-rename", snaps["agy-renamed"].GitBranch)
	assert.Equal(t, export.CheckoutDetached, snaps["codex-detached"].CheckoutState)
	assert.Empty(t, snaps["codex-detached"].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snaps["codex-resumed"].CheckoutState)
	assert.Equal(t, "feat/resumed", snaps["codex-resumed"].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snaps["claude-upgraded"].CheckoutState)
	assert.Equal(t, "feat/new-parse", snaps["claude-upgraded"].GitBranch)
}

func TestApplyRemoteOriginMetadataPopulatesBlankSessionGitBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	collector := testDB(t)

	require.NoError(t, collector.UpsertSessionWithProjectIdentity(ctx, Session{
		ID: "devbox~agy-remote-1", Project: "demo", Machine: "devbox", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-remote",
	}, export.ProjectIdentityObservation{
		SessionID: "devbox~agy-remote-1", Project: "demo", Machine: "devbox",
		RemoteResolution: export.ProjectResolutionUnknown, CheckoutState: export.CheckoutUnknown,
		ObservedAt: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
	}, "demo"))

	var beforeMarker string
	var beforeUsageRev int64
	require.NoError(t, collector.getReader().QueryRowContext(ctx, `SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'devbox~agy-remote-1'`).Scan(&beforeMarker))
	require.NoError(t, collector.getReader().QueryRowContext(ctx, `SELECT COALESCE((SELECT revision FROM usage_session_changes WHERE session_id = 'devbox~agy-remote-1'), 0)`).Scan(&beforeUsageRev))

	applied, err := collector.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{
		Available: true, DatabaseID: "remote-db-1", Revision: 7, Full: true,
		Sessions: []RemoteOriginSessionIdentity{{
			SessionID: "agy-remote-1", Project: "demo", RootPath: "/worktrees/demo/t3-remote", RepositoryPath: "/repos/demo",
			GitRemote: "git@github.com:org/demo.git", GitRemoteName: "origin", WorktreeName: "t3-remote", WorktreeRootPath: "/worktrees/demo/t3-remote",
			WorktreeRelationship: export.WorktreeLinked, CheckoutState: export.CheckoutBranch, GitBranch: "feat/remote-origin-branch",
			RemoteResolution: export.ProjectResolutionResolved, RemoteCandidateCount: 1, ObservedAt: "2026-07-01T10:05:00Z",
		}},
	}, true)
	require.NoError(t, err)
	assert.Equal(t, 1, applied)

	got, err := collector.GetSession(ctx, "devbox~agy-remote-1")
	require.NoError(t, err)
	assert.Equal(t, "feat/remote-origin-branch", got.GitBranch)

	var afterMarker string
	var afterUsageRev int64
	require.NoError(t, collector.getReader().QueryRowContext(ctx, `SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'devbox~agy-remote-1'`).Scan(&afterMarker))
	require.NoError(t, collector.getReader().QueryRowContext(ctx, `SELECT revision FROM usage_session_changes WHERE session_id = 'devbox~agy-remote-1'`).Scan(&afterUsageRev))
	assert.Greater(t, afterMarker, beforeMarker)
	assert.Greater(t, afterUsageRev, beforeUsageRev)
}

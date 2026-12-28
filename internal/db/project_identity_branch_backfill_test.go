package db

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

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
		_, err = d.Writer().ExecContext(ctx, `
			UPDATE session_project_identity_snapshots SET checkout_state = 'branch', git_branch = 'feat/recovered', remote_resolution = 'resolved' WHERE session_id = 'agy-legacy';
			UPDATE session_project_identity_snapshots SET checkout_state = 'detached', git_branch = '', remote_resolution = 'resolved' WHERE session_id = 'codex-detached';
			UPDATE session_project_identity_snapshots SET checkout_state = 'branch', git_branch = 'feat/live', remote_resolution = 'resolved' WHERE session_id = 'vibe-no-meta';
			UPDATE sessions SET git_branch = '', created_at = '2026-01-01T00:00:00.000Z', local_modified_at = NULL WHERE id IN ('agy-legacy', 'codex-detached', 'vibe-no-meta');
			DELETE FROM stats WHERE key = ?`, sessionGitBranchBackfillStatsKey)
		require.NoError(t, err)
		require.NoError(t, d.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'agy-legacy'`).Scan(&beforeMarker))
		require.NoError(t, d.Reader().QueryRowContext(ctx,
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
		require.NoError(t, d.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'agy-legacy'`).Scan(&syncMarker))
		require.NoError(t, d.Reader().QueryRowContext(ctx,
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
		needed, err := daemon.deferredMaintenanceNeededLocked(ctx, daemon.Writer())
		require.NoError(t, err)
		assert.False(t, needed)
	})
}

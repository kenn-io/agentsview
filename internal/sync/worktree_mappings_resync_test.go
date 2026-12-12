package sync_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/worktree"
)

func TestResyncOrphansAfterRemovingConfiguredWorktreeMappings(t *testing.T) {
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	t.Cleanup(env.engine.Close)
	ctx := t.Context()
	prefix := filepath.ToSlash(filepath.Join(t.TempDir(), "checkouts"))
	// Leave one readable source so the rebuild runs with both unavailable
	// transcripts present only in the old archive.
	env.writeClaudeSession(t, "live", "live.jsonl", testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, "live transcript").String())

	orphans := []struct {
		id, cwd, project, snapshotProject string
	}{
		{"with-snapshot", prefix + "/app.dev", "recorded", "recorded"},
		{"without-snapshot", prefix + "/app.test", "branch", ""},
	}
	for _, tc := range orphans {
		source := filepath.Join(env.claudeDir, "missing", tc.id+".jsonl")
		session := db.Session{ID: tc.id, Agent: "claude", Machine: "local", Cwd: tc.cwd, Project: tc.project, FilePath: new(source)}
		obs := export.ProjectIdentityObservation{
			SessionID: session.ID, Machine: session.Machine, RootPath: session.Cwd, Project: session.Project,
			ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		if tc.snapshotProject != "" {
			obs = export.WithRecordedGitRemote(obs, "https://example.com/team/recorded.git")
		}
		require.NoError(t, env.db.UpsertSessionWithProjectIdentity(ctx, session, obs, tc.snapshotProject))
	}
	snapshots, err := env.db.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "with-snapshot", snapshots[0].SessionID)
	assert.Equal(t, export.ProjectResolutionResolved, snapshots[0].RemoteResolution)

	env.db.SetConfiguredWorktreeMappings("local", []worktree.Rule{
		{PathPrefix: prefix, Layout: worktree.LayoutPattern, Pattern: "{repo}.*"},
	})
	applied, err := env.db.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)
	require.Equal(t, 2, applied.UpdatedSessions)
	for _, tc := range orphans {
		assertSessionProject(t, env.db, tc.id, "app")
	}

	env.db.SetConfiguredWorktreeMappings("local", nil)
	stats := env.engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %v", stats.Warnings)
	require.Equal(t, 1, stats.Synced)
	require.Equal(t, 2, stats.OrphanedCopied)
	assertSessionProject(t, env.db, "with-snapshot", "recorded")
	assertSessionProject(t, env.db, "without-snapshot", "app")
}

func TestResyncRespectsSavedWorktreeMappingBoundaryBeforeDiscovery(t *testing.T) {
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	t.Cleanup(env.engine.Close)
	ctx := t.Context()

	// Create an enclosing Git repository (e.g. dotfiles) and a saved DB custom
	// worktree mapping covering a deleted checkout inside it.
	outerRepo := filepath.Join(t.TempDir(), "dotfiles")
	require.NoError(t, os.MkdirAll(filepath.Join(outerRepo, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(outerRepo, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://example.com/org/dotfiles.git\n"),
		0o644,
	))
	customPrefix := filepath.Join(outerRepo, "custom-pool")
	deletedCheckout := filepath.Join(customPrefix, "app", "slot-gone")

	_, err := env.db.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine:    "local",
		PathPrefix: customPrefix,
		Layout:     db.WorktreeMappingLayoutPattern,
		Pattern:    "{repo}/*",
		Enabled:    true,
	})
	require.NoError(t, err)

	env.writeClaudeSession(t, "mapped-gone", "mapped-gone.jsonl", testjsonl.NewSessionBuilder().
		AddClaudeUser(tsEarly, "session in deleted mapped checkout", deletedCheckout).String())

	stats := env.engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %v", stats.Warnings)
	require.Equal(t, 1, stats.Synced)

	snaps, err := env.db.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.Empty(t, snaps[0].NormalizedRemote, "full resync must copy saved mappings before discovery so deleted checkouts do not inherit enclosing repo")
	assert.Equal(t, export.ProjectResolutionUnknown, snaps[0].RemoteResolution)
}

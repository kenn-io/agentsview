package sync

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
)

func TestWriteProjectIdentityObservationRevertsAfterBatchAndStaleRejection(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	configPath := filepath.Join(repo, ".git", "config")
	setRemote := func(url string) {
		require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = "+url+"\n"), 0o644))
		engine.clearResyncDiscoveryCaches()
	}

	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	sessA := db.Session{ID: "sess-a", Project: "repo", Machine: "local", Agent: "claude", Cwd: repo}
	require.NoError(t, database.UpsertSession(ctx, sessA))

	// A -> B (batch) -> stale A rejection -> real revert to A must succeed.
	setRemote("https://example.com/org/repo-a.git")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	setRemote("https://example.com/org/repo-b.git")
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: parser.ParsedSession{
			ID: "sess-a", Agent: parser.AgentClaude, Machine: "local",
			Project: "repo", Cwd: repo, StartedAt: start, EndedAt: start.Add(time.Minute),
		},
		msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "hi", Timestamp: start}},
	}}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)

	// Simulate a stale cached entry from before B so the DB rejects it.
	engine.projectIdentityMu.Lock()
	stale := engine.projectIdentityCache["local\x00"+repo]
	stale.gitRemote = "https://example.com/org/repo-a.git"
	stale.discoveredAt = stale.discoveredAt.Add(-time.Hour)
	engine.projectIdentityCache["local\x00"+repo] = stale
	engine.projectIdentityMu.Unlock()
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-b", snaps["sess-a"].NormalizedRemote)

	// Now a real revert back to repo-a writes through cleanly and invalidates sibling caches.
	sibDir := filepath.Join(repo, "sub")
	require.NoError(t, os.MkdirAll(sibDir, 0o755))
	setRemote("https://example.com/org/repo-a.git")
	engine.projectIdentityMu.Lock()
	resolvedRepo, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	engine.projectIdentityCache["local\x00"+sibDir] = projectIdentityCacheEntry{
		rootPath:       resolvedRepo,
		repositoryPath: resolvedRepo,
		gitRemote:      "https://example.com/org/repo-b.git",
		expiresAt:      time.Now().Add(time.Hour),
	}
	engine.projectIdentityMu.Unlock()
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	snaps, err = database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-a", snaps["sess-a"].NormalizedRemote)
	engine.projectIdentityMu.Lock()
	_, staleSibRemains := engine.projectIdentityCache["local\x00"+sibDir]
	engine.projectIdentityMu.Unlock()
	assert.False(t, staleSibRemains, "conflicting sibling discovery cache must be evicted even without prior written entry")
}

func TestDiscoverDeletedWorktreeIdentity(t *testing.T) {
	allowAll := func(string) bool { return true }

	t.Run("nested claude worktree recovers from surviving parent repo", func(t *testing.T) {
		base := t.TempDir()
		repo := filepath.Join(base, "app")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
			0o644,
		))
		resolvedRepo, err := filepath.EvalSymlinks(repo)
		require.NoError(t, err)

		gone := filepath.Join(repo, ".claude", "worktrees", "feat-gone", "pkg")
		id := discoverLocalGitIdentity(gone, allowAll)
		assert.Equal(t, filepath.Join(resolvedRepo, ".claude", "worktrees", "feat-gone"), id.rootPath)
		assert.Equal(t, resolvedRepo, id.repositoryPath)
		assert.Equal(t, export.WorktreeLinked, id.worktreeKind)
		assert.Equal(t, "https://example.com/acme/app.git", id.remotes["origin"])
		assert.False(t, id.nonGitPresent)
	})

	t.Run("container worktree recovers from surviving sibling and rejects sibling conflict", func(t *testing.T) {
		base := t.TempDir()
		repoA := filepath.Join(base, "app")
		require.NoError(t, os.MkdirAll(filepath.Join(repoA, ".git", "worktrees", "live-1"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoA, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoA, ".git", "worktrees", "live-1", "commondir"),
			[]byte("../..\n"),
			0o644,
		))
		resolvedRepoA, err := filepath.EvalSymlinks(repoA)
		require.NoError(t, err)

		container := filepath.Join(base, ".t3code", "worktrees", "app")
		liveWT := filepath.Join(container, "live-1")
		require.NoError(t, os.MkdirAll(liveWT, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(liveWT, ".git"),
			[]byte("gitdir: "+filepath.Join(repoA, ".git", "worktrees", "live-1")+"\n"),
			0o644,
		))
		resolvedContainer, err := filepath.EvalSymlinks(container)
		require.NoError(t, err)

		gone := filepath.Join(container, "gone-1", "cmd")
		id := discoverLocalGitIdentity(gone, allowAll)
		assert.Equal(t, filepath.Join(resolvedContainer, "gone-1"), id.rootPath)
		assert.Equal(t, resolvedRepoA, id.repositoryPath)
		assert.Equal(t, export.WorktreeLinked, id.worktreeKind)
		assert.Equal(t, "https://example.com/acme/app.git", id.remotes["origin"])

		// Adding a sibling linked to a different repo marks a conflict and blocks fallback.
		repoB := filepath.Join(base, "other")
		require.NoError(t, os.MkdirAll(filepath.Join(repoB, ".git", "worktrees", "live-2"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoB, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/other.git\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoB, ".git", "worktrees", "live-2", "commondir"),
			[]byte("../..\n"),
			0o644,
		))
		liveWT2 := filepath.Join(container, "live-2")
		require.NoError(t, os.MkdirAll(liveWT2, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(liveWT2, ".git"),
			[]byte("gitdir: "+filepath.Join(repoB, ".git", "worktrees", "live-2")+"\n"),
			0o644,
		))

		conflict := discoverLocalGitIdentity(gone, allowAll)
		assert.Empty(t, conflict.rootPath)
		assert.True(t, conflict.nonGitPresent)
	})

	t.Run("existing non-git worktree directory stops at boundary", func(t *testing.T) {
		base := t.TempDir()
		repo := filepath.Join(base, "app")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
			0o644,
		))
		plainDir := filepath.Join(repo, ".claude", "worktrees", "plain-dir", "sub")
		require.NoError(t, os.MkdirAll(plainDir, 0o755))

		id := discoverLocalGitIdentity(plainDir, allowAll)
		assert.Empty(t, id.rootPath)
		assert.True(t, id.nonGitPresent)
		assert.False(t, id.checkoutMissing)
	})

	t.Run("bare roborev ci barrier does not climb into enclosing repo", func(t *testing.T) {
		base := t.TempDir()
		outer := filepath.Join(base, "dotfiles")
		require.NoError(t, os.MkdirAll(filepath.Join(outer, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(outer, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/dotfiles.git\n"),
			0o644,
		))
		gone := filepath.Join(outer, ".roborev", "ci-worktrees", "roborev-ci-42-123456", "src")

		id := discoverLocalGitIdentity(gone, allowAll)
		assert.Empty(t, id.rootPath)
		assert.True(t, id.checkoutMissing)
		assert.False(t, id.nonGitPresent)
	})

	t.Run("missing subdir inside surviving main repo recovers main repo", func(t *testing.T) {
		base := t.TempDir()
		repo := filepath.Join(base, "app")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
			0o644,
		))
		resolvedRepo, err := filepath.EvalSymlinks(repo)
		require.NoError(t, err)

		id := discoverLocalGitIdentity(filepath.Join(repo, "removed-dir", "deep"), allowAll)
		assert.Equal(t, resolvedRepo, id.rootPath)
		assert.Equal(t, export.WorktreeMain, id.worktreeKind)
		assert.Equal(t, "https://example.com/acme/app.git", id.remotes["origin"])
	})
}

func TestProjectIdentityCacheInvalidatesOnWorktreeMappingChange(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	outer := filepath.Join(t.TempDir(), "dotfiles")
	require.NoError(t, os.MkdirAll(filepath.Join(outer, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(outer, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/dotfiles.git\n"),
		0o644,
	))
	customPrefix := filepath.Join(outer, "custom-pool")
	gone := filepath.Join(customPrefix, "app", "slot-gone")

	sess := db.Session{ID: "mapped-cache", Project: "app", Machine: "local", Agent: "claude", Cwd: gone}
	before, ok := engine.projectIdentityObservation(sess)
	require.True(t, ok)
	assert.Equal(t, "https://example.com/acme/dotfiles.git", before.GitRemote)

	_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine:    "local",
		PathPrefix: customPrefix,
		Layout:     db.WorktreeMappingLayoutPattern,
		Pattern:    "{repo}/*",
		Enabled:    true,
	})
	require.NoError(t, err)

	// Without clearing discovery caches, the mapping version bump forces
	// re-discovery against the new custom boundary inside the cache TTL.
	after, ok := engine.projectIdentityObservation(sess)
	require.True(t, ok)
	assert.Empty(t, after.GitRemote)
	assert.Empty(t, after.RemoteResolution)
	assert.True(t, after.CheckoutMissing)
	assert.False(t, after.NonGitPresent)
}

func TestBackfillProjectIdentityCheckoutStatesProbesUnknownAndRespectsGuards(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	base := t.TempDir()
	mainRepo := filepath.Join(base, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(mainRepo, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
		0o644,
	))

	// Seed a resolved main checkout so (app, local) has an unambiguous remote.
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "main-1", Project: "app", Machine: "local", Agent: "claude", Cwd: mainRepo,
		StartedAt: new("2026-07-28T10:00:00Z"), EndedAt: new("2026-07-28T10:01:00Z"),
	}))
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "app", Machine: "local",
		RootPath: mainRepo, RepositoryPath: mainRepo, WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))

	// Seed a pre-upgrade unknown deleted worktree snapshot (no catalog entry yet)
	// and a remote-machine unknown session that must not be probed locally.
	goneWT := filepath.Join(base, ".codex", "worktrees", "a1b2", "app")
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "pre-upgrade-gone", Project: "app", Machine: "local", Agent: "codex", Cwd: goneWT,
		StartedAt: new("2026-07-28T10:02:00Z"), EndedAt: new("2026-07-28T10:03:00Z"),
	}))
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "pre-upgrade-gone", Project: "app", Machine: "local",
		RootPath: goneWT, RemoteResolution: export.ProjectResolutionUnknown, ObservedAt: now,
	}))

	remoteWT := filepath.Join(base, ".codex", "worktrees", "c3d4", "app")
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "remote-unknown", Project: "app", Machine: "other-host", Agent: "codex", Cwd: remoteWT,
		StartedAt: new("2026-07-28T10:04:00Z"), EndedAt: new("2026-07-28T10:05:00Z"),
	}))
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "remote-unknown", Project: "app", Machine: "other-host",
		RootPath: remoteWT, RemoteResolution: export.ProjectResolutionUnknown, ObservedAt: now,
	}))

	// Before backfill, pre-upgrade-gone has no confirmed checkout state and stays unknown.
	_, foundBefore, err := database.GetProjectCheckoutState(ctx, "local", goneWT)
	require.NoError(t, err)
	assert.False(t, foundBefore)

	require.NoError(t, engine.BackfillProjectIdentitySnapshots(ctx))

	// Backfill confirms missing state in the catalog without rewriting the historical snapshot.
	state, foundAfter, err := database.GetProjectCheckoutState(ctx, "local", goneWT)
	require.NoError(t, err)
	require.True(t, foundAfter)
	assert.Equal(t, db.CheckoutStateMissing, state.State)

	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"pre-upgrade-gone"})
	require.NoError(t, err)
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["pre-upgrade-gone"].RemoteResolution)

	exported, err := database.ExportSessionSummaries(ctx, db.SessionExportOptions{Limit: 20})
	require.NoError(t, err)
	for _, row := range exported.Rows {
		if row.ID == "pre-upgrade-gone" {
			require.NotNil(t, row.ProjectReference.Identity)
			assert.Equal(t, "example.com/acme/app", row.ProjectReference.Identity.NormalizedRemote)
		}
	}

	// Remote machine session must not be probed locally.
	_, remoteFound, err := database.GetProjectCheckoutState(ctx, "other-host", remoteWT)
	require.NoError(t, err)
	assert.False(t, remoteFound)
}

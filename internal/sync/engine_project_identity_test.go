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

func TestDiscoverDeletedWorktreeGitIdentity(t *testing.T) {
	t.Parallel()
	allowAll := func(string) bool { return true }

	t.Run("deleted nested claude worktree resolves parent repo remote", func(t *testing.T) {
		t.Parallel()
		repo := filepath.Join(t.TempDir(), "my-app")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "config"),
			[]byte("[remote \"origin\"]\nurl = https://example.com/org/my-app.git\n"),
			0o644,
		))
		resolvedRepo, err := filepath.EvalSymlinks(repo)
		require.NoError(t, err)

		deletedCwd := filepath.Join(repo, ".claude", "worktrees", "wt-1", "pkg", "api")
		got := discoverLocalGitIdentity(deletedCwd, allowAll)
		assert.Equal(t, filepath.Join(resolvedRepo, ".claude", "worktrees", "wt-1"), got.rootPath)
		assert.Equal(t, resolvedRepo, got.repositoryPath)
		assert.Empty(t, got.gitDir, "deleted worktree must not read parent HEAD")
		assert.Equal(t, export.WorktreeLinked, got.worktreeKind)
		assert.Equal(t, map[string]string{"origin": "https://example.com/org/my-app.git"}, got.remotes)
	})

	t.Run("deleted roborev ci-worktree resolves from surviving linked sibling", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		mainRepo := filepath.Join(base, "repos", "my-app")
		worktreeMeta := filepath.Join(mainRepo, ".git", "worktrees", "roborev-ci-10-21")
		require.NoError(t, os.MkdirAll(worktreeMeta, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(mainRepo, ".git", "config"),
			[]byte("[remote \"origin\"]\nurl = https://example.com/org/my-app.git\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(worktreeMeta, "commondir"),
			[]byte("../..\n"),
			0o644,
		))

		container := filepath.Join(base, ".roborev", "ci-worktrees", "my_app")
		sibling := filepath.Join(container, "roborev-ci-10-21")
		require.NoError(t, os.MkdirAll(sibling, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(sibling, ".git"),
			[]byte("gitdir: "+worktreeMeta+"\n"),
			0o644,
		))

		resolvedMain, err := filepath.EvalSymlinks(mainRepo)
		require.NoError(t, err)
		resolvedContainer, err := filepath.EvalSymlinks(container)
		require.NoError(t, err)

		deletedWorktree := filepath.Join(container, "roborev-ci-10-20")
		got := discoverLocalGitIdentity(deletedWorktree, allowAll)
		assert.Equal(t, filepath.Join(resolvedContainer, "roborev-ci-10-20"), got.rootPath)
		assert.Equal(t, resolvedMain, got.repositoryPath)
		assert.Empty(t, got.gitDir)
		assert.Equal(t, export.WorktreeLinked, got.worktreeKind)
		assert.Equal(t, map[string]string{"origin": "https://example.com/org/my-app.git"}, got.remotes)
	})

	t.Run("conflicting siblings refuse to guess", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		container := filepath.Join(base, ".roborev", "ci-worktrees", "shared")
		for _, spec := range []struct{ repo, leaf, remote string }{
			{"repo-a", "roborev-ci-1-1", "https://example.com/org/repo-a.git"},
			{"repo-b", "roborev-ci-1-2", "https://example.com/org/repo-b.git"},
		} {
			mainRepo := filepath.Join(base, spec.repo)
			meta := filepath.Join(mainRepo, ".git", "worktrees", spec.leaf)
			require.NoError(t, os.MkdirAll(meta, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(mainRepo, ".git", "config"), []byte("[remote \"origin\"]\nurl = "+spec.remote+"\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(meta, "commondir"), []byte("../..\n"), 0o644))
			sibling := filepath.Join(container, spec.leaf)
			require.NoError(t, os.MkdirAll(sibling, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(sibling, ".git"), []byte("gitdir: "+meta+"\n"), 0o644))
		}
		got := discoverLocalGitIdentity(filepath.Join(container, "roborev-ci-1-3"), allowAll)
		assert.Empty(t, got.rootPath)
	})

	t.Run("protected path guard blocks probing", func(t *testing.T) {
		t.Parallel()
		repo := filepath.Join(t.TempDir(), "my-app")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "config"),
			[]byte("[remote \"origin\"]\nurl = https://example.com/org/my-app.git\n"),
			0o644,
		))
		deletedCwd := filepath.Join(repo, ".claude", "worktrees", "wt-1")
		got := discoverLocalGitIdentity(deletedCwd, func(string) bool { return false })
		assert.Empty(t, got.rootPath)
		assert.False(t, got.checkoutMissing, "probe-blocked path must not report checkoutMissing")
	})

	t.Run("existing non-git directory does not set checkoutMissing", func(t *testing.T) {
		t.Parallel()
		nonGit := filepath.Join(t.TempDir(), "scratch")
		require.NoError(t, os.MkdirAll(nonGit, 0o755))
		got := discoverLocalGitIdentity(nonGit, allowAll)
		assert.Empty(t, got.rootPath)
		assert.False(t, got.checkoutMissing)
	})

	t.Run("missing directory with no recoverable repo sets checkoutMissing", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), ".roborev", "ci-worktrees", "my_app", "roborev-ci-1-9")
		got := discoverLocalGitIdentity(missing, allowAll)
		assert.Empty(t, got.rootPath)
		assert.True(t, got.checkoutMissing)
	})
}

func TestSyncDeletedEphemeralWorktreeInheritsRemote(t *testing.T) {
	for _, worktreeFirst := range []bool{false, true} {
		name := "main_then_worktree"
		if worktreeFirst {
			name = "worktree_then_main"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			database := openTestDB(t)
			base := t.TempDir()
			mainRepo := filepath.Join(base, "my-app")
			require.NoError(t, os.MkdirAll(filepath.Join(mainRepo, ".git"), 0o755))
			require.NoError(t, os.WriteFile(
				filepath.Join(mainRepo, ".git", "config"),
				[]byte("[remote \"origin\"]\nurl = https://example.com/org/my-app.git\n"),
				0o644,
			))

			// Ephemeral CI worktree already removed before sync runs.
			deletedWorktree := filepath.Join(base, ".roborev", "ci-worktrees", "my_app", "roborev-ci-99-1")
			start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

			mainWrite := pendingWrite{
				sess: parser.ParsedSession{
					ID: "main-sess", Agent: parser.AgentClaude, Machine: "local",
					Project: "my_app", Cwd: mainRepo, StartedAt: start, EndedAt: start.Add(time.Minute),
				},
				msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "hi", Timestamp: start}},
			}
			wtWrite := pendingWrite{
				sess: parser.ParsedSession{
					ID: "wt-sess", Agent: parser.AgentCodex, Machine: "local",
					Project: "my_app", Cwd: deletedWorktree, StartedAt: start.Add(time.Minute), EndedAt: start.Add(2 * time.Minute),
				},
				msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "review", Timestamp: start.Add(time.Minute)}},
			}

			engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)

			writes := []pendingWrite{mainWrite, wtWrite}
			if worktreeFirst {
				writes = []pendingWrite{wtWrite, mainWrite}
			}
			for _, w := range writes {
				outcome := engine.writeBatchWithOutcome([]pendingWrite{w}, syncWriteDefault, true)
				require.Zero(t, outcome.failedSessions)
			}

			snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-sess"})
			require.NoError(t, err)
			require.Contains(t, snaps, "wt-sess")
			assert.Equal(t, "example.com/org/my-app", snaps["wt-sess"].NormalizedRemote)
			assert.Equal(t, export.ProjectIdentityKeySourceGitRemote, snaps["wt-sess"].KeySource)
			assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-sess"].RemoteResolution)
			assert.Equal(t, export.WorktreeLinked, snaps["wt-sess"].WorktreeRelationship)
		})
	}
}

func TestDiscoverMissingSubdirInsideSurvivingNestedRepoUsesNestedRemote(t *testing.T) {
	t.Parallel()
	allowAll := func(string) bool { return true }

	parent := filepath.Join(t.TempDir(), "parent-app")
	require.NoError(t, os.MkdirAll(filepath.Join(parent, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(parent, ".git", "config"),
		[]byte("[remote \"origin\"]\nurl = https://example.com/org/parent.git\n"),
		0o644,
	))

	nested := filepath.Join(parent, ".claude", "worktrees", "wt-1", "nested-repo")
	require.NoError(t, os.MkdirAll(filepath.Join(nested, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(nested, ".git", "config"),
		[]byte("[remote \"origin\"]\nurl = https://example.com/org/nested.git\n"),
		0o644,
	))
	resolvedNested, err := filepath.EvalSymlinks(nested)
	require.NoError(t, err)

	// Missing build subdirectory inside the surviving nested repository must
	// resolve to nested-repo rather than treating wt-1 as deleted.
	missingSubdir := filepath.Join(nested, "build", "out")
	got := discoverLocalGitIdentity(missingSubdir, allowAll)
	assert.Equal(t, resolvedNested, got.rootPath)
	assert.Equal(t, map[string]string{"origin": "https://example.com/org/nested.git"}, got.remotes)
}

func TestIncrementalProjectIdentityAllowsRemoteReturnAndUsesDiscoveryTime(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	base := t.TempDir()
	repo := filepath.Join(base, "my-app")
	subdir := filepath.Join(repo, "pkg")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	gitConfig := filepath.Join(repo, ".git", "config")
	setRemote := func(remote string) {
		t.Helper()
		content := ""
		if remote != "" {
			content = "[remote \"origin\"]\nurl = " + remote + "\n"
		}
		require.NoError(t, os.WriteFile(gitConfig, []byte(content), 0o644))
	}
	setRemote("https://example.com/org/app-a.git")

	deletedWT := filepath.Join(base, ".roborev", "ci-worktrees", "my_app", "roborev-ci-77-1")
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: repo,
	}))
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "sub-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: subdir,
	}))
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "wt-1", Project: "my_app", Machine: "local", Agent: "codex", Cwd: deletedWT,
	}))

	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	mainSess := db.Session{ID: "main-1", Project: "my_app", Machine: "local", Cwd: repo}
	subSess := db.Session{ID: "sub-1", Project: "my_app", Machine: "local", Cwd: subdir}
	wtSess := db.Session{ID: "wt-1", Project: "my_app", Machine: "local", Cwd: deletedWT}

	// Warm both /repo and /repo/pkg cache entries with app-a.
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, mainSess))
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, subSess))
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, wtSess))
	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/app-a", snaps["wt-1"].NormalizedRemote)

	// Backdate /repo/pkg cache entry deterministically so coarse wall clocks
	// (such as Windows) still observe /repo's fresh discovery as strictly newer.
	engine.projectIdentityMu.Lock()
	subKey := "local\x00" + subdir
	subEntry := engine.projectIdentityCache[subKey]
	subEntry.discoveredAt = subEntry.discoveredAt.Add(-10 * time.Second)
	engine.projectIdentityCache[subKey] = subEntry
	engine.projectIdentityMu.Unlock()

	// Switch repo to app-b and refresh only the /repo cache entry, then restore
	// the saved backdated /repo/pkg entry (which recordCheckoutRemoteLocked
	// evicts on remote change) to exercise the stale discoveredAt guard directly.
	setRemote("https://example.com/org/app-b.git")
	engine.refreshProjectIdentity("local", repo)
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, mainSess))

	snaps, err = database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	require.Equal(t, "example.com/org/app-b", snaps["wt-1"].NormalizedRemote)

	engine.projectIdentityMu.Lock()
	engine.projectIdentityCache[subKey] = subEntry
	require.Equal(t, "https://example.com/org/app-a.git", engine.projectIdentityCache[subKey].gitRemote)
	engine.projectIdentityMu.Unlock()

	// Writing from the restored backdated /repo/pkg entry carries its older
	// discoveredAt timestamp and must not revert wt-1 back to app-a.
	engine.invalidateProjectIdentityWritten("sub-1")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, subSess))
	snaps, err = database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/app-b", snaps["wt-1"].NormalizedRemote)

	// Switch repo back from app-b to app-a and refresh cache: main-1 previously wrote
	// app-a, and the per-session last-applied state must let the return to app-a write through.
	setRemote("https://example.com/org/app-a.git")
	engine.refreshProjectIdentity("local", repo)
	engine.projectIdentityMu.Lock()
	mainKey := "local\x00" + repo
	mainEntry := engine.projectIdentityCache[mainKey]
	mainEntry.discoveredAt = mainEntry.discoveredAt.Add(5 * time.Second)
	engine.projectIdentityCache[mainKey] = mainEntry
	engine.projectIdentityMu.Unlock()
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, mainSess))

	snaps, err = database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/app-a", snaps["wt-1"].NormalizedRemote)
}

func TestDiscoverDeletedSubdirInsideSurvivingCheckouts(t *testing.T) {
	t.Parallel()
	allowAll := func(string) bool { return true }

	makeRepo := func(t *testing.T, dir, remote string) string {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, ".git", "config"),
			[]byte("[remote \"origin\"]\nurl = "+remote+"\n"),
			0o644,
		))
		resolved, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		return resolved
	}

	t.Run("deleted subdir inside surviving custom-mapped repo resolves that repo", func(t *testing.T) {
		t.Parallel()
		checkout := filepath.Join(t.TempDir(), "custom-pool", "run-1")
		resolved := makeRepo(t, checkout, "https://example.com/org/repo-b.git")

		got := discoverLocalGitIdentity(filepath.Join(checkout, "deleted-build", "sub"), allowAll)
		assert.False(t, got.checkoutMissing)
		assert.Equal(t, resolved, got.rootPath)
		assert.Equal(t, "https://example.com/org/repo-b.git", got.remotes["origin"])
	})

	t.Run("deleted subdir inside surviving codex worktree resolves worktree repo", func(t *testing.T) {
		t.Parallel()
		wt := filepath.Join(t.TempDir(), ".codex", "worktrees", "a1b2", "my-app")
		resolved := makeRepo(t, wt, "https://example.com/org/repo-b.git")

		got := discoverLocalGitIdentity(filepath.Join(wt, "deleted-build"), allowAll)
		assert.False(t, got.checkoutMissing)
		assert.Equal(t, resolved, got.rootPath)
		assert.Equal(t, "https://example.com/org/repo-b.git", got.remotes["origin"])
	})

	t.Run("deleted codex worktree under outer git repo stays checkoutMissing", func(t *testing.T) {
		t.Parallel()
		outer := filepath.Join(t.TempDir(), "home")
		makeRepo(t, outer, "https://example.com/org/dotfiles.git")

		missing := filepath.Join(outer, ".codex", "worktrees", "a1b2", "my-app")
		got := discoverLocalGitIdentity(missing, allowAll)
		assert.True(t, got.checkoutMissing)
		assert.Empty(t, got.rootPath)
		assert.Empty(t, got.remotes)
	})

	t.Run("deleted subdir inside surviving github worktree resolves worktree repo", func(t *testing.T) {
		t.Parallel()
		wt := filepath.Join(t.TempDir(), "worktrees", "github.com", "org", "my-app", "wt-1")
		resolved := makeRepo(t, wt, "https://example.com/org/repo-b.git")

		got := discoverLocalGitIdentity(filepath.Join(wt, "deleted-sub"), allowAll)
		assert.False(t, got.checkoutMissing)
		assert.Equal(t, resolved, got.rootPath)
		assert.Equal(t, "https://example.com/org/repo-b.git", got.remotes["origin"])
	})

	t.Run("deleted github worktree under outer git repo stays checkoutMissing", func(t *testing.T) {
		t.Parallel()
		outer := filepath.Join(t.TempDir(), "home")
		makeRepo(t, outer, "https://example.com/org/dotfiles.git")

		missing := filepath.Join(outer, "worktrees", "github.com", "org", "my-app", "wt-1")
		got := discoverLocalGitIdentity(missing, allowAll)
		assert.True(t, got.checkoutMissing)
		assert.Empty(t, got.rootPath)
		assert.Empty(t, got.remotes)
	})

	t.Run("missing subdir inside surviving non-git codex worktree does not escape to outer git repo", func(t *testing.T) {
		t.Parallel()
		outer := filepath.Join(t.TempDir(), "home")
		makeRepo(t, outer, "https://example.com/org/dotfiles.git")
		plainWT := filepath.Join(outer, ".codex", "worktrees", "a1b2", "my-app")
		require.NoError(t, os.MkdirAll(plainWT, 0o755))

		got := discoverLocalGitIdentity(filepath.Join(plainWT, "deleted-build"), allowAll)
		assert.False(t, got.checkoutMissing)
		assert.True(t, got.checkoutPresent)
		assert.Empty(t, got.rootPath)
		assert.Empty(t, got.remotes)
	})

	t.Run("deleted custom-mapped checkout inside outer git repo stays checkoutMissing while surviving checkout resolves", func(t *testing.T) {
		ctx := t.Context()
		database := openTestDB(t)
		engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)

		outer := filepath.Join(t.TempDir(), "outer")
		makeRepo(t, outer, "https://example.com/org/outer.git")
		pool := filepath.Join(outer, "pool")
		require.NoError(t, os.MkdirAll(pool, 0o755))

		_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: pool,
			Layout:     db.WorktreeMappingLayoutExplicit,
			Project:    "my_app",
			Enabled:    true,
		})
		require.NoError(t, err)

		// Deleted custom-mapped checkout must stay checkoutMissing and not inherit outer repo.
		deletedObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-deleted", Project: "my_app", Machine: "local",
			Cwd: filepath.Join(pool, "run-deleted"),
		})
		require.True(t, ok)
		assert.True(t, deletedObs.CheckoutMissing)
		assert.Empty(t, deletedObs.GitRemote)

		// Surviving custom-mapped checkout with only a missing build subdir resolves its own repo.
		liveCheckout := filepath.Join(pool, "run-live")
		resolvedLive := makeRepo(t, liveCheckout, "https://example.com/org/inner.git")
		liveObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-live", Project: "my_app", Machine: "local",
			Cwd: filepath.Join(liveCheckout, "deleted-build"),
		})
		require.True(t, ok)
		assert.False(t, liveObs.CheckoutMissing)
		assert.Equal(t, resolvedLive, liveObs.RootPath)
		assert.Equal(t, "https://example.com/org/inner.git", liveObs.GitRemote)

		// Existing plain non-Git directory under custom mapping inside outer repo
		// must stop at mapping boundary and record CheckoutPresent (not outer repo),
		// including when only a working subfolder inside it was deleted.
		plainDir := filepath.Join(pool, "run-plain")
		require.NoError(t, os.MkdirAll(plainDir, 0o755))
		plainObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-plain", Project: "my_app", Machine: "local",
			Cwd: plainDir,
		})
		require.True(t, ok)
		assert.True(t, plainObs.CheckoutPresent)
		assert.False(t, plainObs.CheckoutMissing)
		assert.Empty(t, plainObs.GitRemote)

		plainSubObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-plain-sub", Project: "my_app", Machine: "local",
			Cwd: filepath.Join(plainDir, "deleted-build"),
		})
		require.True(t, ok)
		assert.True(t, plainSubObs.CheckoutPresent)
		assert.False(t, plainSubObs.CheckoutMissing)
		assert.Empty(t, plainSubObs.GitRemote)
	})

	t.Run("pattern rule rooted on outer git repo stops at matched checkout root", func(t *testing.T) {
		ctx := t.Context()
		database := openTestDB(t)
		engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)

		outer := filepath.Join(t.TempDir(), "home")
		makeRepo(t, outer, "https://example.com/org/dotfiles.git")
		plainMapped := filepath.Join(outer, "pool", "my_app", "slot-1")
		require.NoError(t, os.MkdirAll(plainMapped, 0o755))

		_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: outer,
			Layout:     db.WorktreeMappingLayoutPattern,
			Pattern:    "pool/{repo}/*",
			Enabled:    true,
		})
		require.NoError(t, err)

		// Existing non-Git matched checkout must stop at slot-1, not inherit dotfiles.git.
		obs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-mapped-plain", Project: "my_app", Machine: "local",
			Cwd: plainMapped,
		})
		require.True(t, ok)
		assert.True(t, obs.CheckoutPresent)
		assert.False(t, obs.CheckoutMissing)
		assert.Empty(t, obs.GitRemote)

		// Deleted subfolder inside surviving non-Git matched checkout stays CheckoutPresent.
		subObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-mapped-plain-sub", Project: "my_app", Machine: "local",
			Cwd: filepath.Join(plainMapped, "deleted-sub"),
		})
		require.True(t, ok)
		assert.True(t, subObs.CheckoutPresent)
		assert.False(t, subObs.CheckoutMissing)
		assert.Empty(t, subObs.GitRemote)

		// Genuinely deleted matched checkout is CheckoutMissing (does not inherit dotfiles.git).
		deletedObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-mapped-deleted", Project: "my_app", Machine: "local",
			Cwd: filepath.Join(outer, "pool", "my_app", "slot-gone"),
		})
		require.True(t, ok)
		assert.True(t, deletedObs.CheckoutMissing)
		assert.False(t, deletedObs.CheckoutPresent)
		assert.Empty(t, deletedObs.GitRemote)
	})

	t.Run("existing plain non-git codex worktree under outer git repo stops at boundary", func(t *testing.T) {
		t.Parallel()
		outer := filepath.Join(t.TempDir(), "home")
		makeRepo(t, outer, "https://example.com/org/dotfiles.git")
		plainWT := filepath.Join(outer, ".codex", "worktrees", "a1b2", "my-app")
		require.NoError(t, os.MkdirAll(plainWT, 0o755))

		got := discoverLocalGitIdentity(plainWT, allowAll)
		assert.True(t, got.checkoutPresent)
		assert.False(t, got.checkoutMissing)
		assert.Empty(t, got.rootPath)
		assert.Empty(t, got.remotes)
	})

	t.Run("pattern mapping prefix does not bound non-matching path inside surviving parent repo", func(t *testing.T) {
		ctx := t.Context()
		database := openTestDB(t)
		engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)

		repo := filepath.Join(t.TempDir(), "repo")
		resolvedRepo := makeRepo(t, repo, "https://example.com/org/main-repo.git")
		tmpDir := filepath.Join(repo, "tmp")
		require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "build"), 0o755))

		_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: tmpDir,
			Layout:     db.WorktreeMappingLayoutPattern,
			Pattern:    "{repo}.worktrees/*",
			Enabled:    true,
		})
		require.NoError(t, err)

		obs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-build", Project: "main-repo", Machine: "local",
			Cwd: filepath.Join(tmpDir, "build", "deleted"),
		})
		require.True(t, ok)
		assert.False(t, obs.CheckoutMissing)
		assert.Equal(t, resolvedRepo, obs.RootPath)
		assert.Equal(t, "https://example.com/org/main-repo.git", obs.GitRemote)
	})

	t.Run("root-prefix mapping preserves containment for surviving checkout with deleted subdir", func(t *testing.T) {
		t.Parallel()
		checkout := filepath.Join(t.TempDir(), "repo")
		resolvedCheckout := makeRepo(t, checkout, "https://example.com/org/root-mapped.git")
		rootPrefix := filepath.VolumeName(checkout) + string(filepath.Separator)

		got := discoverLocalGitIdentityWithBoundary(
			filepath.Join(checkout, "deleted-sub"),
			allowAll,
			func(string) (string, bool) { return rootPrefix, false },
		)
		assert.False(t, got.checkoutMissing)
		assert.Equal(t, resolvedCheckout, got.rootPath)
		assert.Equal(t, "https://example.com/org/root-mapped.git", got.remotes["origin"])
	})

	t.Run("conflicting surviving linked siblings in worktree container block checkoutMissing DB fallback", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		repoA := filepath.Join(base, "repo-a")
		repoB := filepath.Join(base, "repo-b")
		makeRepo(t, repoA, "https://example.com/org/repo-a.git")
		makeRepo(t, repoB, "https://example.com/org/repo-b.git")

		wtDirA := filepath.Join(repoA, ".git", "worktrees", "wt-a")
		wtDirB := filepath.Join(repoB, ".git", "worktrees", "wt-b")
		require.NoError(t, os.MkdirAll(wtDirA, 0o755))
		require.NoError(t, os.MkdirAll(wtDirB, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(wtDirA, "commondir"), []byte("../..\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(wtDirB, "commondir"), []byte("../..\n"), 0o644))

		container := filepath.Join(base, ".roborev", "ci-worktrees", "shared")
		sibA := filepath.Join(container, "roborev-ci-1-1")
		sibB := filepath.Join(container, "roborev-ci-1-2")
		require.NoError(t, os.MkdirAll(sibA, 0o755))
		require.NoError(t, os.MkdirAll(sibB, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sibA, ".git"), []byte("gitdir: "+wtDirA+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(sibB, ".git"), []byte("gitdir: "+wtDirB+"\n"), 0o644))

		deletedWT := filepath.Join(container, "roborev-ci-1-3")
		got := discoverLocalGitIdentity(deletedWT, allowAll)
		assert.Empty(t, got.rootPath)
		assert.Empty(t, got.remotes)
		assert.False(t, got.checkoutMissing, "conflicting surviving siblings must block DB inheritance fallback")
		assert.True(t, got.checkoutPresent, "conflicting surviving siblings must record checkout_missing=-1 so rebuilds preserve the block")
	})

	t.Run("innermost boundary wins when known worktree and custom mapping nest", func(t *testing.T) {
		ctx := t.Context()
		database := openTestDB(t)
		engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)

		home := t.TempDir()
		outerKnown := filepath.Join(home, ".codex", "worktrees", "ab12", "outer-repo")
		makeRepo(t, outerKnown, "https://example.com/org/outer-repo.git")
		nestedMapped := filepath.Join(outerKnown, "pool", "inner_app", "slot-1")
		require.NoError(t, os.MkdirAll(nestedMapped, 0o755))

		// Custom pattern rule strictly narrower than the enclosing Codex worktree.
		_, err := database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: outerKnown,
			Layout:     db.WorktreeMappingLayoutPattern,
			Pattern:    "pool/{repo}/*",
			Enabled:    true,
		})
		require.NoError(t, err)

		// Existing non-Git folder inside the nested custom mapping stops at slot-1.
		existingObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-nested-existing", Project: "inner_app", Machine: "local",
			Cwd: nestedMapped,
		})
		require.True(t, ok)
		assert.True(t, existingObs.CheckoutPresent)
		assert.False(t, existingObs.CheckoutMissing)
		assert.Empty(t, existingObs.GitRemote)

		// Deleted subfolder inside the surviving non-Git nested folder stays CheckoutPresent.
		missingSubObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-nested-sub", Project: "inner_app", Machine: "local",
			Cwd: filepath.Join(nestedMapped, "deleted-sub"),
		})
		require.True(t, ok)
		assert.True(t, missingSubObs.CheckoutPresent)
		assert.False(t, missingSubObs.CheckoutMissing)
		assert.Empty(t, missingSubObs.GitRemote)

		// Deleted custom checkout inside the surviving Codex worktree stays CheckoutMissing.
		deletedSlotObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-nested-deleted", Project: "inner_app", Machine: "local",
			Cwd: filepath.Join(outerKnown, "pool", "inner_app", "slot-gone"),
		})
		require.True(t, ok)
		assert.True(t, deletedSlotObs.CheckoutMissing)
		assert.False(t, deletedSlotObs.CheckoutPresent)
		assert.Empty(t, deletedSlotObs.GitRemote)

		// Wider custom mapping rooted on an outer Git repo wrapping a deleted
		// Codex worktree must honor the narrower known boundary and stay
		// CheckoutMissing (choosing the wider custom boundary would walk up
		// into dotfiles.git).
		dotfiles := filepath.Join(home, "dotfiles")
		makeRepo(t, dotfiles, "https://example.com/org/dotfiles.git")
		_, err = database.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: dotfiles,
			Layout:     db.WorktreeMappingLayoutExplicit,
			Project:    "dotfiles",
			Enabled:    true,
		})
		require.NoError(t, err)

		deletedCodexWT := filepath.Join(dotfiles, ".codex", "worktrees", "cd34", "other-app")
		codexObs, ok := engine.projectIdentityObservation(db.Session{
			ID: "s-wide-codex", Project: "other_app", Machine: "local",
			Cwd: deletedCodexWT,
		})
		require.True(t, ok)
		assert.True(t, codexObs.CheckoutMissing)
		assert.False(t, codexObs.CheckoutPresent)
		assert.Empty(t, codexObs.GitRemote)
	})

	t.Run("deepest recognized worktree layout wins when layouts nest", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()

		// Surviving outer nested worktree hosting an inner deleted container worktree:
		// inner .t3code/worktrees boundary must win so outer-repo is not inherited.
		outerParent := filepath.Join(base, "outer-repo")
		makeRepo(t, outerParent, "https://example.com/org/outer-repo.git")
		outerWT := filepath.Join(outerParent, ".claude", "worktrees", "outer-wt")
		resolvedOuterWT := makeRepo(t, outerWT, "https://example.com/org/outer-wt.git")

		innerDeleted := filepath.Join(outerWT, ".t3code", "worktrees", "inner-app", "slot-gone")
		got := discoverLocalGitIdentity(innerDeleted, allowAll)
		assert.True(t, got.checkoutMissing, "deepest container worktree boundary must beat outer .claude/worktrees")
		assert.Empty(t, got.remotes)
		assert.Empty(t, got.rootPath)

		// Second .claude/worktrees inside surviving outer .claude/worktrees recovers
		// from outer-wt (the immediate parent repo), not outerParent.
		innerNested := filepath.Join(outerWT, ".claude", "worktrees", "inner-wt")
		gotNested := discoverLocalGitIdentity(innerNested, allowAll)
		assert.False(t, gotNested.checkoutMissing)
		assert.Equal(t, "https://example.com/org/outer-wt.git", gotNested.remotes["origin"])
		assert.Equal(t, filepath.Join(resolvedOuterWT, ".claude", "worktrees", "inner-wt"), gotNested.rootPath)
		assert.Equal(t, export.WorktreeLinked, gotNested.worktreeKind)
	})

	t.Run("bare roborev ci-worktrees path stops discovery without climbing into outer repo", func(t *testing.T) {
		t.Parallel()
		workspace := filepath.Join(t.TempDir(), "workspace")
		makeRepo(t, workspace, "https://example.com/org/outer.git")

		bareDeletedSub := filepath.Join(workspace, ".roborev", "ci-worktrees", "roborev-ci-1-2", "src")
		got := discoverLocalGitIdentity(bareDeletedSub, allowAll)
		assert.True(t, got.checkoutMissing, "deleted bare roborev CI worktree must not climb into outer repo")
		assert.False(t, got.checkoutPresent)
		assert.Empty(t, got.remotes)
		assert.Empty(t, got.rootPath)

		bareDeletedRoot := filepath.Join(workspace, ".roborev", "ci-worktrees", "roborev-ci-1-2")
		gotRoot := discoverLocalGitIdentity(bareDeletedRoot, allowAll)
		assert.True(t, gotRoot.checkoutMissing)
		assert.Empty(t, gotRoot.remotes)
		assert.Empty(t, gotRoot.rootPath)

		// Plain non-Git directory at the bare CI worktree root stays bounded too.
		require.NoError(t, os.MkdirAll(bareDeletedRoot, 0o755))
		gotPresent := discoverLocalGitIdentity(bareDeletedRoot, allowAll)
		assert.True(t, gotPresent.checkoutPresent)
		assert.False(t, gotPresent.checkoutMissing)
		assert.Empty(t, gotPresent.remotes)
		assert.Empty(t, gotPresent.rootPath)
	})

	t.Run("refreshing missing subdir in recreated non-Git worktree retracts root and siblings while keeping direct history", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		home := t.TempDir()
		codexRoot := filepath.Join(home, ".codex", "worktrees", "ab12", "my-app")
		codexSub := filepath.Join(codexRoot, "sub")
		codexSibling := filepath.Join(codexRoot, "other")
		codexDirect := filepath.Join(codexRoot, "hist")

		database := openTestDB(t)
		engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		now := time.Now().UTC().Add(-time.Hour)
		remote := "https://example.com/org/my-app.git"

		require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, db.Session{
			ID: "main-1", Project: "my_app", Machine: "local", Agent: "claude", Cwd: filepath.Join(home, "my-app"),
		}, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "my_app", Machine: "local",
			RootPath: filepath.Join(home, "my-app"), RepositoryPath: filepath.Join(home, "my-app"),
			WorktreeRelationship: export.WorktreeMain, GitRemote: remote,
			GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}, "my_app"))
		for _, tc := range []struct {
			id, cwd string
		}{
			{"wt-root", codexRoot},
			{"wt-sub", codexSub},
			{"wt-other", codexSibling},
		} {
			require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, db.Session{
				ID: tc.id, Project: "my_app", Machine: "local", Agent: "claude", Cwd: tc.cwd,
			}, export.ProjectIdentityObservation{
				SessionID: tc.id, Project: "my_app", Machine: "local",
				RootPath: tc.cwd, RemoteResolution: export.ProjectResolutionUnknown,
				CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
			}, "my_app"))
		}
		// Historical direct Git identity inside the same worktree must stay intact.
		require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, db.Session{
			ID: "wt-direct", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexDirect,
		}, export.ProjectIdentityObservation{
			SessionID: "wt-direct", Project: "my_app", Machine: "local",
			RootPath: codexRoot, RepositoryPath: filepath.Join(home, "my-app"),
			WorktreeRelationship: export.WorktreeLinked, GitRemote: remote,
			GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt: now.Add(time.Minute),
		}, "my_app"))

		// Recreate codexRoot as a plain non-Git directory (sub and other stay deleted).
		require.NoError(t, os.MkdirAll(codexRoot, 0o755))
		resolvedCodexRoot, err := filepath.EvalSymlinks(codexRoot)
		require.NoError(t, err)

		subSess := db.Session{ID: "wt-sub", Project: "my_app", Machine: "local", Agent: "claude", Cwd: codexSub}
		obs, ok := engine.projectIdentityObservation(subSess)
		require.True(t, ok)
		assert.True(t, obs.CheckoutPresent)
		assert.Equal(t, resolvedCodexRoot, obs.CheckoutBoundaryPath)
		require.NoError(t, engine.writeProjectIdentityObservation(ctx, subSess))

		snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-root", "wt-sub", "wt-other", "wt-direct"})
		require.NoError(t, err)
		assert.Empty(t, snaps["wt-sub"].NormalizedRemote)
		assert.Empty(t, snaps["wt-root"].NormalizedRemote, "root session must retract via preserved checkout boundary")
		assert.Empty(t, snaps["wt-other"].NormalizedRemote, "sibling subdir session must retract via preserved checkout boundary")
		assert.Equal(t, "example.com/org/my-app", snaps["wt-direct"].NormalizedRemote, "historical direct identity must remain intact")
	})
}

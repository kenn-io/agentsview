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

	t.Run("existing generic github.com worktree path uses enclosing git repo", func(t *testing.T) {
		base := t.TempDir()
		repo := filepath.Join(base, "myrepo")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/myrepo.git\n"),
			0o644,
		))
		resolvedRepo, err := filepath.EvalSymlinks(repo)
		require.NoError(t, err)

		fixtureDir := filepath.Join(repo, "worktrees", "github.com", "acme", "sample", "fixture")
		require.NoError(t, os.MkdirAll(fixtureDir, 0o755))

		id := discoverLocalGitIdentity(fixtureDir, allowAll)
		assert.Equal(t, resolvedRepo, id.rootPath)
		assert.Equal(t, export.WorktreeMain, id.worktreeKind)
		assert.Equal(t, "https://example.com/acme/myrepo.git", id.remotes["origin"])

		// Missing files or subdirectories beneath the existing generic hosting
		// directory also resolve to the enclosing repository.
		missingSub := filepath.Join(fixtureDir, "missing-sub", "new.go")
		subID := discoverLocalGitIdentity(missingSub, allowAll)
		assert.Equal(t, resolvedRepo, subID.rootPath)
		assert.Equal(t, export.WorktreeMain, subID.worktreeKind)
		assert.Equal(t, "https://example.com/acme/myrepo.git", subID.remotes["origin"])

		// A missing directory under the same generic hosting path still stops at the boundary.
		gone := filepath.Join(repo, "worktrees", "github.com", "acme", "sample", "gone", "pkg")
		missingID := discoverLocalGitIdentity(gone, allowAll)
		assert.Empty(t, missingID.rootPath)
	})

	t.Run("container symlink sibling with relative gitdir recovers deleted worktree", func(t *testing.T) {
		base := t.TempDir()
		repoRoot := filepath.Join(base, "repos", "app")
		require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".git", "worktrees", "live-1"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoRoot, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoRoot, ".git", "worktrees", "live-1", "commondir"),
			[]byte("../..\n"),
			0o644,
		))
		realSibling := filepath.Join(base, "real-slots", "live-1")
		require.NoError(t, os.MkdirAll(realSibling, 0o755))
		// Relative gitdir resolves against realSibling, not the container symlink path.
		require.NoError(t, os.WriteFile(
			filepath.Join(realSibling, ".git"),
			[]byte("gitdir: ../../repos/app/.git/worktrees/live-1\n"),
			0o644,
		))
		container := filepath.Join(base, "nested", "deep", ".t3code", "worktrees", "app")
		require.NoError(t, os.MkdirAll(container, 0o755))
		if err := os.Symlink(realSibling, filepath.Join(container, "live-1")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		resolvedRepo, err := filepath.EvalSymlinks(repoRoot)
		require.NoError(t, err)
		resolvedContainer, err := filepath.EvalSymlinks(container)
		require.NoError(t, err)

		gone := filepath.Join(container, "gone-1", "pkg")
		id := discoverLocalGitIdentity(gone, allowAll)
		assert.Equal(t, filepath.Join(resolvedContainer, "gone-1"), id.rootPath)
		assert.Equal(t, resolvedRepo, id.repositoryPath)
		assert.Equal(t, export.WorktreeLinked, id.worktreeKind)
		assert.Equal(t, "https://example.com/acme/app.git", id.remotes["origin"])
	})

	t.Run("directory symlink inside worktree pointing to another repo resolves target repo", func(t *testing.T) {
		base := t.TempDir()
		outerRepo := filepath.Join(base, "app")
		require.NoError(t, os.MkdirAll(filepath.Join(outerRepo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(outerRepo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
			0o644,
		))
		targetRepo := filepath.Join(base, "dep")
		targetSub := filepath.Join(targetRepo, "pkg")
		require.NoError(t, os.MkdirAll(filepath.Join(targetRepo, ".git"), 0o755))
		require.NoError(t, os.MkdirAll(targetSub, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(targetRepo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/dep.git\n"),
			0o644,
		))
		wtDir := filepath.Join(outerRepo, ".claude", "worktrees", "wt-1")
		require.NoError(t, os.MkdirAll(wtDir, 0o755))
		linkedDir := filepath.Join(wtDir, "dep-link")
		if err := os.Symlink(targetSub, linkedDir); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		resolvedTarget, err := filepath.EvalSymlinks(targetRepo)
		require.NoError(t, err)

		id := discoverLocalGitIdentity(linkedDir, allowAll)
		assert.Equal(t, resolvedTarget, id.rootPath)
		assert.Equal(t, export.WorktreeMain, id.worktreeKind)
		assert.Equal(t, "https://example.com/acme/dep.git", id.remotes["origin"])
	})

	t.Run("symlink alias into existing non-git worktree stops at target boundary", func(t *testing.T) {
		base := t.TempDir()
		repo := filepath.Join(base, "app")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/app.git\n"),
			0o644,
		))
		plainWT := filepath.Join(repo, ".claude", "worktrees", "plain")
		require.NoError(t, os.MkdirAll(plainWT, 0o755))
		alias := filepath.Join(base, "alias")
		if err := os.Symlink(plainWT, alias); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		id := discoverLocalGitIdentity(alias, allowAll)
		assert.Empty(t, id.rootPath)
	})

	t.Run("deleted bare roborev ci worktree via symlinked container stops at barrier", func(t *testing.T) {
		base := t.TempDir()
		outer := filepath.Join(base, "outer")
		require.NoError(t, os.MkdirAll(filepath.Join(outer, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(outer, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/outer.git\n"),
			0o644,
		))
		ciContainer := filepath.Join(outer, ".roborev", "ci-worktrees")
		require.NoError(t, os.MkdirAll(ciContainer, 0o755))
		alias := filepath.Join(base, "alias")
		if err := os.Symlink(ciContainer, alias); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		gone := filepath.Join(alias, "roborev-ci-42-123456", "src")
		id := discoverLocalGitIdentity(gone, allowAll)
		assert.Empty(t, id.rootPath)
	})

	t.Run("missing path under symlink inside recognized worktree enforces target barrier", func(t *testing.T) {
		base := t.TempDir()
		outer := filepath.Join(base, "outer")
		require.NoError(t, os.MkdirAll(filepath.Join(outer, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(outer, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/outer.git\n"),
			0o644,
		))
		ciContainer := filepath.Join(outer, ".roborev", "ci-worktrees")
		require.NoError(t, os.MkdirAll(ciContainer, 0o755))

		wtDir := filepath.Join(base, "host", ".claude", "worktrees", "wt-1")
		require.NoError(t, os.MkdirAll(wtDir, 0o755))
		link := filepath.Join(wtDir, "ci-link")
		if err := os.Symlink(ciContainer, link); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		gone := filepath.Join(link, "roborev-ci-42-123456", "src")
		id := discoverLocalGitIdentity(gone, allowAll)
		assert.Empty(t, id.rootPath)
	})

	t.Run("deleted worktree beneath symlinked worktrees container uses resolved target layout", func(t *testing.T) {
		base := t.TempDir()
		repoA := filepath.Join(base, "repo-a")
		require.NoError(t, os.MkdirAll(filepath.Join(repoA, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoA, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/repo-a.git\n"),
			0o644,
		))
		repoB := filepath.Join(base, "repo-b")
		require.NoError(t, os.MkdirAll(filepath.Join(repoB, ".git", "worktrees", "live-1"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoB, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/repo-b.git\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(repoB, ".git", "worktrees", "live-1", "commondir"),
			[]byte("../..\n"),
			0o644,
		))
		targetContainer := filepath.Join(base, "storage", ".t3code", "worktrees", "repo-b")
		liveWT := filepath.Join(targetContainer, "live-1")
		require.NoError(t, os.MkdirAll(liveWT, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(liveWT, ".git"),
			[]byte("gitdir: "+filepath.Join(repoB, ".git", "worktrees", "live-1")+"\n"),
			0o644,
		))
		require.NoError(t, os.MkdirAll(filepath.Join(repoA, ".claude"), 0o755))
		if err := os.Symlink(targetContainer, filepath.Join(repoA, ".claude", "worktrees")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		resolvedRepoB, err := filepath.EvalSymlinks(repoB)
		require.NoError(t, err)
		resolvedContainer, err := filepath.EvalSymlinks(targetContainer)
		require.NoError(t, err)

		gone := filepath.Join(repoA, ".claude", "worktrees", "gone-1", "src")
		id := discoverLocalGitIdentity(gone, allowAll)
		assert.Equal(t, filepath.Join(resolvedContainer, "gone-1"), id.rootPath)
		assert.Equal(t, resolvedRepoB, id.repositoryPath)
		assert.Equal(t, "https://example.com/acme/repo-b.git", id.remotes["origin"])
	})

	t.Run("dangling symlink inside enclosing repo stops without climbing", func(t *testing.T) {
		base := t.TempDir()
		outer := filepath.Join(base, "outer")
		require.NoError(t, os.MkdirAll(filepath.Join(outer, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(outer, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://example.com/acme/outer.git\n"),
			0o644,
		))
		dangling := filepath.Join(outer, "alias")
		if err := os.Symlink(filepath.Join(base, "deleted-outside-worktree"), dangling); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		assert.Empty(t, discoverLocalGitIdentity(dangling, allowAll).rootPath)
		assert.Empty(t, discoverLocalGitIdentity(filepath.Join(dangling, "sub", "file.go"), allowAll).rootPath)
	})
}

func TestWriteProjectIdentityObservationAdvancesTimestampOnSameRemote(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	repo := filepath.Join(t.TempDir(), "repo")
	subDir := filepath.Join(repo, "sub")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(subDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".git", "config"),
		[]byte("[remote \"origin\"]\nurl = https://example.com/org/repo-a.git\n"),
		0o644,
	))
	resolvedRepo, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)

	sessA := db.Session{ID: "sess-a", Project: "repo", Machine: "local", Agent: "claude", Cwd: repo}
	sessB := db.Session{ID: "sess-b", Project: "repo", Machine: "local", Agent: "claude", Cwd: subDir}
	require.NoError(t, database.UpsertSession(ctx, sessA))
	require.NoError(t, database.UpsertSession(ctx, sessB))

	t1 := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Second)
	t3 := t1.Add(20 * time.Second)
	future := time.Now().Add(time.Hour)
	mappingVer := database.WorktreeMappingVersion()

	// Write remote A at T1.
	engine.projectIdentityMu.Lock()
	engine.projectIdentityCache = map[string]projectIdentityCacheEntry{
		"local\x00" + repo: {
			rootPath: resolvedRepo, repositoryPath: resolvedRepo,
			worktreeRootPath: resolvedRepo, worktreeName: filepath.Base(resolvedRepo),
			worktreeKind: export.WorktreeMain, gitRemoteName: "origin",
			gitRemote: "https://example.com/org/repo-a.git", remoteResolution: export.ProjectResolutionResolved,
			remoteCandidates: 1, mappingVersion: mappingVer, discoveredAt: t1, expiresAt: future,
		},
		// Staggered subdir cache observed a transient remote B at T2.
		"local\x00" + subDir: {
			rootPath: resolvedRepo, repositoryPath: resolvedRepo,
			worktreeRootPath: resolvedRepo, worktreeName: filepath.Base(resolvedRepo),
			worktreeKind: export.WorktreeMain, gitRemoteName: "origin",
			gitRemote: "https://example.com/org/repo-b.git", remoteResolution: export.ProjectResolutionResolved,
			remoteCandidates: 1, mappingVersion: mappingVer, discoveredAt: t2, expiresAt: future,
		},
	}
	engine.projectIdentityMu.Unlock()
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	// Rediscover remote A at T3; this must advance stored observed_at past T2.
	engine.projectIdentityMu.Lock()
	entry := engine.projectIdentityCache["local\x00"+repo]
	entry.discoveredAt = t3
	engine.projectIdentityCache["local\x00"+repo] = entry
	engine.projectIdentityMu.Unlock()
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	// Writing the stale T2 cached B from subDir must be rejected against T3.
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessB))

	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a", "sess-b"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-a", snaps["sess-a"].NormalizedRemote)
	assert.Equal(t, t3, snaps["sess-a"].ObservedAt)
	assert.Equal(t, "example.com/org/repo-a", snaps["sess-b"].NormalizedRemote)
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
}

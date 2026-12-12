package sync

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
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
	sessA := db.Session{ID: "sess-a", Project: "repo", Machine: "local", Agent: "gemini", Cwd: repo}
	require.NoError(t, database.UpsertSession(ctx, sessA))

	// The batch keeps A; a live observation writes B, rejects stale A, and
	// then accepts a real revert to A.
	setRemote("https://example.com/org/repo-a.git")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	setRemote("https://example.com/org/repo-b.git")
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: parser.ParsedSession{
			ID: "sess-a", Agent: parser.AgentGemini, Machine: "local",
			Project: "repo", Cwd: repo, StartCwd: repo, StartedAt: start, EndedAt: start.Add(time.Minute),
		},
		msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "hi", Timestamp: start}},
	}}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	// A full parse no longer treats checkout discovery as historical evidence.
	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-a", snaps["sess-a"].NormalizedRemote)
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	// Simulate a stale cached entry from before B so the DB rejects it.
	engine.projectIdentityMu.Lock()
	stale := engine.projectIdentityCache["local\x00"+repo]
	stale.gitRemote = "https://example.com/org/repo-a.git"
	stale.discoveredAt = stale.discoveredAt.Add(-time.Hour)
	engine.projectIdentityCache["local\x00"+repo] = stale
	engine.projectIdentityMu.Unlock()
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	snaps, err = database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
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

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
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestWriteProjectIdentityObservationRevertsAfterBatchAndStaleRejection(t *testing.T) {
	t.Parallel()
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
	require.NoError(t, engine.writer.WriteProjectIdentityObservation(ctx, sessA))

	setRemote("https://example.com/org/repo-b.git")
	outcome := engine.writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{{
		Sess: parser.ParsedSession{
			ID: "sess-a", Agent: parser.AgentClaude, Machine: "local",
			Project: "repo", Cwd: repo, StartedAt: start, EndedAt: start.Add(time.Minute),
		},
		Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "hi", Timestamp: start}},
	}}, sessionwrite.ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)

	// Simulate a stale cached entry from before B so the DB rejects it.
	engine.writer.ProjectIdentityMu.Lock()
	stale := engine.writer.ProjectIdentityCache["local\x00"+repo]
	stale.GitRemote = "https://example.com/org/repo-a.git"
	stale.DiscoveredAt = stale.DiscoveredAt.Add(-time.Hour)
	engine.writer.ProjectIdentityCache["local\x00"+repo] = stale
	engine.writer.ProjectIdentityMu.Unlock()
	require.NoError(t, engine.writer.WriteProjectIdentityObservation(ctx, sessA))

	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-b", snaps["sess-a"].NormalizedRemote)

	// Now a real revert back to repo-a writes through cleanly and invalidates sibling caches.
	sibDir := filepath.Join(repo, "sub")
	require.NoError(t, os.MkdirAll(sibDir, 0o755))
	setRemote("https://example.com/org/repo-a.git")
	engine.writer.ProjectIdentityMu.Lock()
	resolvedRepo, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	engine.writer.ProjectIdentityCache["local\x00"+sibDir] = sessionwrite.ProjectIdentityCacheEntry{
		RootPath:       resolvedRepo,
		RepositoryPath: resolvedRepo,
		GitRemote:      "https://example.com/org/repo-b.git",
		ExpiresAt:      time.Now().Add(time.Hour),
	}
	engine.writer.ProjectIdentityMu.Unlock()
	require.NoError(t, engine.writer.WriteProjectIdentityObservation(ctx, sessA))

	snaps, err = database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-a", snaps["sess-a"].NormalizedRemote)
	engine.writer.ProjectIdentityMu.Lock()
	_, staleSibRemains := engine.writer.ProjectIdentityCache["local\x00"+sibDir]
	engine.writer.ProjectIdentityMu.Unlock()
	assert.False(t, staleSibRemains, "conflicting sibling discovery cache must be evicted even without prior written entry")
}

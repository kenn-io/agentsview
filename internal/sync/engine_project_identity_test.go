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

func TestWriteProjectIdentityObservationRevertsRemoteABToA(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	configPath := filepath.Join(repo, ".git", "config")
	writeRemote := func(url string) {
		require.NoError(t, os.WriteFile(
			configPath,
			[]byte("[remote \"origin\"]\nurl = "+url+"\n"),
			0o644,
		))
		engine.clearResyncDiscoveryCaches()
	}

	sess := db.Session{
		ID:      "revert-sess",
		Project: "repo",
		Machine: "local",
		Agent:   "claude",
		Cwd:     repo,
	}
	require.NoError(t, database.UpsertSession(ctx, sess))

	writeRemote("https://example.com/org/repo-a.git")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sess))

	writeRemote("https://example.com/org/repo-b.git")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sess))

	// Reverting back to repo-a must not be skipped by historical fingerprint dedup.
	writeRemote("https://example.com/org/repo-a.git")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sess))

	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"revert-sess"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-a", snaps["revert-sess"].NormalizedRemote)
}

func TestBatchWriteInvalidatesIncrementalIdentityFingerprint(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	configPath := filepath.Join(repo, ".git", "config")
	writeRemote := func(url string) {
		require.NoError(t, os.WriteFile(
			configPath,
			[]byte("[remote \"origin\"]\nurl = "+url+"\n"),
			0o644,
		))
		engine.clearResyncDiscoveryCaches()
	}

	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	sessA := db.Session{
		ID:      "sess-a",
		Project: "repo",
		Machine: "local",
		Agent:   "claude",
		Cwd:     repo,
	}
	require.NoError(t, database.UpsertSession(ctx, sessA))

	// First incremental write records fingerprint for repo-a on sess-a.
	writeRemote("https://example.com/org/repo-a.git")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	// A full/batch write of sess-a observes repo-b and must invalidate the
	// cached incremental fingerprint for repo-a.
	writeRemote("https://example.com/org/repo-b.git")
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: parser.ParsedSession{
			ID:        "sess-a",
			Agent:     parser.AgentClaude,
			Machine:   "local",
			Project:   "repo",
			Cwd:       repo,
			StartedAt: start,
			EndedAt:   start.Add(time.Minute),
		},
		msgs: []parser.ParsedMessage{{
			Ordinal:   0,
			Role:      parser.RoleUser,
			Content:   "hi",
			Timestamp: start,
		}},
	}}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)

	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-b", snaps["sess-a"].NormalizedRemote)

	// Reverting back to repo-a and writing sess-a incrementally must not be
	// skipped by the stale pre-batch fingerprint for repo-a.
	writeRemote("https://example.com/org/repo-a.git")
	require.NoError(t, engine.writeProjectIdentityObservation(ctx, sessA))

	snaps, err = database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"sess-a"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/repo-a", snaps["sess-a"].NormalizedRemote)
}

package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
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

func TestReadGitCheckout(t *testing.T) {
	t.Parallel()
	const branchPrefix = "ref: refs/heads/"
	maxBranch := strings.Repeat("a", maxGitHEADBytes-len(branchPrefix))

	tests := []struct {
		name       string
		head       string
		wantState  export.CheckoutState
		wantBranch string
	}{
		{
			name:       "normal branch",
			head:       "ref: refs/heads/feature/demo-branch\n",
			wantState:  export.CheckoutBranch,
			wantBranch: "feature/demo-branch",
		},
		{
			name:       "normal branch with CRLF",
			head:       "ref: refs/heads/main\r\n",
			wantState:  export.CheckoutBranch,
			wantBranch: "main",
		},
		{
			name:       "normal branch with UTF-8",
			head:       "ref: refs/heads/release/v1-\u65e5\u672c\u8a9e\n",
			wantState:  export.CheckoutBranch,
			wantBranch: "release/v1-\u65e5\u672c\u8a9e",
		},
		{
			name:       "detached HEAD",
			head:       "0123456789abcdef0123456789abcdef01234567\n",
			wantState:  export.CheckoutDetached,
			wantBranch: "",
		},
		{
			name:       "empty HEAD",
			head:       "\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "empty branch after prefix",
			head:       "ref: refs/heads/\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing ESC",
			head:       "ref: refs/heads/feat\x1b[31mred\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing NUL",
			head:       "ref: refs/heads/feat\x00branch\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "multi-line HEAD",
			head:       "ref: refs/heads/main\nsecond-line\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "leading newline after prefix",
			head:       "ref: refs/heads/\nmain\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing unit separator",
			head:       "ref: refs/heads/feat\x1fpart\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing record separator",
			head:       "ref: refs/heads/feat\x1epart\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "branch containing DEL",
			head:       "ref: refs/heads/feat\x7fbranch\n",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "HEAD at exact 4 KiB cap",
			head:       branchPrefix + maxBranch,
			wantState:  export.CheckoutBranch,
			wantBranch: maxBranch,
		},
		{
			name:       "oversized branch HEAD above 4 KiB",
			head:       branchPrefix + maxBranch + "b",
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
		{
			name:       "oversized detached HEAD above 4 KiB",
			head:       strings.Repeat("a", maxGitHEADBytes+128),
			wantState:  export.CheckoutUnknown,
			wantBranch: "",
		},
	}

	allowAll := func(string) bool { return true }
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gitDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(tc.head), 0o644))

			state, branch := readGitCheckout(gitDir, allowAll)
			assert.Equal(t, tc.wantState, state)
			assert.Equal(t, tc.wantBranch, branch)
		})
	}
}

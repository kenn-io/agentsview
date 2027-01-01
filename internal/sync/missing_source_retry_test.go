package sync_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

// A dangling project link keeps Claude discovery incomplete, so the check for a
// moved transcript fails until the link is gone. The files saved in the same
// batch must not be parsed and written again on every retry.
func TestWatchBatchRetriesOnlyMissingSourcesAfterFailedMissingCheck(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupFocused(t, parser.AgentClaude, parser.AgentAntigravityCLI)
	missing := env.WriteClaudeSession(t, "project", "gone.jsonl", syncenv.ClaudeContent("hello", "hi"))
	saved := filepath.Join(env.AntigravityCLIDir, "conversations", "11111111-2222-4333-8444-555555555555.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(saved), 0o755))
	createAntigravityCLIDisplayStepDB(t, saved, "prompt")
	require.Equal(t, 2, env.Engine.SyncAll(t.Context(), nil).Synced)

	link := filepath.Join(env.ClaudeDir, "link")
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	require.NoError(t, os.Remove(missing))
	conn := openAntigravityCLITestDB(t, saved)
	insertAntigravityCLIStep(t, conn, 1, 15, "reply")
	require.NoError(t, conn.Close())

	stats, err := env.Engine.SyncWatchBatchThenRun(t.Context(), filewatch.WatchBatch{
		Paths: []string{saved, missing}, ReconcileRoots: []string{env.AntigravityCLIDir},
	}, nil, nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Equal(t, 1, stats.Synced)
	syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:11111111-2222-4333-8444-555555555555", 2)
	retry, ok := filewatch.RetryBatch(err)
	require.True(t, ok)
	assert.Equal(t, []string{missing}, retry.Paths)
	assert.Equal(t, []string{env.AntigravityCLIDir}, retry.ReconcileRoots,
		"the roots were not reconciled yet")

	require.NoError(t, os.Remove(link))
	_, err = env.Engine.SyncWatchBatchThenRun(t.Context(), retry, nil, nil)
	require.NoError(t, err)
	session, err := env.DB.GetSessionFull(t.Context(), "gone")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.NotNil(t, session.SourceMissingAt, "the retry must finish the missing-file check")
}

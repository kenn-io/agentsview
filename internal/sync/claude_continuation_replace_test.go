package sync_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSyncPathsClaudeEarlierContinuationReplacesMessages(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)
	later := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-08-05T03:42:00Z", "B0").
		AddClaudeAssistant("2026-08-05T03:43:00Z", "B1").String()
	laterPath := env.WriteSession(t, env.ClaudeDir,
		filepath.Join("project", "later-parent", "subagents", "agent-reviewer.jsonl"), later)
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{laterPath}))
	assertMessageContent(t, env.DB, "agent-reviewer", "B0", "B1")

	// A restored earlier transcript is larger, so discovery selects its path.
	// Its messages precede the already archived ordinals and require replacement.
	earlier := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-08-05T03:40:00Z", "A0").
		AddClaudeAssistant("2026-08-05T03:41:00Z", "A1").String() +
		"{\"type\":\"ai-title\",\"aiTitle\":\"Earlier review\"}\n"
	require.Greater(t, len(earlier), len(later))
	earlierPath := env.WriteSession(t, env.ClaudeDir,
		filepath.Join("project", "earlier-parent", "subagents", "agent-reviewer.jsonl"), earlier)
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{earlierPath}))
	assert.Equal(t, earlierPath, env.DB.GetSessionFilePath(t.Context(), "agent-reviewer"))
	assertMessageContent(t, env.DB, "agent-reviewer", "A0", "A1", "B0", "B1")
}

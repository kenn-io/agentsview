package parsediff_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/parsediff"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestParseDiffIgnoresLauncherParents(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupFocused(t, parser.AgentClaude, parser.AgentGemini)
	env.WriteClaudeSession(t, "test-proj", "pd-prs.jsonl", testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("Review", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("Opened", syncenv.TsZeroS1),
	))
	env.WriteGeminiSession(t,
		filepath.Join("tmp", "annhash", "chats", "session-001.json"),
		parseDiffGeminiContent("pd-worker", "annhash"))
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2})

	// A launcher-supplied parent on a full-replace agent's session is not
	// parser drift.
	_, err := env.DB.SetSessionExternalParent(
		t.Context(), "gemini:pd-worker", "pd-prs")
	require.NoError(t, err)
	report := runParseDiff(t, env, parsediff.Options{})
	assert.Equal(t, parsediff.Totals{Examined: 2, Identical: 2}, report.Totals)
}

func TestParseDiffDetectsPRLinkChanges(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	env.WriteClaudeSession(t, "proj", "changed-pr.jsonl", testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("Review https://github.com/owner/repo/pull/1", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("Working", syncenv.TsZeroS1),
		`{"type":"pr-link","prNumber":2,"prUrl":"https://github.com/owner/repo/pull/2","prRepository":"owner/repo","timestamp":"2024-01-01T00:00:02Z"}`,
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	report := runParseDiff(t, env, parsediff.Options{})
	assert.Equal(t, 1, report.Totals.Identical)
	syncenv.MutateDB(t, env, `UPDATE sessions SET pr_links='' WHERE id='changed-pr'`)
	report = runParseDiff(t, env, parsediff.Options{})
	assert.Equal(t, 1, report.Totals.Changed)
	assert.Equal(t, 1, report.FieldCounts[parsediff.FieldPRLinks])
}

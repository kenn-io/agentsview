package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestSessionCommits(t *testing.T) {
	const fullSHA = "abc1234567890123456789012345678901234567"
	dataDir := newAgentDataDir(t)
	seedSession(t, dataDir, "s-commit", "project-a")
	d, err := db.Open(t.Context(), filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{SessionID: "s-commit", Ordinal: 0, Role: "user", Content: "Fix\x1b parser\n" + strings.Repeat("x", 200) + "END", Timestamp: "2026-10-30T10:09:00Z"},
		{SessionID: "s-commit", Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{
			{SessionID: "s-commit", ToolName: "Bash", Category: "Bash", ToolUseID: "exact-call", InputJSON: `{"command":"git commit -m fix"}`, ResultContent: "[main " + fullSHA + "] Fix parser", ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Content: "[main " + fullSHA + "] Fix parser"}}},
		}},
	}))
	_, err = d.StoreResolvedCommitLinks(t.Context(), []db.CommitLink{{
		SessionID: "s-commit", SHA: fullSHA, Branch: "main", Subject: "Fix parser",
		MessageOrdinal: 1, CallIndex: 0, ToolUseID: "exact-call",
	}})
	require.NoError(t, err)
	_, err = d.StoreTrailerCommitLinks(t.Context(), "repo", "", []gitlog.TrailerCommit{{SHA: strings.Repeat("e", 40), Subject: "Editor commit", CommittedAt: "2026-10-30T10:10:00Z", Sessions: []string{"claude:s-commit"}}})
	require.NoError(t, err)
	require.NoError(t, d.Close())
	t.Run("json", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(), "session", "commits", "s-commit", "--format", "json")
		require.NoError(t, err)
		got := decodeCLIJSON[db.SessionCommitList](t, out)
		require.Len(t, got.Commits, 2)
		// JSON preserves the full prompt; human output sanitizes and truncates it.
		for _, commit := range got.Commits {
			require.NotNil(t, commit.Turn)
			assert.Equal(t, "Fix\x1b parser\n"+strings.Repeat("x", 200)+"END", commit.Turn.Text)
		}
	})
	t.Run("human", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(), "session", "commits", "s-commit")
		require.NoError(t, err)
		assert.Contains(t, out, "commit message")
		assert.Contains(t, out, "Editor commit")
		assert.Regexp(t, `SESSION\s+ORDINAL\s+TIME\s+SOURCE\s+SHA\s+BRANCH\s+SUBJECT\s+USER TURN`, out)
		assert.Regexp(t, `s-commit\s+1\s+transcript\s+`+fullSHA+`\s+main\s+Fix parser`, out)
		assert.Contains(t, out, "0: Fix parser ")
		assert.Contains(t, out, "(estimated)")
		assert.Contains(t, out, "…")
		assert.NotContains(t, out, "END")
		assert.NotContains(t, out, "\x1b")
	})
}

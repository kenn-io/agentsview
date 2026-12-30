package query

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	gitlog "go.kenn.io/agentsview/internal/db/git"
)

func TestSessionCommits(t *testing.T) {
	const fullSHA = "abc1234567890123456789012345678901234567"
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSession(t, dataDir, "s-commit", "project-a")
	d, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(dataDir, "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{SessionID: "s-commit", Ordinal: 0, Role: "user", Content: "Fix\x1b[0m parser\n" + strings.Repeat("x", 200) + "END", Timestamp: "2026-10-30T10:09:00Z"},
	}))
	_, err = d.StoreTrailerCommitLinks(t.Context(), "repo", "https://github.com/example/repo.git", []gitlog.TrailerCommit{
		{SHA: fullSHA, Branch: "main", Subject: "Fix parser", CommittedAt: "2026-10-30T10:09:30Z", Sessions: []string{"claude:s-commit"}},
		{SHA: strings.Repeat("e", 40), Subject: clitest.WideName, CommittedAt: "2026-10-30T10:10:00Z", Sessions: []string{"claude:s-commit"}},
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())
	t.Run("json", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "commits", "s-commit", "--format", "json")
		require.NoError(t, err)
		got := clitest.DecodeCLIJSON[annotationdb.SessionCommitList](t, out)
		require.Len(t, got.Commits, 2)
		assert.Equal(t, "github.com/example/repo", got.Commits[0].Origin)
		// JSON preserves the full prompt; human output sanitizes and truncates it.
		for _, commit := range got.Commits {
			require.NotNil(t, commit.Turn)
			assert.Equal(t, "Fix\x1b[0m parser\n"+strings.Repeat("x", 200)+"END", commit.Turn.Text)
		}
	})
	t.Run("human", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "commits", "s-commit")
		require.NoError(t, err)
		assert.Contains(t, out, "commit message")
		clitest.AssertColumnAligned(t, out, "USER TURN", "0: Fix parser", "0: Fix parser")
		assert.Regexp(t, `SESSION\s+ORDINAL\s+TIME\s+SOURCE\s+SHA\s+BRANCH\s+SUBJECT\s+USER TURN`, out)
		assert.Regexp(t, `s-commit\s+0\s+2026-10-30T10:09:30Z\s+commit message\s+`+fullSHA+`\s+main\s+Fix parser`, out)
		assert.Contains(t, out, "0: Fix parser ")
		assert.Contains(t, out, "(estimated)")
		assert.Contains(t, out, "…")
		assert.NotContains(t, out, "END")
		assert.NotContains(t, out, "\x1b")
	})
}

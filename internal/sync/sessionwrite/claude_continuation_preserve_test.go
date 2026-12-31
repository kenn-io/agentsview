package sessionwrite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestClaudeContinuationWriteFailureContinuesBatch(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER reject_claude_sources
			BEFORE INSERT ON claude_subagent_sources
			BEGIN SELECT RAISE(FAIL, 'reject source provenance'); END`)
		return err
	}))
	root := t.TempDir()
	batch := []PendingWrite{
		{
			Sess: parser.ParsedSession{
				ID: "agent-reviewer", Agent: parser.AgentClaude, Machine: "local", Project: "project",
				ClaudeSubagentSources: []string{filepath.Join(root, "first.jsonl"), filepath.Join(root, "second.jsonl")},
			},
			Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "rejected"}},
		},
		{
			Sess: parser.ParsedSession{ID: "independent", Agent: parser.AgentClaude, Machine: "local", Project: "project"},
			Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "saved"}},
		},
	}
	outcome := writer.WriteBatchWithOutcome(batch, ModeDefault, true)
	require.Equal(t, 1, outcome.FailedSessions)
	require.Equal(t, 1, outcome.WrittenSessions)
	messages, err := database.GetAllMessages(t.Context(), "independent")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "saved", messages[0].Content)
}

func TestClaudeS3WritesDoNotRetainTemporaryContributors(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	write := PendingWrite{
		Sess: parser.ParsedSession{
			ID: "s3:agent-reviewer", Agent: parser.AgentClaude, Machine: "local", Project: "project",
			File:                  parser.FileInfo{Path: "s3://example-bucket/project/parent/subagents/agent-reviewer.jsonl"},
			ClaudeSubagentSources: []string{filepath.Join(t.TempDir(), "removed-materialization.jsonl")},
		},
		Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "original"}},
	}
	require.Equal(t, 1, writer.WriteBatchWithOutcome([]PendingWrite{write}, ModeDefault, true).WrittenSessions)
	paths, err := database.GetClaudeSubagentSources(t.Context(), write.Sess.ID)
	require.NoError(t, err)
	assert.Empty(t, paths)
	write.Msgs[0].Content = "updated"
	require.Equal(t, 1, writer.WriteBatchWithOutcome([]PendingWrite{write}, ModeDefault, true).WrittenSessions)
	messages, err := database.GetAllMessages(t.Context(), write.Sess.ID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "updated", messages[0].Content)
}

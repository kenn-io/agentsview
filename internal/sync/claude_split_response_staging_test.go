package sync

import (
	"database/sql"
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// TestClaudeDAGStagingKeepsPreSplitVersionOnWriteFailure checks that staging
// a multi-session Claude source does not raise a session stored before the
// split-response version. If the write then fails, the preserved row keeps
// its old stored total and readers still remove the duplicate snapshot.
func TestClaudeDAGStagingKeepsPreSplitVersionOnWriteFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	root := t.TempDir()
	projectDir := filepath.Join(root, "project-a")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	path := filepath.Join(projectDir, "forked.jsonl")
	builder := newClaudeDAGBuilder(false)
	require.NoError(t, os.WriteFile(path, []byte(builder.String()), 0o644))

	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	initial := engine.SyncAll(ctx, nil)
	require.Equal(t, 1, initial.Synced)
	require.Zero(t, initial.Failed)

	// Put "forked" in the state an archive parsed before the split-response
	// version has: 925 stored output tokens and two duplicate snapshots.
	require.NoError(t, database.InsertMessages(ctx, []db.Message{
		{
			SessionID: "forked", Ordinal: 100, Role: "assistant",
			Model:           "claude-opus-4-6",
			HasOutputTokens: true, OutputTokens: 460,
			ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
			TokenUsage: jsontext.Value(`{"output_tokens":460}`),
		},
		{
			SessionID: "forked", Ordinal: 101, Role: "assistant",
			Model:           "claude-opus-4-6",
			HasOutputTokens: true, OutputTokens: 465,
			ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
			TokenUsage: jsontext.Value(`{"output_tokens":465}`),
		},
	}))
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, `
		UPDATE sessions
		   SET total_output_tokens = 925, has_total_output_tokens = 1,
		       data_version = ?
		 WHERE id = 'forked'`, db.ClaudeSplitResponseDataVersion-1)
	require.NoError(t, err)
	usage, err := database.GetSessionUsage(ctx, "forked", false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 465, usage.TotalOutputTokens,
		"precondition: readers remove the duplicate snapshot")

	// A fork makes the source multi-session, so sync stages its sessions
	// before writing; the injected failure leaves the old row in place.
	addClaudeDAGFork(builder)
	require.NoError(t, os.WriteFile(path, []byte(builder.String()), 0o644))
	_, err = raw.ExecContext(ctx, `
		CREATE TRIGGER fail_claude_split_total_write
		BEFORE UPDATE OF total_output_tokens ON sessions
		WHEN OLD.id = 'forked'
		BEGIN
			SELECT RAISE(FAIL, 'injected Claude DAG write failure');
		END`)
	require.NoError(t, err)
	failedEngine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(failedEngine.Close)
	failed := failedEngine.SyncAll(ctx, nil)
	assert.Positive(t, failed.Failed, "the injected failure must fail the source")

	version := database.GetSessionDataVersion(ctx, "forked")
	assert.Equal(t, db.ClaudeSplitResponseDataVersion-1, version,
		"staging keeps a pre-split session below the split-response version")
	usage, err = database.GetSessionUsage(ctx, "forked", false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 465, usage.TotalOutputTokens,
		"the failed write keeps the corrected total on read")

	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_claude_split_total_write`)
	require.NoError(t, err)
	retried := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(retried.Close)
	finished := retried.SyncAll(ctx, nil)
	require.Zero(t, finished.Failed, strings.Join(finished.Warnings, "; "))
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, "forked"),
		"a successful reparse promotes the session")
}

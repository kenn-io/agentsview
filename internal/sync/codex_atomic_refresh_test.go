package sync

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// TestCodexFailedSingleSessionRefreshKeepsStoredUsage refreshes one plain
// Codex session whose reply and output count changed. The full replacement
// commits messages, usage, totals and the data version together, so a failed
// finalize keeps the stored messages and total, and the retry publishes both.
func TestCodexFailedSingleSessionRefreshKeepsStoredUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		thread = "b2000000-0000-4000-8000-000000000106"
		ts     = "2026-09-12T10:00:00Z"
	)
	root := t.TempDir()
	transcript := func(reply string, output int) string {
		return testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(thread, "/work/project", "codex_cli_rs", ts),
			syncfixture.CodexUserEntryJSON(ts, "summarize the diff"),
			syncfixture.CodexAssistantEntryJSON(ts, reply),
			syncfixture.CodexTokenCountJSON(ts, 100, output),
		)
	}
	path := syncfixture.WriteCodexRollout(t, root, "01",
		"rollout-2026-09-12T10-00-00-"+thread+".jsonl",
		transcript("first answer", 5))

	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, root)
	require.NoError(t, engine.SyncPathsContext(ctx, []string{path}))
	sessionID := "codex:" + thread
	require.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID))
	beforeMsgs := syncfixture.MessageContents(t, database, sessionID)
	require.Equal(t, []string{"summarize the diff", "first answer"}, beforeMsgs)
	beforeUsage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, beforeUsage)
	require.Equal(t, 5, beforeUsage.TotalOutputTokens)

	syncfixture.WriteCodexRollout(t, root, "01",
		"rollout-2026-09-12T10-00-00-"+thread+".jsonl",
		transcript("revised answer", 8))

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_codex_refresh_finalize
		BEFORE UPDATE OF data_version ON sessions
		WHEN OLD.id = '%s' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected Codex finalize failure');
		END`, sessionID, db.CurrentDataVersion()))
	require.NoError(t, err)

	err = engine.RefreshSessionByIDContext(ctx, sessionID)
	require.Error(t, err, "the injected finalize failure fails the refresh")
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID),
		"the failed refresh keeps the previous version")
	assert.Equal(t, beforeMsgs, syncfixture.MessageContents(t, database, sessionID),
		"the failed refresh keeps the stored messages")
	afterUsage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, afterUsage)
	assert.Equal(t, 5, afterUsage.TotalOutputTokens,
		"the failed refresh keeps the old output total beside the old messages")

	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_codex_refresh_finalize`)
	require.NoError(t, err)
	require.NoError(t, engine.RefreshSessionByIDContext(ctx, sessionID))
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID))
	assert.Equal(t, []string{"summarize the diff", "revised answer"},
		syncfixture.MessageContents(t, database, sessionID))
	afterUsage, err = database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, afterUsage)
	assert.Equal(t, 8, afterUsage.TotalOutputTokens,
		"the retried refresh publishes the changed output total")
}

// TestCodexStagedFailedRefreshKeepsStoredUsage drives an ordinary sync of a
// changed plain Codex transcript through the staged streaming path by lowering
// the staging threshold. The staged publish keeps the transcript, usage
// events, plan usage, total and data version in one transaction, so a failed
// finalize keeps the stored messages and total, and the retry publishes both.
func TestCodexStagedFailedRefreshKeepsStoredUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		thread = "b2000000-0000-4000-8000-000000000107"
		ts     = "2026-09-12T10:00:00Z"
	)
	root := t.TempDir()
	transcript := func(reply string, output int) string {
		return testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(thread, "/work/project", "codex_cli_rs", ts),
			syncfixture.CodexUserEntryJSON(ts, "summarize the diff"),
			syncfixture.CodexAssistantEntryJSON(ts, reply),
			syncfixture.CodexTokenCountJSON(ts, 100, output),
		)
	}
	syncfixture.WriteCodexRollout(t, root, "01",
		"rollout-2026-09-12T10-00-00-"+thread+".jsonl",
		transcript("first answer", 5))

	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine:                  "local",
		StagedCodexParseMinBytes: 1,
		CodexStagingDir:          t.TempDir(),
	})
	t.Cleanup(engine.Close)
	sessionID := "codex:" + thread

	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	require.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID))
	beforeMsgs := syncfixture.MessageContents(t, database, sessionID)
	require.Equal(t, []string{"summarize the diff", "first answer"}, beforeMsgs)
	beforeUsage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, beforeUsage)
	require.Equal(t, 5, beforeUsage.TotalOutputTokens)

	syncfixture.WriteCodexRollout(t, root, "01",
		"rollout-2026-09-12T10-00-00-"+thread+".jsonl",
		transcript("revised answer", 8))

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_codex_staged_refresh_finalize
		BEFORE UPDATE OF data_version ON sessions
		WHEN OLD.id = '%s' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected staged Codex finalize failure');
		END`, sessionID, db.CurrentDataVersion()))
	require.NoError(t, err)

	failed := engine.SyncAll(ctx, nil)
	assert.Positive(t, failed.Failed, "the injected finalize failure fails the refresh")
	assert.LessOrEqual(t, database.GetSessionDataVersion(ctx, sessionID),
		db.CurrentDataVersion()-1,
		"the failed staged refresh keeps the session marked for retry")
	assert.Equal(t, beforeMsgs, syncfixture.MessageContents(t, database, sessionID),
		"the failed staged refresh keeps the stored messages")
	afterUsage, err := database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, afterUsage)
	assert.Equal(t, 5, afterUsage.TotalOutputTokens,
		"the failed staged refresh keeps the old output total beside the old messages")

	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_codex_staged_refresh_finalize`)
	require.NoError(t, err)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, db.CurrentDataVersion(),
		database.GetSessionDataVersion(ctx, sessionID))
	assert.Equal(t, []string{"summarize the diff", "revised answer"},
		syncfixture.MessageContents(t, database, sessionID))
	afterUsage, err = database.GetSessionUsage(ctx, sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, afterUsage)
	assert.Equal(t, 8, afterUsage.TotalOutputTokens,
		"the retried staged refresh publishes the changed output total")
}

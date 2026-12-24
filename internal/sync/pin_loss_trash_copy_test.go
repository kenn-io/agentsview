package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A default-mode sync that replaces a transcript and loses a pinned message
// keeps the stored row's summary in the Trash copy, not the replacement's.
func TestSyncPathsPinLossTrashCopyKeepsStoredMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := setupSingleAgentTestEnv(t, parser.AgentCodex)
	const id = "pin-loss"
	sessionID := "codex:" + id
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(tsEarly, id, "/workspace/project", "user").
		AddCodexMessage(tsEarlyS1, "user", "first question").
		AddCodexMessage(tsEarlyS5, "assistant", "kept answer").
		AddRaw(testjsonl.CodexTokenCountJSON(tsEarlyS5, 1000, 200, 0)).
		String()
	path := env.writeCodexSession(
		t, filepath.Join("2026", "07", "14"),
		"rollout-2026-07-14T12-00-00-"+id+".jsonl", content,
	)
	env.engine.SyncPaths([]string{path})
	before := fetchMessages(t, env.db, sessionID)
	require.Len(t, before, 2)
	_, err := env.db.PinMessage(ctx, sessionID, before[1].ID, new("keep this answer"))
	require.NoError(t, err)
	stored, err := env.db.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, len(before), stored.MessageCount)

	// An older parser version turns the next full parse into a replacement
	// that drops the pinned reply.
	require.NoError(t, env.db.SetSessionDataVersion(ctx, sessionID, db.CurrentDataVersion()-1))
	replacement := testjsonl.NewSessionBuilder().
		AddCodexMeta(tsEarly, id, "/workspace/project", "user").
		AddCodexMessage(tsEarlyS1, "user", "first question").
		String()
	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o644))
	env.engine.SyncPaths([]string{path})

	active := fetchMessages(t, env.db, sessionID)
	require.Len(t, active, 1)
	trashed, err := env.db.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	assert.Equal(t, len(before), trashed[0].MessageCount)
	assert.Equal(t, stored.FirstMessage, trashed[0].FirstMessage)
	assert.Equal(t, stored.PeakContextTokens, trashed[0].PeakContextTokens)
	pins, err := env.db.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
}

// A failed replacement in the batch sync path leaves the stored row's summary
// alone, so the retry that drops a pinned message archives the summary of the
// messages its Trash copy keeps.
func TestSyncAllPinLossTrashCopyKeepsStoredMetadataAfterFailedWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := setupSingleAgentTestEnv(t, parser.AgentCodex)
	const id = "pin-loss-batch"
	sessionID := "codex:" + id
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(tsEarly, id, "/workspace/project", "user").
		AddCodexMessage(tsEarlyS1, "user", "first question").
		AddCodexMessage(tsEarlyS5, "assistant", "kept answer").
		AddRaw(testjsonl.CodexTokenCountJSON(tsEarlyS5, 1000, 200, 0)).
		String()
	path := env.writeCodexSession(
		t, filepath.Join("2026", "07", "14"),
		"rollout-2026-07-14T12-00-00-"+id+".jsonl", content,
	)
	stats := env.engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	before := fetchMessages(t, env.db, sessionID)
	require.Len(t, before, 2)
	_, err := env.db.PinMessage(ctx, sessionID, before[1].ID, new("keep this answer"))
	require.NoError(t, err)
	stored, err := env.db.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, len(before), stored.MessageCount)

	replacement := testjsonl.NewSessionBuilder().
		AddCodexMeta(tsEarly, id, "/workspace/project", "user").
		AddCodexMessage(tsEarlyS1, "user", "first question").
		String()
	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o644))

	raw, err := sql.Open("sqlite3", env.db.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER fail_batch_replacement_version_write
		BEFORE UPDATE OF data_version ON sessions
		WHEN OLD.id = '%s' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected replacement version write failure');
		END`, sessionID, db.CurrentDataVersion()))
	require.NoError(t, err)

	stats = env.engine.SyncAll(ctx, nil)
	require.Positive(t, stats.Failed, "the injected failure must fail the replacement")
	storedAfterFailure, err := env.db.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, len(before), storedAfterFailure.MessageCount,
		"a failed replacement keeps the stored summary beside the stored messages")

	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_batch_replacement_version_write`)
	require.NoError(t, err)
	stats = env.engine.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)

	active := fetchMessages(t, env.db, sessionID)
	require.Len(t, active, 1)
	trashed, err := env.db.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	assert.Equal(t, len(before), trashed[0].MessageCount)
	assert.Equal(t, stored.FirstMessage, trashed[0].FirstMessage)
	assert.Equal(t, stored.PeakContextTokens, trashed[0].PeakContextTokens)
	pins, err := env.db.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
}

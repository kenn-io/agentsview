package sync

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

// TestSyncAllScopedUpgradeBatchesInPlaceUpdates verifies that a scoped upgrade
// through SyncAll routes stale sessions through batched writes (rather than
// per-session multi-transaction writes), prepares batches safely in parallel,
// preserves existing message rowids via in-place diffing, and promotes every
// session to CurrentDataVersion.
func TestSyncAllScopedUpgradeBatchesInPlaceUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	codexRoot := t.TempDir()
	dayDir := filepath.Join(codexRoot, "2026", "08", "01")
	require.NoError(t, os.MkdirAll(dayDir, 0o700))

	const sessionCount = 6
	for i := range sessionCount {
		uuid := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
		path := filepath.Join(dayDir, fmt.Sprintf("rollout-2026-08-01T10-00-0%d-%s.jsonl", i, uuid))
		body := fmt.Sprintf(
			`{"timestamp":"2026-08-01T10:00:0%d.000Z","type":"session_meta","payload":{"id":"%s","timestamp":"2026-08-01T10:00:0%d.000Z","cwd":"/tmp/sample-proj","originator":"codex_cli_rs"}}`+"\n"+
				`{"timestamp":"2026-08-01T10:00:0%d.100Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Check session %d"}]}}`+"\n"+
				`{"timestamp":"2026-08-01T10:00:0%d.200Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checked session %d"}]}}`+"\n",
			i, uuid, i, i, i, i, i,
		)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}

	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(ctx, nil)
	require.Zero(t, initial.Failed)
	require.Equal(t, sessionCount, initial.Synced)

	readMessageRowIDs := func() map[string]int64 {
		rows, err := database.Reader().QueryContext(ctx,
			"SELECT session_id || ':' || ordinal, id FROM messages")
		require.NoError(t, err)
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var key string
			var id int64
			require.NoError(t, rows.Scan(&key, &id))
			out[key] = id
		}
		require.NoError(t, rows.Err())
		return out
	}

	// Record existing message rowids, then simulate a pending scoped upgrade
	// where every Codex session sits at an older data_version and has NULL
	// dialogue_text.
	rowidsBefore := readMessageRowIDs()
	require.Len(t, rowidsBefore, sessionCount*2)

	staleVersion := db.CurrentDataVersion() - 1
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"UPDATE sessions SET data_version = ?", staleVersion); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE messages SET dialogue_text = NULL, dialogue_is_content = 0"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			"INSERT INTO stats (key, value) VALUES ('scoped_upgrade_pending', '1') ON CONFLICT(key) DO UPDATE SET value = '1'")
		return err
	}))

	upgrade := engine.SyncAll(ctx, nil)
	require.Zero(t, upgrade.Failed)
	require.Equal(t, sessionCount, upgrade.Synced)
	assert.GreaterOrEqual(t, engine.writer.PhaseStats.Batches.Load(), int64(1),
		"scoped upgrade should write via WriteSessionBatchContext")
	assert.Equal(t, int64(sessionCount), engine.writer.PhaseStats.BatchedWrites.Load(),
		"every upgraded session should be written in a batch")

	// Verify every session reached CurrentDataVersion and kept its message rowids.
	var staleRemaining int
	require.NoError(t, database.Reader().QueryRowContext(ctx,
		"SELECT count(*) FROM sessions WHERE data_version < ?", db.CurrentDataVersion(),
	).Scan(&staleRemaining))
	assert.Zero(t, staleRemaining)

	assert.Equal(t, rowidsBefore, readMessageRowIDs(),
		"in-place diff during scoped upgrade should preserve message rowids")
}

// TestSyncAllForceParseAfterCacheBatchesRemoteImport verifies that the forced
// full pass behind a first remote import commits its sessions together, not in
// several transactions per session.
func TestSyncAllForceParseAfterCacheBatchesRemoteImport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	claudeRoot := t.TempDir()
	projectDir := filepath.Join(claudeRoot, "-tmp-sample-proj")
	require.NoError(t, os.MkdirAll(projectDir, 0o700))

	const sessionCount = 4
	var wantIDs []string
	for i := range sessionCount {
		uuid := fmt.Sprintf("22222222-3333-4444-8555-%012d", i+1)
		body := testjsonl.JoinJSONL(
			testjsonl.ClaudeUserWithSessionIDJSON("Check the report", "2026-08-01T10:00:00Z", uuid),
			testjsonl.ClaudeAssistantJSON("Checked the report", "2026-08-01T10:00:01Z"),
		)
		require.NoError(t, os.WriteFile(filepath.Join(projectDir, uuid+".jsonl"), []byte(body), 0o600))
		wantIDs = append(wantIDs, "buildhost~"+uuid)
	}

	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
		},
		Machine:  "buildhost",
		IDPrefix: "buildhost~",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAllForceParseAfterCache(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, sessionCount, stats.Synced)
	assert.Equal(t, int64(1), engine.writer.PhaseStats.Batches.Load())
	assert.Equal(t, int64(sessionCount), engine.writer.PhaseStats.BatchedWrites.Load())

	for _, id := range wantIDs {
		messages, err := database.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, messages, 2, id)
		assert.Equal(t, "Check the report", messages[0].Content)
		assert.Equal(t, "Checked the report", messages[1].Content)
	}
}

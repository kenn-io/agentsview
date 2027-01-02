package archivedb_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

// Archives parsed before version 171 stored each record of a split response
// with only its own web searches. The scoped upgrade reparses Claude-format
// sources so every record carries the response's total.
func TestClaudeSplitResponseWebSearchUpgradeRestoresTotal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "project", "c0000000-0000-4000-8000-000000000169.jsonl")
	dbtest.WriteTestFile(t, path, []byte(splitResponseTranscript))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	first := engine.SyncAll(ctx, nil)
	engine.Close()
	require.Zero(t, first.Failed)
	var id string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE file_path = ?", path).Scan(&id))

	searches := func(d *archivedb.DB) map[string]int64 {
		t.Helper()
		messages, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		out := map[string]int64{}
		for _, m := range messages {
			if m.Role == "assistant" {
				out[m.SourceUUID] = gjson.GetBytes(m.TokenUsage, "server_tool_use.web_search_requests").Int()
			}
		}
		return out
	}
	require.Equal(t, map[string]int64{"a1": 5, "a2": 5}, searches(database))

	// Model version 170, which stored each record's own searches, without
	// changing the source fingerprint.
	const previous = 170
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		for uuid, count := range map[string]int{"a1": 2, "a2": 3} {
			if _, err := tx.ExecContext(ctx, `UPDATE messages
				SET token_usage = json_set(token_usage, '$.server_tool_use.web_search_requests', ?)
				WHERE session_id = ? AND source_uuid = ?`, count, id, uuid); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version = ? WHERE id = ?", previous, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", previous))
		return err
	}))
	require.Equal(t, map[string]int64{"a1": 2, "a2": 3}, searches(database))
	assert.ElementsMatch(t,
		[]parser.AgentType{
			parser.AgentClaude,
			parser.AgentCowork,
			parser.AgentQoder,
			parser.AgentIcodemate,
		},
		db.ScopedDataVersionProviders(previous, previous+1),
	)

	archivePath := database.Path()
	require.NoError(t, database.Close())
	needsResync, fullRebuild, _, err := db.ArchiveResyncState(ctx, archivePath)
	require.NoError(t, err)
	assert.True(t, needsResync)
	assert.False(t, fullRebuild)
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	assert.False(t, reopened.NeedsResync())
	upgraded := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Zero(t, upgraded.SyncAll(ctx, nil).Failed)

	assert.Equal(t, map[string]int64{"a1": 5, "a2": 5}, searches(reopened))
	var sessionID string
	require.NoError(t, reopened.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE file_path = ?", path).Scan(&sessionID))
	assert.Equal(t, id, sessionID, "the reparse keeps the session identity")
}

const splitResponseTranscript = `{"type":"user","uuid":"u1","sessionId":"c0000000-0000-4000-8000-000000000169","timestamp":"2026-07-30T10:00:00Z","message":{"role":"user","content":"find something"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-07-30T10:00:01Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s1","name":"WebSearch","input":{"query":"a"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}
{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-07-30T10:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"hits"}]},"toolUseResult":{"query":"a","searchCount":2}}
{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-07-30T10:00:05Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_s2","name":"WebSearch","input":{"query":"b"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}
{"type":"user","uuid":"u3","parentUuid":"a2","timestamp":"2026-07-30T10:00:08Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_s2","content":"hits"}]},"toolUseResult":{"query":"b","searchCount":3}}
`

func TestClaudeSplitResponseUpgradeKeepsSavedMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "project", "c0000000-0000-4000-8000-000000000169.jsonl")
	dbtest.WriteTestFile(t, path, []byte(splitResponseTranscript))
	gonePath := strings.Replace(path, "000000000169.jsonl", "000000000170.jsonl", 1)
	dbtest.WriteTestFile(t, gonePath, []byte(strings.ReplaceAll(splitResponseTranscript, "000000000169", "000000000170")))
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	engine := sync.NewEngine(ctx, database, cfg)
	first := engine.SyncAll(ctx, nil)
	engine.Close()
	require.Zero(t, first.Failed)
	var id, goneID string
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE file_path = ?", gonePath).Scan(&goneID))
	require.NoError(t, database.Reader().QueryRow(ctx, "SELECT id FROM sessions WHERE file_path = ?", path).Scan(&id))
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		// Mark the stored prompt instead of changing the transcript: even a
		// same-size rewrite with its mtime restored can invalidate freshness.
		if _, err := tx.ExecContext(ctx, "UPDATE messages SET content = 'saved prompt' WHERE session_id = ? AND ordinal = 0", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version = 289, total_output_tokens = 10 WHERE id IN (?, ?)", id, goneID); err != nil {
			return err
		}
		return db.WriteUserVersion(ctx, tx, 289)
	}))
	archivePath := database.Path()
	require.NoError(t, database.Close())
	require.NoError(t, os.Remove(gonePath))

	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	emitter := &syncfixture.Emitter{}
	cfg.Emitter = emitter
	upgraded := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	stats := upgraded.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, 2, stats.Synced)
	assert.Contains(t, emitter.Scopes(), "sessions")
	for _, sessionID := range []string{id, goneID} {
		session, err := reopened.GetSession(ctx, sessionID)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, 5, session.TotalOutputTokens, sessionID)
		wantVersion := db.DataVersion
		if sessionID == goneID && db.AgentDataVersion(parser.AgentClaude) > 291 {
			// A deleted transcript cannot be checked against later conditioned
			// Claude parser versions, so it remains at 291 until the file returns.
			wantVersion = 291
		}
		assert.Equal(t, wantVersion, reopened.GetSessionDataVersion(ctx, sessionID), sessionID)
	}
	messages, err := reopened.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Equal(t, "saved prompt", messages[0].Content)
}

func TestCorrectionFailureKeepsPending(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "gone", "project")
	for i := range 2 {
		dbtest.SeedMessages(t, d, db.Message{
			SessionID: "gone", Ordinal: i, Role: "assistant", ClaudeMessageID: "m", HasOutputTokens: true, OutputTokens: 5,
		})
	}
	_, err := d.Writer().Exec(ctx, `
		UPDATE sessions SET total_output_tokens = 10, data_version = 289 WHERE id = 'gone';
		INSERT INTO stats(key,value) VALUES('scoped_upgrade_pending',?);
		CREATE TRIGGER fail_correction BEFORE UPDATE OF total_output_tokens ON sessions
		BEGIN SELECT RAISE(ABORT, 'failed correction'); END`, db.DataVersion)
	require.NoError(t, err)
	engine := sync.NewEngine(ctx, d, sync.EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	assert.Equal(t, 1, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, 1, engine.LastSyncStats().Failed)
	pending, err := d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.True(t, pending)

	_, err = d.Writer().Exec(ctx, "DROP TRIGGER fail_correction")
	require.NoError(t, err)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	pending, err = d.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
	session, err := d.GetSession(ctx, "gone")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 5, session.TotalOutputTokens)
}

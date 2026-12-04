package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestIncrementalSync_CodexLateUsageParity(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229fb"
	const ts = "2024-01-01T10:01:00Z"
	reasoning := `{"timestamp":"2024-01-01T10:01:00Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]}}`
	notification := `<subagent_notification>{"agent_id":"child-orphan","status":{"completed":"Finished successfully"}}</subagent_notification>`
	count := func(input, output int) string { return testjsonl.CodexTokenCountJSON(ts, input, output, 1000) }
	reply := func(text string) string { return testjsonl.CodexMsgJSON("assistant", text, ts) }
	cases := []struct {
		name             string
		agent            parser.AgentType
		policy           config.ArchiveContent
		prefix, tail     []string
		incremental      bool
		fork, secondSync bool
	}{
		{"reasoning newest full", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(200, 20)}, true, false, false},
		{"usage no reply", parser.AgentCodex, config.ArchiveContentUsage, nil, []string{count(200, 20)}, true, false, false},
		{"reasoning newest usage", parser.AgentCodex, config.ArchiveContentUsage, []string{reply("first"), reasoning}, []string{count(200, 20)}, true, false, false},
		{"orphan before count", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), testjsonl.CodexMsgJSON("user", notification, ts)}, []string{testjsonl.CodexTurnContextJSON("gpt-5.4", ts), count(200, 20)}, true, false, false},
		{"usage model switch", parser.AgentCodex, config.ArchiveContentUsage, []string{reply("first"), reasoning}, []string{testjsonl.CodexTurnContextJSON("gpt-5.4", ts), reply("second"), count(100, 10), count(200, 20)}, true, false, false},
		{"reasoning and two counts", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(100, 10), count(200, 20)}, true, false, false},
		{"no reply and two counts", parser.AgentCodex, config.ArchiveContentFull, nil, []string{count(100, 10), count(200, 20)}, true, false, false},
		{"counts across syncs", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reply("second")}, []string{count(100, 10)}, true, false, true},
		{"fork", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(200, 20)}, false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			rows := []string{testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", ts), testjsonl.CodexTurnContextJSON("gpt-5.5", ts), testjsonl.CodexMsgJSON("user", "question", ts)}
			if tc.fork {
				rows[0] = testjsonl.CodexForkedSessionMetaJSON(uuid, "019eb791-cf7d-75c1-8439-9ed74c1229fa", "/workspace/project-a", "codex_cli_rs", ts)
			}
			prefix := testjsonl.JoinJSONL(append(rows, tc.prefix...)...)
			tail := testjsonl.JoinJSONL(tc.tail...)
			require.NoError(t, os.WriteFile(path, []byte(prefix), 0o600))
			incrementalDB := dbtest.OpenTestDB(t)
			incremental := sync.NewEngine(t.Context(), incrementalDB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", ArchiveContent: tc.policy})
			t.Cleanup(incremental.Close)
			require.Equal(t, 1, incremental.SyncAll(t.Context(), nil).Synced)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.WriteString(tail)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			incremental.SyncPathsContext(t.Context(), []string{path})
			id := string(tc.agent) + ":" + uuid
			got, err := incrementalDB.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tc.incremental, got.LastWriteIncremental)
			if tc.secondSync {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
				require.NoError(t, err)
				_, err = f.WriteString(testjsonl.JoinJSONL(count(200, 20)))
				require.NoError(t, err)
				require.NoError(t, f.Close())
				incremental.SyncPathsContext(t.Context(), []string{path})
				got, err = incrementalDB.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.True(t, got.LastWriteIncremental)
			}
			fullDB := dbtest.OpenTestDB(t)
			full := sync.NewEngine(t.Context(), fullDB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", ArchiveContent: tc.policy})
			t.Cleanup(full.Close)
			require.Equal(t, 1, full.SyncAll(t.Context(), nil).Synced)
			want, err := fullDB.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, want)
			assert.Equal(t, want.TotalOutputTokens, got.TotalOutputTokens)
			assert.Equal(t, want.PeakContextTokens, got.PeakContextTokens)
			gotMessages := fetchMessages(t, incrementalDB, id)
			wantMessages := fetchMessages(t, fullDB, id)
			require.Len(t, gotMessages, len(wantMessages))
			for i := range gotMessages {
				assert.Equal(t, wantMessages[i].Role, gotMessages[i].Role)
				assert.Equal(t, wantMessages[i].SourceSubtype, gotMessages[i].SourceSubtype)
				// Orphan tool results are flushed at different times in full and incremental reads.
				if wantMessages[i].Role != "user" || wantMessages[i].SourceSubtype != "tool_result" {
					assert.Equal(t, wantMessages[i].Model, gotMessages[i].Model)
				}
				assert.Equal(t, wantMessages[i].TokenUsage, gotMessages[i].TokenUsage)
				assert.Equal(t, wantMessages[i].OutputTokens, gotMessages[i].OutputTokens)
				assert.Equal(t, wantMessages[i].ContextTokens, gotMessages[i].ContextTokens)
				assert.Equal(t, wantMessages[i].ReasoningEffort, gotMessages[i].ReasoningEffort)
				assert.Equal(t, wantMessages[i].ProviderID, gotMessages[i].ProviderID)
				assert.Equal(t, wantMessages[i].IsSystem, gotMessages[i].IsSystem)
			}
		})
	}
}

func TestCodexUsageScopedReparsePreservesIdentity(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229fc"
	const ts = "2024-01-01T10:00:00Z"
	root := t.TempDir()
	path := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", ts),
		testjsonl.CodexTurnContextJSON("gpt-5.5", ts),
		testjsonl.CodexMsgJSON("user", "question", ts),
		`{"timestamp":"2024-01-01T10:00:00Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]}}`,
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenWithArchiveContent(t.Context(), dbPath, config.ArchiveContentUsage)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", ArchiveContent: config.ArchiveContentUsage}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	id := "codex:" + uuid
	before, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE messages SET has_thinking = 0 WHERE session_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = ? AND role = 'user'`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 203 WHERE id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `PRAGMA user_version = 203`)
		return err
	}))
	engine.Close()
	require.NoError(t, database.Close())
	database, err = db.OpenWithArchiveContent(t.Context(), dbPath, config.ArchiveContentUsage)
	require.NoError(t, err)
	require.Equal(t, 203, database.GetSessionDataVersion(t.Context(), id))
	info, found := database.GetSessionForIncremental(t.Context(), path, "codex")
	require.True(t, found)
	assert.False(t, info.UsageTargetsExact)
	engine = sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	after, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, before.ID, after.ID)
	assert.Equal(t, before.FilePath, after.FilePath)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), id))
	info, found = database.GetSessionForIncremental(t.Context(), path, "codex")
	require.True(t, found)
	assert.True(t, info.UsageTargetsExact)
	require.NotNil(t, info.NewestReasoningUsageOrdinal)
	messages := fetchMessages(t, database, id)
	require.Len(t, messages, 2)
	assert.True(t, messages[1].HasThinking)
	assert.Empty(t, messages[1].ThinkingText)
}

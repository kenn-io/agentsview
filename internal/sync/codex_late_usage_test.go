package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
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
		{"patch event before late usage only archive", parser.AgentCodex, config.ArchiveContentUsage, []string{`{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"exec","name":"exec","input":"script"}}`, `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"patch","status":"completed","changes":{"a.go":{"type":"add","content":"a"}}}}}`}, []string{testjsonl.CodexFunctionCallOutputJSON("exec", "done", ts), count(200, 20)}, true, false, false},
		{"reasoning newest full", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(200, 20)}, true, false, false},
		{"reasoning newest usage", parser.AgentCodex, config.ArchiveContentUsage, []string{reply("first"), reasoning}, []string{count(200, 20)}, true, false, false},
		{"orphan before count", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), testjsonl.CodexMsgJSON("user", notification, ts)}, []string{count(200, 20)}, true, false, false},
		{"reasoning and two counts", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(100, 10), count(200, 20)}, true, false, false},
		{"no reply and two counts", parser.AgentCodex, config.ArchiveContentUsage, nil, []string{count(100, 10), count(200, 20)}, true, false, false},
		{"counts across syncs", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reply("second")}, []string{count(100, 10)}, true, false, true},
		{"two pending replies", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning, reply("second")}, []string{count(100, 10), count(200, 20)}, true, false, false},
		{"no earlier pending reply", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first")}, []string{count(100, 10), count(200, 20)}, true, false, false},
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
				const parent = "019eb791-cf7d-75c1-8439-9ed74c1229fa"
				rows[0] = testjsonl.CodexForkedSessionMetaJSON(uuid, parent, "/workspace/project-a", "codex_cli_rs", ts)
				parentPath := filepath.Join(filepath.Dir(path), "rollout-2024-01-01T09-00-00-"+parent+".jsonl")
				parentRows := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(parent, "/workspace/project-a", "codex_cli_rs", ts), testjsonl.CodexMsgJSON("user", "parent question", ts))
				require.NoError(t, os.WriteFile(parentPath, []byte(parentRows), 0o600))
			}
			prefix := testjsonl.JoinJSONL(append(rows, tc.prefix...)...)
			tail := testjsonl.JoinJSONL(tc.tail...)
			require.NoError(t, os.WriteFile(path, []byte(prefix), 0o600))
			incrementalDB := dbtest.OpenTestDB(t)
			incremental := sync.NewEngine(t.Context(), incrementalDB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", ArchiveContent: tc.policy})
			t.Cleanup(incremental.Close)
			initial := incremental.SyncAll(t.Context(), nil)
			require.Zero(t, initial.Failed)
			if tc.fork {
				require.Equal(t, 2, initial.Synced)
				parent, err := incrementalDB.GetSession(t.Context(), "codex:019eb791-cf7d-75c1-8439-9ed74c1229fa")
				require.NoError(t, err)
				require.NotNil(t, parent)
			} else {
				require.Equal(t, 1, initial.Synced)
			}
			id := string(tc.agent) + ":" + uuid
			require.Equal(t, db.CurrentDataVersion(), incrementalDB.GetSessionDataVersion(t.Context(), id))
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.WriteString(tail)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			incremental.SyncPathsContext(t.Context(), []string{path})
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
			fullResult := full.SyncAll(t.Context(), nil)
			require.Zero(t, fullResult.Failed)
			if tc.fork {
				require.Equal(t, 2, fullResult.Synced)
			} else {
				require.Equal(t, 1, fullResult.Synced)
			}
			want, err := fullDB.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, want)
			assert.Equal(t, want.TotalOutputTokens, got.TotalOutputTokens)
			assert.Equal(t, want.PeakContextTokens, got.PeakContextTokens)
			gotMessages := syncenv.FetchMessages(t, incrementalDB, id)
			wantMessages := syncenv.FetchMessages(t, fullDB, id)
			require.Len(t, gotMessages, len(wantMessages))
			for i := range gotMessages {
				assert.Equal(t, wantMessages[i].Role, gotMessages[i].Role)
				assert.Equal(t, wantMessages[i].SourceSubtype, gotMessages[i].SourceSubtype)
				assert.Equal(t, wantMessages[i].Model, gotMessages[i].Model)
				assert.Equal(t, wantMessages[i].TokenUsage, gotMessages[i].TokenUsage)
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
	database, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), dbPath, config.ArchiveContentUsage))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentTraeX: {root}}, Machine: "local", ArchiveContent: config.ArchiveContentUsage}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	id := "traex:" + uuid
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
	database, err = archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), dbPath, config.ArchiveContentUsage))
	require.NoError(t, err)
	info, found := database.GetSessionForIncremental(t.Context(), path, "traex")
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
	info, found = database.GetSessionForIncremental(t.Context(), path, "traex")
	require.True(t, found)
	assert.True(t, info.UsageTargetsExact)
	require.NotNil(t, info.NewestReasoningUsageOrdinal)
	messages := syncenv.FetchMessages(t, database, id)
	require.Len(t, messages, 2)
	assert.True(t, messages[1].HasThinking)
	assert.Empty(t, messages[1].ThinkingText)
}

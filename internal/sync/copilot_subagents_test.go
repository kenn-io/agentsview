package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

func TestCopilotSubagentUpgradePreservesArchive(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "subagents.jsonl")
	content, err := os.ReadFile("../parser/testdata/data-version-corpus/copilot/session-state/subagents.jsonl")
	require.NoError(t, err)
	dbtest.WriteTestFile(t, path, content)
	provider, ok := parser.NewProvider(parser.AgentCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	archive := dbtest.OpenTestDB(t)
	const parentID = "copilot:subagents"
	const previous = 215
	// The previous parser stored child messages in the parent, with this
	// same source fingerprint. No source edit should be needed to split it.
	require.NoError(t, archive.UpsertSessionWithMessages(t.Context(), db.Session{
		ID: parentID, Agent: "copilot", Project: "unknown", Machine: "local",
		FilePath: &path, FileHash: &fingerprint.Hash, FileSize: &fingerprint.Size, FileMtime: &fingerprint.MTimeNS,
		MessageCount: 2, UserMessageCount: 1,
	}, []db.Message{
		{SessionID: parentID, Ordinal: 0, Role: "user", Content: "Review the example module."},
		{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "The module exports one function."},
	}))
	missingPath := filepath.Join(root, "session-state", "missing.jsonl")
	for _, session := range []db.Session{
		{ID: "copilot:missing", Agent: "copilot", Project: "unknown", Machine: "local", FilePath: &missingPath},
		{ID: "unaffected", Agent: "claude", Project: "unknown", Machine: "local"},
	} {
		require.NoError(t, archive.UpsertSessionWithMessages(t.Context(), session, []db.Message{
			{SessionID: session.ID, Ordinal: 0, Role: "user", Content: "Retain this archived conversation."},
		}))
		require.NoError(t, archive.SetSessionDataVersion(t.Context(), session.ID, previous))
	}
	name := "Saved review"
	require.NoError(t, archive.RenameSession(t.Context(), parentID, &name))
	_, err = archive.StarSession(t.Context(), parentID)
	require.NoError(t, err)
	require.NoError(t, archive.SetSessionDataVersion(t.Context(), parentID, previous))
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", previous))
		return err
	}))
	dbPath := archive.Path()
	require.NoError(t, archive.Close())
	archive, err = db.OpenIsolated(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	assert.False(t, archive.NeedsResync(), "this upgrade must not rebuild the archive")
	assert.Equal(t, previous, archive.GetSessionDataVersion(t.Context(), parentID))
	assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), "unaffected"))
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	parent, err := archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, &path, parent.FilePath)
	assert.Equal(t, &name, parent.DisplayName)
	assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), parentID))
	children, err := archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	assert.Equal(t, []string{"copilot:subagents:agent:child-a", "copilot:subagents:agent:child-b"}, []string{children[0].ID, children[1].ID})
	for id, want := range map[string]int{parentID: 10, children[0].ID: 7, children[1].ID: 3} {
		usage, err := archive.GetSessionUsage(t.Context(), id, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.Equal(t, want, usage.TotalOutputTokens)
	}
	messages, err := archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "The review is complete.", messages[2].Content)
	assert.Equal(t, children[0].ID, messages[1].ToolCalls[0].SubagentSessionID)
	retained, err := archive.GetAllMessages(t.Context(), "copilot:missing")
	require.NoError(t, err)
	require.Len(t, retained, 1)
	assert.Equal(t, "Retain this archived conversation.", retained[0].Content)
	assert.Equal(t, previous, archive.GetSessionDataVersion(t.Context(), "copilot:missing"))
	starred, err := archive.ListSessions(t.Context(), db.SessionFilter{Starred: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, starred.Sessions, 1)
	assert.Equal(t, parentID, starred.Sessions[0].ID)
	assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced, "unchanged multi-session sources stay fresh")
}

func TestCopilotSubagentStoreRefresh(t *testing.T) {
	root := t.TempDir()
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
model TEXT,input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,
cache_write_tokens INTEGER,reasoning_tokens INTEGER,created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id,id);
INSERT INTO sessions VALUES('one'),('two');
INSERT INTO assistant_usage_events VALUES
(1,'one',NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:02Z'),
(2,'one','child','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z'),
(3,'two','child','gpt-5.4',100,4,0,0,0,'2026-11-01T10:00:03Z');`)
	require.NoError(t, err)
	for _, id := range []string{"one", "two"} {
		dbtest.WriteTestFile(t, filepath.Join(root, "session-state", id, "events.jsonl"), fmt.Appendf(nil,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":%q}}
{"type":"user.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Review module"}}
{"type":"subagent.started","agentId":"child","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"spawn","agentName":"explore"}}
`, id))
	}
	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	beforeBytes := parser.CopilotTranscriptBytesRead()
	_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events VALUES
(4,'one','child','gpt-5.4',100,5,0,0,0,'2026-11-01T10:00:04Z');`)
	require.NoError(t, err)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{storePath + "-wal"}))
	assert.Equal(t, beforeBytes, parser.CopilotTranscriptBytesRead(), "store-only updates reuse unchanged transcript fingerprints")
	for id, want := range map[string]int{"copilot:one": 2, "copilot:one:agent:child": 8, "copilot:two:agent:child": 4} {
		usage, err := archive.GetSessionUsage(t.Context(), id, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.Equal(t, want, usage.TotalOutputTokens)
	}
	for _, id := range []string{"copilot:one", "copilot:two"} {
		children, err := archive.GetChildSessions(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, children, 1)
		assert.Equal(t, id+":agent:child", children[0].ID, "agent IDs are scoped to their source session")
	}
}

func TestCopilotSubagentInterruptedImportRecoversUnchangedSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		syncSingle bool
	}{
		{name: "batch sync"},
		{name: "single session sync", syncSingle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "session-state", "subagents.jsonl")
			content, err := os.ReadFile("../parser/testdata/data-version-corpus/copilot/session-state/subagents.jsonl")
			require.NoError(t, err)
			dbtest.WriteTestFile(t, path, content)

			archive := dbtest.OpenTestDB(t)
			raw, err := sql.Open("sqlite3", archive.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })

			const (
				parentID = "copilot:subagents"
				childAID = "copilot:subagents:agent:child-a"
				childBID = "copilot:subagents:agent:child-b"
			)
			_, err = raw.ExecContext(t.Context(), `
				CREATE TRIGGER fail_copilot_child_b
				BEFORE INSERT ON sessions
				WHEN NEW.id = 'copilot:subagents:agent:child-b'
				BEGIN
					SELECT RAISE(FAIL, 'injected Copilot child write failure');
				END;
			`)
			require.NoError(t, err)

			engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			if tc.syncSingle {
				require.Error(t, engine.SyncSingleSession(parentID))
			} else {
				stats := engine.SyncAll(t.Context(), nil)
				assert.Equal(t, 2, stats.Synced, "parent and child-a commit before child-b fails")
				assert.Equal(t, 1, stats.Failed)
			}

			parent, err := archive.GetSession(t.Context(), parentID)
			require.NoError(t, err)
			require.NotNil(t, parent)
			assert.Less(t, parent.DataVersion, db.CurrentDataVersion(),
				"parent must stay retryable until every child commits")

			childA, err := archive.GetSession(t.Context(), childAID)
			require.NoError(t, err)
			require.NotNil(t, childA)
			assert.Less(t, childA.DataVersion, db.CurrentDataVersion(),
				"committed child must stay retryable until every sibling commits")

			childB, err := archive.GetSession(t.Context(), childBID)
			require.NoError(t, err)
			assert.Nil(t, childB)

			_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_copilot_child_b`)
			require.NoError(t, err)

			restarted := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
				Machine:   "local",
			})
			t.Cleanup(restarted.Close)

			if tc.syncSingle {
				require.NoError(t, restarted.SyncSingleSession(parentID))
			} else {
				retry := restarted.SyncAll(t.Context(), nil)
				assert.Equal(t, 3, retry.Synced)
				assert.Zero(t, retry.Failed)
			}

			for _, id := range []string{parentID, childAID, childBID} {
				assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), id))
			}
			children, err := archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, children, 2)
			assert.Zero(t, restarted.SyncAll(t.Context(), nil).Synced, "unchanged recovered source must stay fresh")
		})
	}
}

func TestCopilotSubagentLateConfirmationAndMixedAnalytics(t *testing.T) {
	t.Run("late agentId confirmation keeps one child identity across resumes", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "session-state", "late", "events.jsonl")
		initial := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"late"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}`,
			`{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"spawn","agentName":"explore","agentDisplayName":"module-explorer","model":"gpt-5.4"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn","content":"First answer","model":"gpt-5.4","outputTokens":3}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(initial))

		archive := dbtest.OpenTestDB(t)
		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		const (
			parentID = "copilot:late"
			childID  = "copilot:late:agent:child-a"
		)

		// Before any agentId is observed, no synthetic child session is created.
		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
		children, err := archive.GetChildSessions(t.Context(), parentID)
		require.NoError(t, err)
		assert.Empty(t, children)

		// Once agentId arrives, the child splits under child-a and keeps its identity on resume.
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(strings.Join([]string{
			`{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn","agentName":"explore"}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"toolCallId":"spawn-2"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:06Z","data":{"parentToolCallId":"spawn-2","content":"Resumed answer","outputTokens":4}}`,
		}, "\n") + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
		children, err = archive.GetChildSessions(t.Context(), parentID)
		require.NoError(t, err)
		require.Len(t, children, 1)
		assert.Equal(t, childID, children[0].ID)

		child, err := archive.GetSessionFull(t.Context(), childID)
		require.NoError(t, err)
		require.NotNil(t, child)
		require.NotNil(t, child.SessionName)
		assert.Equal(t, "module-explorer", *child.SessionName)
		assert.Equal(t, "explore", child.AgentLabel)

		childMsgs, err := archive.GetAllMessages(t.Context(), childID)
		require.NoError(t, err)
		require.Len(t, childMsgs, 2)
		assert.Equal(t, "gpt-5.4", childMsgs[1].Model)

		childUsage, err := archive.GetSessionUsage(t.Context(), childID, true)
		require.NoError(t, err)
		require.NotNil(t, childUsage)
		assert.Equal(t, 7, childUsage.TotalOutputTokens)
	})

	t.Run("mixed identified and unidentified children keep exact daily analytics", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "session-state", "mixed", "events.jsonl")
		transcript := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"mixed"}}`,
			`{"type":"session.model_change","timestamp":"2026-11-01T10:00:00Z","data":{"newModel":"gpt-5.4"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","outputTokens":40,"toolRequests":[{"name":"task","toolCallId":"call-a"},{"name":"task","toolCallId":"call-u"}]}}`,
			`{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","agentId":"child-a","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","agentId":"child-a","data":{"parentToolCallId":"call-a","content":"Identified child","outputTokens":50}}`,
			`{"type":"subagent.started","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"call-u","agentName":"helper","model":"claude-haiku-4.5"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"call-u","content":"Unidentified child","outputTokens":30}}`,
			`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:06Z","data":{"totalNanoAiu":15000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":40}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":50}},"claude-haiku-4.5":{"usage":{"inputTokens":150,"outputTokens":30}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":40}}}}}}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))

		archive := dbtest.OpenTestDB(t)
		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
			From:     "2026-11-01",
			To:       "2026-11-01",
			Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 200, daily.Totals.InputTokens)
		assert.Equal(t, 120, daily.Totals.OutputTokens)

		require.Len(t, daily.Daily, 1)
		byModel := make(map[string]int, len(daily.Daily[0].ModelBreakdowns))
		for _, b := range daily.Daily[0].ModelBreakdowns {
			byModel[b.ModelName] = b.OutputTokens
		}
		assert.Equal(t, map[string]int{
			"gpt-5.4":           40,
			"claude-haiku-4-5":  30,
			"claude-sonnet-4-6": 50,
		}, byModel)

		total, err := archive.GetSessionUsageTotal(t.Context(), "copilot:mixed")
		require.NoError(t, err)
		require.NotNil(t, total)
		assert.Equal(t, parser.SubagentScopeIncluded, total.SubagentScope)
		assert.Len(t, total.Models, 3)
	})
}

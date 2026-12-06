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
	const previous = 208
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
				err := engine.SyncSingleSession(parentID)
				require.Error(t, err)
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

			// A restarted engine seeing the unchanged source must recover
			// the missing child and promote all members together.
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
				assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), id),
					"session %s should reach current data version once complete", id)
			}
			children, err := archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, children, 2)
			assert.Equal(t, []string{childAID, childBID}, []string{children[0].ID, children[1].ID})
			for id, want := range map[string]int{parentID: 10, childAID: 7, childBID: 3} {
				usage, err := archive.GetSessionUsage(t.Context(), id, true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, want, usage.TotalOutputTokens)
			}

			assert.Zero(t, restarted.SyncAll(t.Context(), nil).Synced,
				"unchanged recovered source must stay fresh")
		})
	}
}

func TestCopilotSubagentInterruptedUpgradeRecoversUnchangedSource(t *testing.T) {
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
	const (
		parentID = "copilot:subagents"
		childAID = "copilot:subagents:agent:child-a"
		childBID = "copilot:subagents:agent:child-b"
		previous = 208
	)
	require.NoError(t, archive.UpsertSessionWithMessages(t.Context(), db.Session{
		ID: parentID, Agent: "copilot", Project: "unknown", Machine: "local",
		FilePath: &path, FileHash: &fingerprint.Hash, FileSize: &fingerprint.Size, FileMtime: &fingerprint.MTimeNS,
		MessageCount: 2, UserMessageCount: 1,
	}, []db.Message{
		{SessionID: parentID, Ordinal: 0, Role: "user", Content: "Review the example module."},
		{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "The module exports one function."},
	}))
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
	require.Equal(t, previous, archive.GetSessionDataVersion(t.Context(), parentID))

	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_copilot_upgrade_child_b
		BEFORE INSERT ON sessions
		WHEN NEW.id = 'copilot:subagents:agent:child-b'
		BEGIN
			SELECT RAISE(FAIL, 'injected upgrade interruption');
		END;
	`)
	require.NoError(t, err)

	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	failed := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, failed.Synced)
	assert.Equal(t, 1, failed.Failed)
	assert.Less(t, archive.GetSessionDataVersion(t.Context(), parentID), db.CurrentDataVersion(),
		"interrupted 209 upgrade must leave parent below current data version")
	childB, err := archive.GetSession(t.Context(), childBID)
	require.NoError(t, err)
	assert.Nil(t, childB)

	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_copilot_upgrade_child_b`)
	require.NoError(t, err)

	restarted := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
		Machine:   "local",
	})
	t.Cleanup(restarted.Close)
	recovered := restarted.SyncAll(t.Context(), nil)
	assert.Equal(t, 3, recovered.Synced)
	assert.Zero(t, recovered.Failed)

	parent, err := archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, &name, parent.DisplayName)
	assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), parentID))
	children, err := archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	assert.Equal(t, []string{childAID, childBID}, []string{children[0].ID, children[1].ID})
	childBMessages, err := archive.GetAllMessages(t.Context(), childBID)
	require.NoError(t, err)
	require.Len(t, childBMessages, 2)
	assert.Equal(t, "No issues found.", childBMessages[1].Content)
	starred, err := archive.ListSessions(t.Context(), db.SessionFilter{Starred: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, starred.Sessions, 1)
	assert.Equal(t, parentID, starred.Sessions[0].ID)
	assert.Zero(t, restarted.SyncAll(t.Context(), nil).Synced)
}

func TestCopilotSubagentLateConfirmationPreservesIdentityAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		withStart        bool
		initialStoreRows string
		confirmStoreRows string
		confirmLines     string
		wantChildOutput  int
		wantChildMsgs    int
	}{
		{
			name:             "idless start confirmed later by store",
			withStart:        true,
			initialStoreRows: `(1,'late',NULL,NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:01Z')`,
			confirmStoreRows: `(2,'late','child-a','spawn','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z'),(3,'late','child-a',NULL,'gpt-5.4',100,4,0,0,0,'2026-11-01T10:00:04Z')`,
			confirmLines:     `{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"content":"Follow-up answer","model":"gpt-5.4","outputTokens":4}}` + "\n",
			wantChildOutput:  7,
			wantChildMsgs:    2,
		},
		{
			name:            "idless start confirmed later by transcript completion",
			withStart:       true,
			confirmLines:    `{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn","agentName":"explore"}}` + "\n" + `{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"content":"Follow-up answer","model":"gpt-5.4","outputTokens":4}}` + "\n",
			wantChildOutput: 7,
			wantChildMsgs:   2,
		},
		{
			name:             "store parent-tool row confirmed later by agent_id row",
			withStart:        false,
			initialStoreRows: `(1,'late',NULL,NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:01Z'),(2,'late',NULL,'spawn','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z')`,
			confirmStoreRows: `(3,'late','child-a','spawn','gpt-5.4',100,5,0,0,0,'2026-11-01T10:00:04Z')`,
			wantChildOutput:  8,
			wantChildMsgs:    1,
		},
		{
			name:             "store parent-tool row without start confirmed later by transcript agentId",
			withStart:        false,
			initialStoreRows: `(1,'late',NULL,NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:01Z'),(2,'late',NULL,'spawn','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z')`,
			confirmLines:     `{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn","agentName":"explore"}}` + "\n" + `{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"spawn","content":"Follow-up answer","model":"gpt-5.4","outputTokens":4}}` + "\n",
			wantChildOutput:  7,
			wantChildMsgs:    2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			storePath := filepath.Join(root, "session-store.db")
			var store *sql.DB
			if tc.initialStoreRows != "" || tc.confirmStoreRows != "" {
				var err error
				store, err = sql.Open("sqlite3", storePath)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('late');`)
				require.NoError(t, err)
				if tc.initialStoreRows != "" {
					_, err = store.ExecContext(t.Context(),
						`INSERT INTO assistant_usage_events VALUES `+tc.initialStoreRows)
					require.NoError(t, err)
				}
			}

			path := filepath.Join(root, "session-state", "late", "events.jsonl")
			initial := `{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"late"}}` + "\n" +
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}` + "\n"
			if tc.withStart {
				initial += `{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"spawn","agentName":"explore","agentDisplayName":"module-explorer","model":"gpt-5.4"}}` + "\n"
			}
			initial += `{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn","content":"First answer","model":"gpt-5.4","outputTokens":3}}` + "\n"
			dbtest.WriteTestFile(t, path, []byte(initial))

			archive := dbtest.OpenTestDB(t)
			engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			first := engine.SyncAll(t.Context(), nil)
			require.Zero(t, first.Failed)

			const (
				parentID = "copilot:late"
				childID  = "copilot:late:agent:tool-spawn"
			)
			children, err := archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, children, 1)
			assert.Equal(t, childID, children[0].ID)

			// Record user curation on the child before confirmation arrives.
			customName := "Kept child note"
			require.NoError(t, archive.RenameSession(t.Context(), childID, &customName))
			_, err = archive.StarSession(t.Context(), childID)
			require.NoError(t, err)

			if tc.confirmStoreRows != "" {
				_, err = store.ExecContext(t.Context(),
					`INSERT INTO assistant_usage_events VALUES `+tc.confirmStoreRows)
				require.NoError(t, err)
			}
			if tc.confirmLines != "" {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(tc.confirmLines)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}

			second := engine.SyncAll(t.Context(), nil)
			require.Zero(t, second.Failed)

			children, err = archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, children, 1, "late agent confirmation must not create a duplicate child")
			assert.Equal(t, childID, children[0].ID)

			child, err := archive.GetSessionFull(t.Context(), childID)
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, &customName, child.DisplayName, "user rename must survive confirmation")

			starred, err := archive.ListStarredSessionIDs(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []string{childID}, starred, "user star must survive confirmation")

			parentMsgs, err := archive.GetAllMessages(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, parentMsgs, 1)
			require.Len(t, parentMsgs[0].ToolCalls, 1)
			assert.Equal(t, childID, parentMsgs[0].ToolCalls[0].SubagentSessionID)

			childMsgs, err := archive.GetAllMessages(t.Context(), childID)
			require.NoError(t, err)
			require.Len(t, childMsgs, tc.wantChildMsgs)
			assert.Equal(t, "First answer", childMsgs[0].Content)

			parentUsage, err := archive.GetSessionUsage(t.Context(), parentID, true)
			require.NoError(t, err)
			require.NotNil(t, parentUsage)
			assert.Equal(t, 2, parentUsage.TotalOutputTokens)

			childUsage, err := archive.GetSessionUsage(t.Context(), childID, true)
			require.NoError(t, err)
			require.NotNil(t, childUsage)
			assert.Equal(t, tc.wantChildOutput, childUsage.TotalOutputTokens)
		})
	}
}

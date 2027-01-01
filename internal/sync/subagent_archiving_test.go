package sync_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func writeSubagentFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestSyncSubagentArchiving_Cline(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessDir := filepath.Join(root, "data", "sessions", "task-main")

	writeSubagentFixtureFile(t, filepath.Join(sessDir, "task-main.json"), `{
		"id": "task-main",
		"title": "Main task",
		"cwd": "/workspace/demo",
		"createdAt": "2026-06-01T10:00:00Z",
		"updatedAt": "2026-06-01T10:01:00Z"
	}`)
	writeSubagentFixtureFile(t, filepath.Join(sessDir, "task-main.messages.json"), `{
		"messages": [
			{"id": "u1", "role": "user", "content": [{"type": "text", "text": "Audit auth"}], "ts": 1780308000000},
			{"id": "a1", "role": "assistant", "content": [{"type": "text", "text": "Delegating audit."}], "ts": 1780308005000, "model": "claude-sonnet-4-5", "metrics": {"inputTokens": 100, "outputTokens": 25}}
		]
	}`)
	writeSubagentFixtureFile(t, filepath.Join(sessDir, "agent_1234abcd.messages.json"), `{
		"messages": [
			{"id": "su1", "role": "user", "content": [{"type": "text", "text": "Check token verification"}], "ts": 1780308010000},
			{"id": "sa1", "role": "assistant", "content": [{"type": "text", "text": "Token verification is safe."}], "ts": 1780308020000, "model": "claude-sonnet-4-5", "metrics": {"inputTokens": 300, "outputTokens": 80}}
		]
	}`)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "cline:task-main")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, 25, parent.TotalOutputTokens)

	sub, err := testDB.GetSession(t.Context(), "cline:task-main__subagent__agent_1234abcd")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "cline:task-main", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)
	assert.Equal(t, 80, sub.TotalOutputTokens)

	msgs, err := testDB.GetMessages(t.Context(), sub.ID, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Contains(t, msgs[1].Content, "Token verification is safe.")
}

func TestSyncSubagentArchiving_Zed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "threads", "threads.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Exec(`CREATE TABLE threads (
		id TEXT PRIMARY KEY,
		summary TEXT,
		updated_at TEXT,
		data_type TEXT,
		data BLOB,
		parent_id TEXT,
		folder_paths TEXT,
		folder_paths_order TEXT,
		created_at TEXT
	)`)
	require.NoError(t, err)

	insertThread := func(id, summary, parentID, prompt, reply string, outTokens int) {
		payload, err := json.Marshal(map[string]any{
			"version": "0.3.0",
			"title":   summary,
			"messages": []any{
				map[string]any{"User": map[string]any{"id": "u1", "content": []any{map[string]any{"Text": prompt}}}},
				map[string]any{"Agent": map[string]any{"content": []any{map[string]any{"Text": reply}}}},
			},
			"model": map[string]any{"provider": "anthropic", "model": "claude-sonnet-4-5"},
			"request_token_usage": map[string]any{
				"0": map[string]any{"input_tokens": 100, "output_tokens": outTokens},
			},
		})
		require.NoError(t, err)
		var p any
		if parentID != "" {
			p = parentID
		}
		_, err = conn.Exec(
			`INSERT INTO threads (id, summary, updated_at, data_type, data, parent_id, folder_paths, folder_paths_order, created_at) VALUES (?, ?, '2026-06-01T10:00:00Z', 'json', ?, ?, '/workspace/zed-app', '0', '2026-06-01T09:59:00Z')`,
			id, summary, payload, p,
		)
		require.NoError(t, err)
	}
	insertThread("parent-1", "Main thread", "", "Refactor routes", "Spawning helper.", 30)
	insertThread("child-1", "Route helper", "parent-1", "Check route handlers", "All handlers validated.", 110)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "zed:parent-1")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, 30, parent.TotalOutputTokens)

	child, err := testDB.GetSession(t.Context(), "zed:child-1")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "zed:parent-1", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)
	assert.Equal(t, 110, child.TotalOutputTokens)
}

func TestSyncSubagentArchiving_GrokAgentMessage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessDir := filepath.Join(root, "%2Fworkspace%2Fgrok-demo", "019f7000-0000-7000-8000-000000000001")
	writeSubagentFixtureFile(t, filepath.Join(sessDir, "summary.json"), `{
		"id": "019f7000-0000-7000-8000-000000000001",
		"title": "Agent message test",
		"created_at": "2026-06-01T10:00:00Z",
		"updated_at": "2026-06-01T10:01:00Z",
		"working_directory": "/workspace/grok-demo"
	}`)
	writeSubagentFixtureFile(t, filepath.Join(sessDir, "chat_history.jsonl"),
		`{"type":"user","content":[{"type":"text","text":"Ask worker to inspect logs"}],"prompt_index":0}`+"\n"+
			`{"type":"assistant","content":"Waiting for worker.","model_id":"grok-4.5"}`+"\n"+
			`{"type":"user","content":[{"type":"text","text":"Worker found 3 warnings in auth.log"}],"synthetic_reason":"agent_message"}`+"\n"+
			`{"type":"assistant","content":"Summarized worker report.","model_id":"grok-4.5"}`+"\n",
	)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	sess, err := testDB.GetSession(t.Context(), "grok:019f7000-0000-7000-8000-000000000001")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.UserMessageCount)
	require.NotNil(t, sess.FirstMessage)
	assert.Equal(t, "Ask worker to inspect logs", *sess.FirstMessage)

	msgs, err := testDB.GetMessages(t.Context(), sess.ID, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.True(t, msgs[2].IsSystem)
	assert.Equal(t, "agent_message", msgs[2].SourceSubtype)
	assert.Contains(t, msgs[2].Content, "Worker found 3 warnings in auth.log")
}

func TestSyncSubagentArchiving_Vibe(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentDir := filepath.Join(root, "session_20260613_120000_parent01")
	subDir := filepath.Join(parentDir, "agents", "subagent_worker01")

	writeSubagentFixtureFile(t, filepath.Join(parentDir, "meta.json"), `{
		"session_id": "vibe-parent-01",
		"start_time": "2026-06-13T12:00:00Z",
		"end_time": "2026-06-13T12:01:00Z",
		"model": "mistral-medium-3.5",
		"environment": {"working_directory": "/workspace/vibe-app"},
		"stats": {"steps": 2, "session_prompt_tokens": 100, "session_completion_tokens": 40}
	}`)
	writeSubagentFixtureFile(t, filepath.Join(parentDir, "messages.jsonl"),
		`{"role":"user","content":"Check tests","message_id":"m1"}`+"\n"+
			`{"role":"assistant","content":"Running worker.","message_id":"m2"}`+"\n",
	)
	writeSubagentFixtureFile(t, filepath.Join(subDir, "meta.json"), `{
		"session_id": "vibe-sub-01",
		"start_time": "2026-06-13T12:00:10Z",
		"end_time": "2026-06-13T12:00:30Z",
		"model": "mistral-medium-3.5",
		"stats": {"steps": 2, "session_prompt_tokens": 200, "session_completion_tokens": 90}
	}`)
	writeSubagentFixtureFile(t, filepath.Join(subDir, "messages.jsonl"),
		`{"role":"user","content":"Run unit tests","message_id":"sm1"}`+"\n"+
			`{"role":"assistant","content":"All 12 tests pass.","message_id":"sm2"}`+"\n",
	)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "vibe:vibe-parent-01")
	require.NoError(t, err)
	require.NotNil(t, parent)

	sub, err := testDB.GetSession(t.Context(), "vibe:vibe-sub-01")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "vibe:vibe-parent-01", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)
	assert.Equal(t, "/workspace/vibe-app", sub.Cwd)
	assert.Equal(t, 90, sub.TotalOutputTokens)
}

func TestSyncSubagentArchiving_OpenHands(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parentDir := filepath.Join(root, "conv-parent-01")
	subDir := filepath.Join(parentDir, "subagents", "conv-child-01")

	writeSubagentFixtureFile(t, filepath.Join(parentDir, "base_state.json"), `{
		"id": "conv-parent-01",
		"workspace": {"working_dir": "/workspace/oh-app"},
		"agent": {"llm": {"model": "claude-sonnet-4-6"}}
	}`)
	writeSubagentFixtureFile(t, filepath.Join(parentDir, "events", "event-00000-user.json"), `{
		"id": "e0", "timestamp": "2026-06-01T10:00:00", "source": "user",
		"llm_message": {"role": "user", "content": [{"type": "text", "text": "Fix build"}]}, "kind": "MessageEvent"
	}`)
	writeSubagentFixtureFile(t, filepath.Join(parentDir, "events", "event-00001-assistant.json"), `{
		"id": "e1", "timestamp": "2026-06-01T10:00:05", "source": "agent",
		"llm_message": {"role": "assistant", "content": [{"type": "text", "text": "Delegating build check."}]}, "kind": "MessageEvent"
	}`)

	writeSubagentFixtureFile(t, filepath.Join(subDir, "base_state.json"), `{
		"id": "conv-child-01",
		"agent": {"llm": {"model": "claude-sonnet-4-6"}}
	}`)
	writeSubagentFixtureFile(t, filepath.Join(subDir, "events", "event-00000-user.json"), `{
		"id": "se0", "timestamp": "2026-06-01T10:00:10", "source": "user",
		"llm_message": {"role": "user", "content": [{"type": "text", "text": "Check Makefile"}]}, "kind": "MessageEvent"
	}`)
	writeSubagentFixtureFile(t, filepath.Join(subDir, "events", "event-00001-assistant.json"), `{
		"id": "se1", "timestamp": "2026-06-01T10:00:15", "source": "agent",
		"llm_message": {"role": "assistant", "content": [{"type": "text", "text": "Makefile target fixed."}]}, "kind": "MessageEvent"
	}`)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "openhands:conv-parent-01")
	require.NoError(t, err)
	require.NotNil(t, parent)

	sub, err := testDB.GetSession(t.Context(), "openhands:conv-child-01")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "openhands:conv-parent-01", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)
	assert.Equal(t, "/workspace/oh-app", sub.Cwd)
}

func TestSyncSubagentArchiving_Reasonix(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "projects", "demo", "sessions")
	subDir := filepath.Join(sessionsDir, "subagents")

	writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "sess-main.jsonl"),
		`{"role":"user","content":"Analyze query plan"}`+"\n"+
			`{"role":"assistant","content":"Delegating schema review."}`+"\n",
	)
	writeSubagentFixtureFile(t, filepath.Join(subDir, "sub-plan.jsonl"),
		`{"role":"user","content":"Inspect indexes"}`+"\n"+
			`{"role":"assistant","content":"Added composite index."}`+"\n",
	)
	writeSubagentFixtureFile(t, filepath.Join(subDir, "sub-plan.meta.json"), `{
		"ref": "sub-plan",
		"name": "Index reviewer",
		"workspaceRoot": "/workspace/reasonix-demo",
		"parentSession": "sess-main",
		"parentToolCallId": "call_1",
		"model": "deepseek-chat",
		"createdAt": "2026-06-01T10:00:00Z",
		"updatedAt": "2026-06-01T10:00:10Z"
	}`)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentReasonix: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "reasonix:sess-main")
	require.NoError(t, err)
	require.NotNil(t, parent)

	sub, err := testDB.GetSession(t.Context(), "reasonix:sub-plan")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "reasonix:sess-main", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)
	assert.Equal(t, "/workspace/reasonix-demo", sub.Cwd)
}

func TestSyncSubagentArchiving_Devin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "cli", "sessions.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			working_directory TEXT,
			model TEXT,
			created_at INTEGER,
			last_activity_at INTEGER,
			title TEXT,
			main_chain_id INTEGER,
			hidden INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE message_nodes (
			row_id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			node_id INTEGER NOT NULL,
			parent_node_id INTEGER,
			chat_message TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			metadata TEXT
		);
		CREATE TABLE subagent_heads (
			session_id TEXT NOT NULL,
			agent_id TEXT NOT NULL,
			chain_node_id INTEGER NOT NULL,
			updated_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (session_id, agent_id)
		);
	`)
	require.NoError(t, err)

	_, err = conn.Exec(`INSERT INTO sessions VALUES ('devin-main', '/workspace/devin-app', 'claude-sonnet-4-5', 1780000000, 1780000100, 'Main run', 2, 0)`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at, metadata) VALUES
		('devin-main', 1, NULL, '{"message_id":"m1","role":"user","content":"Check service"}', 1780000001, '{}'),
		('devin-main', 2, 1, '{"message_id":"m2","role":"assistant","content":"Background subagent started","metadata":{"metrics":{"input_tokens":500,"output_tokens":100}}}', 1780000002, '{"generation_model":"claude-sonnet-4-5"}'),
		('devin-main', 10, NULL, '{"message_id":"s1","role":"user","content":"Audit API routes"}', 1780000010, '{}'),
		('devin-main', 11, 10, '{"message_id":"s2","role":"assistant","content":"API routes clean.","metadata":{"metrics":{"input_tokens":50000,"output_tokens":5000}}}', 1780000020, '{"generation_model":"claude-sonnet-4-5"}')
	`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO subagent_heads VALUES ('devin-main', 'agent-1', 11, 1780000020)`)
	require.NoError(t, err)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDevin: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "devin:devin-main")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, 100, parent.TotalOutputTokens)

	sub, err := testDB.GetSession(t.Context(), "devin:devin-main:agent-1")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "devin:devin-main", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)
	assert.Equal(t, 5000, sub.TotalOutputTokens)
}

func TestSyncSubagentArchiving_MiMoCode(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "mimocode.db")

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Exec(`
		CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT NOT NULL);
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			project_id TEXT NOT NULL,
			parent_id TEXT,
			directory TEXT NOT NULL,
			title TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			agent_id TEXT NOT NULL DEFAULT 'main',
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL,
			data TEXT NOT NULL
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			message_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL,
			data TEXT NOT NULL
		);
	`)
	require.NoError(t, err)

	_, err = conn.Exec(`INSERT INTO project VALUES ('proj-1', '/workspace/mimo-app')`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO session VALUES ('ses-1', 'proj-1', NULL, '/workspace/mimo-app', 'Count beds', 1780000000000, 1780000005000)`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO message VALUES
		('m1', 'ses-1', 'main', 1780000000000, 1780000000000, '{"role":"user"}'),
		('m2', 'ses-1', 'main', 1780000001000, 1780000001000, '{"role":"assistant","modelID":"mimo-v2","tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":0,"write":0},"total":120}}'),
		('m3', 'ses-1', 'helper-beds', 1780000002000, 1780000002000, '{"role":"user"}'),
		('m4', 'ses-1', 'helper-beds', 1780000003000, 1780000003000, '{"role":"assistant","modelID":"mimo-v2","tokens":{"input":400,"output":75,"reasoning":0,"cache":{"read":0,"write":0},"total":475}}')
	`)
	require.NoError(t, err)
	_, err = conn.Exec(`INSERT INTO part VALUES
		('p1', 'm1', 'ses-1', 1780000000000, 1780000000000, '{"type":"text","text":"How many beds are listed?"}'),
		('p2', 'm2', 'ses-1', 1780000001000, 1780000001000, '{"type":"text","text":"Checking via helper."}'),
		('p3', 'm3', 'ses-1', 1780000002000, 1780000002000, '{"type":"text","text":"Count the beds. Return only a number."}'),
		('p4', 'm4', 'ses-1', 1780000003000, 1780000003000, '{"type":"text","text":"nine"}')
	`)
	require.NoError(t, err)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentMiMoCode: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	mainSess, err := testDB.GetSession(t.Context(), "mimocode:ses-1")
	require.NoError(t, err)
	require.NotNil(t, mainSess)
	assert.Equal(t, 1, mainSess.UserMessageCount)
	assert.Equal(t, 20, mainSess.TotalOutputTokens)

	mainMsgs, err := testDB.GetMessages(t.Context(), mainSess.ID, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, mainMsgs, 2)

	helperSess, err := testDB.GetSession(t.Context(), "mimocode:ses-1:agent:helper-beds")
	require.NoError(t, err)
	require.NotNil(t, helperSess)
	require.NotNil(t, helperSess.ParentSessionID)
	assert.Equal(t, "mimocode:ses-1", *helperSess.ParentSessionID)
	assert.Equal(t, "subagent", helperSess.RelationshipType)
	assert.Equal(t, 0, helperSess.UserMessageCount)
	assert.Equal(t, 75, helperSess.TotalOutputTokens)

	helperMsgs, err := testDB.GetMessages(t.Context(), helperSess.ID, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, helperMsgs, 2)
	assert.True(t, helperMsgs[0].IsSystem)
	assert.Equal(t, "agent_message", helperMsgs[0].SourceSubtype)
	assert.Equal(t, "nine", helperMsgs[1].Content)
}

func TestSyncSubagentArchiving_PrimeAgent(t *testing.T) {
	t.Parallel()
	agentDir := t.TempDir()
	sessionsDir := filepath.Join(agentDir, "sessions")
	artifactsDir := filepath.Join(agentDir, "session-artifacts")

	// Modern Prime Agent session (no child_usage_attributed): child tokens count.
	writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-new.jsonl"),
		`{"type":"session","version":3,"id":"prime-new","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Delegate analysis"}}`+"\n"+
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Delegated."}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n",
	)
	writeSubagentFixtureFile(t, filepath.Join(artifactsDir, "prime-new", "child-a", "child.jsonl"),
		`{"type":"session","version":3,"id":"prime-child-new","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
			`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Run deep analysis"}}`+"\n"+
			`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Analysis complete."}],"model":"intellect-3","usage":{"input":500,"output":700}}}`+"\n",
	)

	// Legacy Prime Agent session (with child_usage_attributed): child archived,
	// linked, and tokens suppressed so aggregateUsage is not double-counted.
	writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-old.jsonl"),
		`{"type":"session","version":3,"id":"prime-old","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Legacy delegate"}}`+"\n"+
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done."}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n"+
			`{"type":"child_usage_attributed","id":"attr-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":500,"output":700},"aggregateUsage":{"input":600,"output":800}}`+"\n",
	)
	writeSubagentFixtureFile(t, filepath.Join(artifactsDir, "prime-old", "child-b", "child.jsonl"),
		`{"type":"session","version":3,"id":"prime-child-old","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
			`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Legacy child work"}}`+"\n"+
			`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Legacy child finished."}],"model":"intellect-3","usage":{"input":500,"output":700}}}`+"\n",
	)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPrimeAgent: {sessionsDir, artifactsDir},
		},
		Machine: "local",
	})
	engine.SyncAll(t.Context(), nil)

	newParent, err := testDB.GetSession(t.Context(), "prime-agent:prime-new")
	require.NoError(t, err)
	require.NotNil(t, newParent)
	assert.Equal(t, 100, newParent.TotalOutputTokens)

	newChild, err := testDB.GetSession(t.Context(), "prime-agent:prime-child-new")
	require.NoError(t, err)
	require.NotNil(t, newChild)
	require.NotNil(t, newChild.ParentSessionID)
	assert.Equal(t, "prime-agent:prime-new", *newChild.ParentSessionID)
	assert.Equal(t, "subagent", newChild.RelationshipType)
	assert.Equal(t, 700, newChild.TotalOutputTokens)

	oldParent, err := testDB.GetSession(t.Context(), "prime-agent:prime-old")
	require.NoError(t, err)
	require.NotNil(t, oldParent)
	assert.Equal(t, 800, oldParent.TotalOutputTokens)

	oldChild, err := testDB.GetSession(t.Context(), "prime-agent:prime-child-old")
	require.NoError(t, err)
	require.NotNil(t, oldChild)
	require.NotNil(t, oldChild.ParentSessionID)
	assert.Equal(t, "prime-agent:prime-old", *oldChild.ParentSessionID)
	assert.Equal(t, "subagent", oldChild.RelationshipType)
	assert.Equal(t, 0, oldChild.TotalOutputTokens, "legacy child tokens must not double-count parent child_usage_attributed")
}

func TestSyncSubagentArchiving_OMO(t *testing.T) {
	t.Parallel()
	agentDir := t.TempDir()
	sessionsDir := filepath.Join(agentDir, "sessions")
	projectsDir := filepath.Join(agentDir, "projects")

	writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "encoded-proj", "omo-parent.jsonl"),
		`{"type":"session","version":3,"id":"omo-parent-1","timestamp":"2026-06-01T10:00:00Z","cwd":"/workspace/omo-app"}`+"\n"+
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-06-01T10:00:01Z","message":{"role":"user","content":"Delegate test audit"}}`+"\n"+
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-06-01T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Spawned task."}],"model":"claude-sonnet-4-5","usage":{"input":100,"output":20}}}`+"\n",
	)
	stateDir := filepath.Join(projectsDir, "omo-app-hash", "senpi-task")
	writeSubagentFixtureFile(t, filepath.Join(stateDir, "tasks", "task-42.json"), `{
		"task_id": "task-42",
		"status": "completed",
		"residency_state": "persisted_only",
		"parent_session_id": "omo-parent-1",
		"root_session_id": "omo-parent-1",
		"depth": 1,
		"execution_mode": "background",
		"model": "claude-sonnet-4-5",
		"name": "Test auditor"
	}`)
	writeSubagentFixtureFile(t, filepath.Join(stateDir, "children", "task-42", "sessions", "task-42", "2026-06-01_child.jsonl"),
		`{"type":"session","version":3,"id":"omo-child-42","timestamp":"2026-06-01T10:00:05Z","cwd":"/workspace/omo-app"}`+"\n"+
			`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-06-01T10:00:06Z","message":{"role":"user","content":"Audit test suite"}}`+"\n"+
			`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-06-01T10:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Test suite audited."}],"model":"claude-sonnet-4-5","usage":{"input":600,"output":180}}}`+"\n",
	)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOMO: {sessionsDir, projectsDir},
		},
		Machine: "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "omo:omo-parent-1")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, 20, parent.TotalOutputTokens)

	child, err := testDB.GetSession(t.Context(), "omo:omo-child-42")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "omo:omo-parent-1", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)
	assert.Equal(t, 180, child.TotalOutputTokens)
}

func TestSyncSubagentArchiving_Claude20(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projDir := filepath.Join(root, "-workspace-claude20")

	writeSubagentFixtureFile(t, filepath.Join(projDir, "parent-uuid-1.jsonl"),
		`{"parentUuid":null,"isSidechain":false,"sessionId":"parent-uuid-1","cwd":"/workspace/claude20","type":"user","message":{"role":"user","content":"Investigate parser"},"uuid":"pu1","timestamp":"2025-11-17T23:49:00Z"}`+"\n"+
			`{"parentUuid":"pu1","isSidechain":false,"sessionId":"parent-uuid-1","cwd":"/workspace/claude20","type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"Starting subagent."}],"usage":{"input_tokens":2000,"output_tokens":50}},"uuid":"pa1","timestamp":"2025-11-17T23:49:05Z"}`+"\n",
	)
	// Real Claude Code 2.0 flat subagent transcript.
	writeSubagentFixtureFile(t, filepath.Join(projDir, "agent-real1234.jsonl"),
		`{"parentUuid":null,"isSidechain":true,"sessionId":"parent-uuid-1","agentId":"real1234","cwd":"/workspace/claude20","type":"user","message":{"role":"user","content":"Inspect tokenizer"},"uuid":"su1","timestamp":"2025-11-17T23:49:10Z"}`+"\n"+
			`{"parentUuid":"su1","isSidechain":true,"sessionId":"parent-uuid-1","agentId":"real1234","cwd":"/workspace/claude20","type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"Tokenizer verified."}],"usage":{"input_tokens":50000,"output_tokens":400}},"uuid":"sa1","timestamp":"2025-11-17T23:49:20Z"}`+"\n",
	)
	// Claude Code 2.0.31 warmup file (user "Warmup" + greeting).
	writeSubagentFixtureFile(t, filepath.Join(projDir, "agent-warm0031.jsonl"),
		`{"parentUuid":null,"isSidechain":true,"sessionId":"parent-uuid-1","agentId":"warm0031","cwd":"/workspace/claude20","type":"user","message":{"role":"user","content":"Warmup"},"uuid":"wu1","timestamp":"2025-11-17T23:48:00Z"}`+"\n"+
			`{"parentUuid":"wu1","isSidechain":true,"sessionId":"parent-uuid-1","agentId":"warm0031","cwd":"/workspace/claude20","type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"I'm ready to help you search this codebase."}],"usage":{"input_tokens":3,"output_tokens":20}},"uuid":"wa1","timestamp":"2025-11-17T23:48:02Z"}`+"\n",
	)
	// Claude Code 2.0.42 warmup file (assistant greeting only, no user turn, no tools).
	writeSubagentFixtureFile(t, filepath.Join(projDir, "agent-warm0042.jsonl"),
		`{"parentUuid":null,"isSidechain":true,"sessionId":"parent-uuid-1","agentId":"warm0042","cwd":"/workspace/claude20","type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"I'm ready to explore the repository. What would you like me to search for?"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":30}},"uuid":"wa2","timestamp":"2025-11-17T23:48:05Z"}`+"\n",
	)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "parent-uuid-1")
	require.NoError(t, err)
	require.NotNil(t, parent)

	sub, err := testDB.GetSession(t.Context(), "agent-real1234")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "parent-uuid-1", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)
	assert.Equal(t, 400, sub.TotalOutputTokens)

	warm31, _ := testDB.GetSession(t.Context(), "agent-warm0031")
	assert.Nil(t, warm31, "v2.0.31 Warmup subagent should be excluded")
	warm42, _ := testDB.GetSession(t.Context(), "agent-warm0042")
	assert.Nil(t, warm42, "v2.0.42 greeting-only warmup subagent should be excluded")
}

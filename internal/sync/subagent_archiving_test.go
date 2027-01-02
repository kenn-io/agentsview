package sync_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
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
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE threads (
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
		_, err = conn.ExecContext(t.Context(),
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
	_, err = conn.ExecContext(t.Context(), `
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

	_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('devin-main', '/workspace/devin-app', 'claude-sonnet-4-5', 1780000000, 1780000100, 'Main run', 2, 0)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at, metadata) VALUES
		('devin-main', 1, NULL, '{"message_id":"m1","role":"user","content":"Check service"}', 1780000001, '{}'),
		('devin-main', 2, 1, '{"message_id":"m2","role":"assistant","content":"Background subagent started","metadata":{"metrics":{"input_tokens":500,"output_tokens":100}}}', 1780000002, '{"generation_model":"claude-sonnet-4-5"}'),
		('devin-main', 10, NULL, '{"message_id":"s1","role":"user","content":"Audit API routes"}', 1780000010, '{}'),
		('devin-main', 11, 10, '{"message_id":"s2","role":"assistant","content":"API routes clean.","metadata":{"metrics":{"input_tokens":50000,"output_tokens":5000}}}', 1780000020, '{"generation_model":"claude-sonnet-4-5"}')
	`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO subagent_heads VALUES ('devin-main', 'agent-1', 11, 1780000020)`)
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
	_, err = conn.ExecContext(t.Context(), `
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

	_, err = conn.ExecContext(t.Context(), `INSERT INTO project VALUES ('proj-1', '/workspace/mimo-app')`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO session VALUES ('ses-1', 'proj-1', NULL, '/workspace/mimo-app', 'Count beds', 1780000000000, 1780000005000)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO message VALUES
		('m1', 'ses-1', 'main', 1780000000000, 1780000000000, '{"role":"user"}'),
		('m2', 'ses-1', 'main', 1780000001000, 1780000001000, '{"role":"assistant","modelID":"mimo-v2","tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":0,"write":0},"total":120}}'),
		('m3', 'ses-1', 'helper-beds', 1780000002000, 1780000002000, '{"role":"user"}'),
		('m4', 'ses-1', 'helper-beds', 1780000003000, 1780000003000, '{"role":"assistant","modelID":"mimo-v2","tokens":{"input":400,"output":75,"reasoning":0,"cache":{"read":0,"write":0},"total":475}}')
	`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO part VALUES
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

func TestSyncSubagentArchiving_PrimeAgentLateAttributionAndParentIdentity(t *testing.T) {
	t.Parallel()
	agentDir := t.TempDir()
	sessionsDir := filepath.Join(agentDir, "sessions")
	artifactsDir := filepath.Join(agentDir, "session-artifacts")

	// 1. Import child BEFORE parent exists, plus an unrelated decoy file named
	// after the parent UUID whose header carries a different session ID.
	writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "parent-real.jsonl"),
		`{"type":"session","version":3,"id":"unrelated-session","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
			`{"type":"message","id":"u0","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"decoy"}}`+"\n"+
			`{"type":"child_usage_attributed","id":"decoy-attr","parentId":"u0","timestamp":"2026-08-06T12:00:02Z","targetId":"u0","aggregateUsage":{"input":10,"output":99}}`+"\n",
	)
	writeSubagentFixtureFile(t, filepath.Join(artifactsDir, "parent-real", "child-1", "child.jsonl"),
		`{"type":"session","version":3,"id":"prime-child-late","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
			`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child work"}}`+"\n"+
			`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done."}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
	)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPrimeAgent: {sessionsDir, artifactsDir},
		},
		Machine: "local",
	})
	engine.SyncAll(t.Context(), nil)

	// Decoy file with mismatched header ID must NOT hijack parent link or
	// suppress child tokens.
	child, err := testDB.GetSession(t.Context(), "prime-agent:prime-child-late")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "prime-agent:parent-real", *child.ParentSessionID)
	assert.Equal(t, 6, child.TotalOutputTokens)

	// 2. Now write the real parent transcript (under a different filename, as
	// Prime Agent v0.7.0 can) WITH child_usage_attributed and run a normal sync.
	writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "actual-file-name.jsonl"),
		`{"type":"session","version":3,"id":"parent-real","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Parent ask"}}`+"\n"+
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done."}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
			`{"type":"child_usage_attributed","id":"attr-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
	)
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "prime-agent:parent-real")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, 7, parent.TotalOutputTokens)

	child, err = testDB.GetSession(t.Context(), "prime-agent:prime-child-late")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, 0, child.TotalOutputTokens, "child fingerprint must re-sync when parent gains child_usage_attributed")
}

func TestSyncSubagentArchiving_DevinNullMainChainOverlapAndRemoval(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "cli", "sessions.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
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

	// NULL main_chain_id + two overlapping subagent heads sharing node 10.
	_, err = conn.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('devin-null', '/workspace/devin-app', 'claude-sonnet-4-5', 1780000000, 1780000100, 'Null main', NULL, 0)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at, metadata) VALUES
		('devin-null', 1, NULL, '{"message_id":"m1","role":"user","content":"Main ask"}', 1780000001, '{}'),
		('devin-null', 2, 1, '{"message_id":"m2","role":"assistant","content":"Main reply","metadata":{"metrics":{"input_tokens":100,"output_tokens":20}}}', 1780000002, '{"generation_model":"claude-sonnet-4-5"}'),
		('devin-null', 10, NULL, '{"message_id":"s1","role":"user","content":"Shared child ask"}', 1780000010, '{}'),
		('devin-null', 11, 10, '{"message_id":"s2","role":"assistant","content":"Child 1 reply","metadata":{"metrics":{"input_tokens":200,"output_tokens":80}}}', 1780000020, '{"generation_model":"claude-sonnet-4-5"}'),
		('devin-null', 12, 11, '{"message_id":"s3","role":"assistant","content":"Child 2 extra","metadata":{"metrics":{"input_tokens":50,"output_tokens":15}}}', 1780000030, '{"generation_model":"claude-sonnet-4-5"}')
	`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO subagent_heads VALUES
		('devin-null', 'a1', 11, 1780000020),
		('devin-null', 'a2', 12, 1780000030)
	`)
	require.NoError(t, err)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDevin: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "devin:devin-null")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, 20, parent.TotalOutputTokens, "NULL main_chain_id must not double-count subagent nodes")

	sub1, err := testDB.GetSession(t.Context(), "devin:devin-null:a1")
	require.NoError(t, err)
	require.NotNil(t, sub1)
	assert.Equal(t, 80, sub1.TotalOutputTokens)

	sub2, err := testDB.GetSession(t.Context(), "devin:devin-null:a2")
	require.NoError(t, err)
	require.NotNil(t, sub2)
	assert.Equal(t, 15, sub2.TotalOutputTokens, "overlapping child chain must not double-count shared node 11")

	beforeUsage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
	require.NoError(t, err)
	assert.Equal(t, 115, beforeUsage.Totals.OutputTokens)

	// Remove subagent head a2 and re-sync: a2 must be tombstoned/retired,
	// daily usage must remain 115 (stable node identity deduplicates node 12
	// moving into main against the archived copy), and RequireFreshSource must
	// reject it.
	_, err = conn.ExecContext(t.Context(), `DELETE FROM subagent_heads WHERE session_id = 'devin-null' AND agent_id = 'a2'`)
	require.NoError(t, err)
	engine.SyncAll(t.Context(), nil)

	afterUsage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
	require.NoError(t, err)
	assert.Equal(t, 115, afterUsage.Totals.OutputTokens, "removing Devin subagent head must not double-count node 12")

	retired, err := testDB.GetSessionFull(t.Context(), "devin:devin-null:a2")
	require.NoError(t, err)
	require.NotNil(t, retired)
	assert.NotNil(t, retired.SourceMissingAt, "removed Devin subagent head must be marked source-missing")
	assert.Nil(t, retired.DeletedAt, "removed Devin subagent head must not be soft-deleted into trash")
	devinProv, ok := providers.New(parser.AgentDevin, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	_, foundFresh, err := devinProv.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:       "devin-null:a2",
		StoredFilePath:     dbPath + "#devin-null",
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, foundFresh, "RequireFreshSource must reject removed Devin subagent")
}

func TestSyncSubagentArchiving_MiMoCodeMoveToMainAndFreshLookup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "mimocode.db")

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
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
	_, err = conn.ExecContext(t.Context(), `INSERT INTO project VALUES ('p1', '/workspace/mimo')`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO session VALUES ('s1', 'p1', NULL, '/workspace/mimo', 'Move helper', 1780000000000, 1780000005000)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO message VALUES
		('m1', 's1', 'main', 1780000000000, 1780000000000, '{"role":"user"}'),
		('m2', 's1', 'main', 1780000001000, 1780000001000, '{"role":"assistant","modelID":"mimo-v2","tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":0,"write":0},"total":120}}'),
		('m3', 's1', 'h1', 1780000002000, 1780000002000, '{"role":"user"}'),
		('m4', 's1', 'h1', 1780000003000, 1780000003000, '{"role":"assistant","modelID":"mimo-v2","tokens":{"input":300,"output":50,"reasoning":0,"cache":{"read":0,"write":0},"total":350}}')
	`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `INSERT INTO part VALUES
		('p1', 'm1', 's1', 1780000000000, 1780000000000, '{"type":"text","text":"Main ask"}'),
		('p2', 'm2', 's1', 1780000001000, 1780000001000, '{"type":"text","text":"Main answer"}'),
		('p3', 'm3', 's1', 1780000002000, 1780000002000, '{"type":"text","text":"Helper ask"}'),
		('p4', 'm4', 's1', 1780000003000, 1780000003000, '{"type":"text","text":"Helper answer"}')
	`)
	require.NoError(t, err)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentMiMoCode: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	helper, err := testDB.GetSession(t.Context(), "mimocode:s1:agent:h1")
	require.NoError(t, err)
	require.NotNil(t, helper)
	assert.Equal(t, 50, helper.TotalOutputTokens)

	// Move helper rows back to 'main' WITHOUT changing any time_updated.
	_, err = conn.ExecContext(t.Context(), `UPDATE message SET agent_id = 'main' WHERE session_id = 's1'`)
	require.NoError(t, err)
	engine.SyncAll(t.Context(), nil)

	mainSess, err := testDB.GetSession(t.Context(), "mimocode:s1")
	require.NoError(t, err)
	require.NotNil(t, mainSess)
	assert.Equal(t, 70, mainSess.TotalOutputTokens, "agent_id-only edit must change fingerprint and refresh main")

	retired, err := testDB.GetSessionFull(t.Context(), "mimocode:s1:agent:h1")
	require.NoError(t, err)
	require.NotNil(t, retired)
	assert.NotNil(t, retired.SourceMissingAt, "removed MiMo helper must be marked source-missing")
	assert.Nil(t, retired.DeletedAt, "removed MiMo helper must not be soft-deleted into trash")
	mimoProv, ok := providers.New(parser.AgentMiMoCode, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	_, foundFresh, err := mimoProv.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID:       "s1:agent:h1",
		StoredFilePath:     dbPath + "#s1",
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	assert.False(t, foundFresh, "RequireFreshSource must reject removed MiMo helper")
}

func TestSyncSubagentArchiving_InheritedMetadataGrandchildrenAndGrokCompaction(t *testing.T) {
	t.Parallel()

	t.Run("Vibe late parent meta refreshes subagent", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		parentDir := filepath.Join(root, "session_20260613_130000_parent99")
		subDir := filepath.Join(parentDir, "agents", "sub_late")
		writeSubagentFixtureFile(t, filepath.Join(subDir, "messages.jsonl"),
			`{"role":"user","content":"Check child","message_id":"m1"}`+"\n"+
				`{"role":"assistant","content":"Checked.","message_id":"m2"}`+"\n",
		)
		writeSubagentFixtureFile(t, filepath.Join(subDir, "meta.json"), `{"session_id":"vibe-sub-late"}`)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		// Now write parent meta.json and re-sync without touching child files.
		writeSubagentFixtureFile(t, filepath.Join(parentDir, "meta.json"), `{
			"session_id": "vibe-parent-real",
			"environment": {"working_directory": "/workspace/vibe-late"}
		}`)
		engine.SyncAll(t.Context(), nil)

		sub, err := testDB.GetSession(t.Context(), "vibe:vibe-sub-late")
		require.NoError(t, err)
		require.NotNil(t, sub)
		require.NotNil(t, sub.ParentSessionID)
		assert.Equal(t, "vibe:vibe-parent-real", *sub.ParentSessionID)
		assert.Equal(t, "/workspace/vibe-late", sub.Cwd)
	})

	t.Run("OpenHands grandchild, late parent cwd, and header ID lookup", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		parentDir := filepath.Join(root, "conv-root")
		childDir := filepath.Join(parentDir, "subagents", "child-folder")
		grandDir := filepath.Join(childDir, "subagents", "grand-folder")

		writeSubagentFixtureFile(t, filepath.Join(parentDir, "base_state.json"), `{"id":"conv-root"}`)
		writeSubagentFixtureFile(t, filepath.Join(parentDir, "events", "event-00000.json"), `{"id":"e0","timestamp":"2026-06-01T10:00:00","source":"user","llm_message":{"role":"user","content":[{"type":"text","text":"root"}]},"kind":"MessageEvent"}`)
		writeSubagentFixtureFile(t, filepath.Join(childDir, "base_state.json"), `{"id":"child-header-uuid"}`)
		writeSubagentFixtureFile(t, filepath.Join(childDir, "events", "event-00000.json"), `{"id":"ce0","timestamp":"2026-06-01T10:00:01","source":"user","llm_message":{"role":"user","content":[{"type":"text","text":"child"}]},"kind":"MessageEvent"}`)
		writeSubagentFixtureFile(t, filepath.Join(grandDir, "base_state.json"), `{"id":"grand-header-uuid"}`)
		writeSubagentFixtureFile(t, filepath.Join(grandDir, "events", "event-00000.json"), `{"id":"ge0","timestamp":"2026-06-01T10:00:02","source":"user","llm_message":{"role":"user","content":[{"type":"text","text":"grandchild"}]},"kind":"MessageEvent"}`)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		grand, err := testDB.GetSession(t.Context(), "openhands:grand-header-uuid")
		require.NoError(t, err)
		require.NotNil(t, grand)
		require.NotNil(t, grand.ParentSessionID)
		assert.Equal(t, "openhands:child-header-uuid", *grand.ParentSessionID)
		assert.Equal(t, "subagent", grand.RelationshipType)

		// Add workspace.working_dir to root base_state.json later; grandchild must inherit it.
		writeSubagentFixtureFile(t, filepath.Join(parentDir, "base_state.json"), `{"id":"conv-root","workspace":{"working_dir":"/workspace/oh-inherited"}}`)
		engine.SyncAll(t.Context(), nil)

		grand, err = testDB.GetSession(t.Context(), "openhands:grand-header-uuid")
		require.NoError(t, err)
		require.NotNil(t, grand)
		assert.Equal(t, "/workspace/oh-inherited", grand.Cwd)

		ohProv, ok := providers.New(parser.AgentOpenHands, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		found, ok, err := ohProv.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "grand-header-uuid"})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, grandDir, found.DisplayPath)
	})

	t.Run("OMO late task metadata and raw capture", func(t *testing.T) {
		t.Parallel()
		agentDir := t.TempDir()
		projectsDir := filepath.Join(agentDir, "projects")
		stateDir := filepath.Join(projectsDir, "proj-a", "senpi-task")
		childPath := filepath.Join(stateDir, "children", "task-9", "sessions", "task-9", "child.jsonl")
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"omo-late-9","timestamp":"2026-06-01T10:00:05Z","cwd":"/workspace/omo"}`+"\n"+
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-06-01T10:00:06Z","message":{"role":"user","content":"Audit"}}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOMO: {projectsDir}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		// Now write tasks/task-9.json and re-sync.
		writeSubagentFixtureFile(t, filepath.Join(stateDir, "tasks", "task-9.json"), `{
			"task_id": "task-9",
			"parent_session_id": "omo-parent-9",
			"name": "Late task title"
		}`)
		engine.SyncAll(t.Context(), nil)

		child, err := testDB.GetSession(t.Context(), "omo:omo-late-9")
		require.NoError(t, err)
		require.NotNil(t, child)
		require.NotNil(t, child.ParentSessionID)
		assert.Equal(t, "omo:omo-parent-9", *child.ParentSessionID)
		assert.Equal(t, "subagent", child.RelationshipType)

		// Raw capture plan must include tasks/task-9.json.
		omoProv, ok := providers.New(parser.AgentOMO, parser.ProviderConfig{Roots: []string{projectsDir}})
		require.True(t, ok)
		sources, err := omoProv.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), omoProv, sources[0])
		require.NoError(t, err)
		require.True(t, supported)
		var captured []string
		for _, e := range plan.Entries {
			captured = append(captured, e.Path)
		}
		assert.Contains(t, captured, "proj-a/senpi-task/tasks/task-9.json")
	})

	t.Run("Grok compaction preserves agent_message and agent-only skips preview", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessDir := filepath.Join(root, "%2Fworkspace%2Fgrok-c", "019f8000-0000-7000-8000-000000000001")
		writeSubagentFixtureFile(t, filepath.Join(sessDir, "summary.json"), `{
			"id": "019f8000-0000-7000-8000-000000000001",
			"created_at": "2026-06-01T10:00:00Z",
			"updated_at": "2026-06-01T10:02:00Z",
			"working_directory": "/workspace/grok-c"
		}`)
		writeSubagentFixtureFile(t, filepath.Join(sessDir, "updates.jsonl"),
			`{"timestamp":1780308001,"params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"now count the tulips"},"_meta":{"syntheticPrompt":true,"syntheticReason":"agent_message"}}}}`+"\n"+
				`{"timestamp":1780308002,"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"forty tulips"}}}}`+"\n"+
				`{"timestamp":1780308003,"params":{"update":{"sessionUpdate":"compaction_checkpoint","checkpoint_file":"compaction_checkpoints/c1.json"}}}`+"\n",
		)
		writeSubagentFixtureFile(t, filepath.Join(sessDir, "compaction_checkpoints", "c1.json"), `{"compacted_history":[]}`)
		writeSubagentFixtureFile(t, filepath.Join(sessDir, "chat_history.jsonl"),
			`{"type":"user","content":[{"type":"text","text":"The conversation so far was compacted into the following summary:\nCounted tulips."}],"synthetic_reason":"compaction_meta"}`+"\n"+
				`{"type":"assistant","content":"Ready for next step.","model_id":"grok-4.5"}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		sess, err := testDB.GetSession(t.Context(), "grok:019f8000-0000-7000-8000-000000000001")
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, 0, sess.UserMessageCount)
		if sess.FirstMessage != nil {
			assert.NotContains(t, *sess.FirstMessage, "now count the tulips")
		}
		msgs, err := testDB.GetMessages(t.Context(), sess.ID, 0, 10, true)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(msgs), 2)
		assert.Equal(t, "now count the tulips", msgs[0].Content)
		assert.True(t, msgs[0].IsSystem)
		assert.Equal(t, "agent_message", msgs[0].SourceSubtype)
		assert.Equal(t, "forty tulips", msgs[1].Content)
	})

	t.Run("Cline RequireFreshSource rejects deleted subagent file", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessDir := filepath.Join(root, "data", "sessions", "task-del")
		metaPath := filepath.Join(sessDir, "task-del.json")
		subPath := filepath.Join(sessDir, "agent_deadbeef.messages.json")
		writeSubagentFixtureFile(t, metaPath, `{"id":"task-del","cwd":"/workspace/demo"}`)
		writeSubagentFixtureFile(t, filepath.Join(sessDir, "task-del.messages.json"), `{"messages":[]}`)
		writeSubagentFixtureFile(t, subPath, `{"messages":[]}`)

		clineProv, ok := providers.New(parser.AgentCline, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		_, found, err := clineProv.FindSource(t.Context(), parser.FindSourceRequest{
			RawSessionID:       "task-del__subagent__agent_deadbeef",
			StoredFilePath:     metaPath,
			RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.True(t, found)

		require.NoError(t, os.Remove(subPath))
		_, found, err = clineProv.FindSource(t.Context(), parser.FindSourceRequest{
			RawSessionID:       "task-del__subagent__agent_deadbeef",
			StoredFilePath:     metaPath,
			RequireFreshSource: true,
		})
		require.NoError(t, err)
		assert.False(t, found, "RequireFreshSource must reject deleted Cline subagent")
	})

	t.Run("Prime hosted replay discovers materialized session-artifacts child", func(t *testing.T) {
		t.Parallel()
		replayRoot := t.TempDir()
		childPath := filepath.Join(replayRoot, "prime-parent-host", "child-run", "child.jsonl")
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-host","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Replay check"}}`+"\n",
		)
		primeProv, ok := providers.New(parser.AgentPrimeAgent, parser.ProviderConfig{
			Roots: []string{replayRoot},
			PathRewriter: func(p string) string {
				return p
			},
		})
		require.True(t, ok)
		sources, err := primeProv.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		outcome, err := primeProv.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "hosted"})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		assert.Equal(t, "prime-agent:prime-parent-host", outcome.Results[0].Result.Session.ParentSessionID)
		assert.Equal(t, parser.RelSubagent, outcome.Results[0].Result.Session.RelationshipType)
	})
}

// TestSyncSubagentUpgrade294To295PreservesIdentities proves that upgrading an
// existing archive from DataVersion 294 to 295 keeps every stored parent
// session identity intact while reparsing affected providers to add subagent
// sessions and agent messages.
func TestSyncSubagentUpgrade294To295PreservesIdentities(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	clineRoot := filepath.Join(root, "cline")
	sessDir := filepath.Join(clineRoot, "data", "sessions", "task-upg")
	writeSubagentFixtureFile(t, filepath.Join(sessDir, "task-upg.json"), `{
		"id": "task-upg",
		"title": "Upgrade parent",
		"cwd": "/workspace/demo",
		"createdAt": "2026-06-01T10:00:00Z",
		"updatedAt": "2026-06-01T10:01:00Z"
	}`)
	writeSubagentFixtureFile(t, filepath.Join(sessDir, "task-upg.messages.json"), `{
		"messages": [
			{"id": "u1", "role": "user", "content": [{"type": "text", "text": "Run upgrade check"}], "ts": 1780308000000},
			{"id": "a1", "role": "assistant", "content": [{"type": "text", "text": "Checked."}], "ts": 1780308005000, "model": "claude-sonnet-4-5", "metrics": {"inputTokens": 50, "outputTokens": 10}}
		]
	}`)
	writeSubagentFixtureFile(t, filepath.Join(sessDir, "agent_upg01.messages.json"), `{
		"messages": [
			{"id": "su1", "role": "user", "content": [{"type": "text", "text": "Subagent work"}], "ts": 1780308010000},
			{"id": "sa1", "role": "assistant", "content": [{"type": "text", "text": "Subagent done."}], "ts": 1780308020000, "model": "claude-sonnet-4-5", "metrics": {"inputTokens": 90, "outputTokens": 30}}
		]
	}`)

	testDB := dbtest.OpenTestDB(t)

	// Seed a v294 parent row with the exact stored file path.
	metaPath := filepath.Join(sessDir, "task-upg.json")
	require.NoError(t, testDB.UpsertSession(t.Context(), db.Session{
		ID:       "cline:task-upg",
		Project:  "demo",
		Machine:  "local",
		Agent:    "cline",
		FilePath: &metaPath,
	}))
	require.NoError(t, testDB.SetSessionDataVersion(t.Context(), "cline:task-upg", 294))
	require.NoError(t, testDB.Update(t.Context(), func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(t.Context(), tx, 294); err != nil {
			return err
		}
		return db.AdvanceDataVersion(t.Context(), tx, db.DataVersion)
	}))

	// Cline is scoped in 295, so its v294 row stays at 294 until sync reparses it.
	assert.Equal(t, 294, testDB.GetSessionDataVersion(t.Context(), "cline:task-upg"))

	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {clineRoot}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	parent, err := testDB.GetSession(t.Context(), "cline:task-upg")
	require.NoError(t, err)
	require.NotNil(t, parent, "parent session identity must be preserved across 294 -> 295 upgrade")
	assert.Equal(t, db.DataVersion, testDB.GetSessionDataVersion(t.Context(), "cline:task-upg"))

	sub, err := testDB.GetSession(t.Context(), "cline:task-upg__subagent__agent_upg01")
	require.NoError(t, err)
	require.NotNil(t, sub, "subagent session must be archived during 294 -> 295 upgrade")
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, "cline:task-upg", *sub.ParentSessionID)
	assert.Equal(t, "subagent", sub.RelationshipType)
}

func TestSyncSubagentArchiving_DevinChildOnlySession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "cli", "sessions.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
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
		INSERT INTO sessions VALUES ('devin-child-only', '/workspace/devin-app', 'claude-sonnet-4-5', 1780000000, 1780000100, 'Child only', NULL, 0);
		INSERT INTO message_nodes (session_id, node_id, parent_node_id, chat_message, created_at, metadata) VALUES
			('devin-child-only', 10, NULL, '{"message_id":"s1","role":"user","content":"Child ask"}', 1780000010, '{}'),
			('devin-child-only', 11, 10, '{"message_id":"s2","role":"assistant","content":"Child 1 reply","metadata":{"metrics":{"input_tokens":200,"output_tokens":80}}}', 1780000020, '{"generation_model":"claude-sonnet-4-5"}'),
			('devin-child-only', 12, 11, '{"message_id":"s3","role":"assistant","content":"Child 2 reply","metadata":{"metrics":{"input_tokens":50,"output_tokens":15}}}', 1780000030, '{"generation_model":"claude-sonnet-4-5"}');
		INSERT INTO subagent_heads VALUES
			('devin-child-only', 'a1', 11, 1780000020),
			('devin-child-only', 'a2', 12, 1780000030);
	`)
	require.NoError(t, err)

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDevin: {root}},
		Machine:   "local",
	})
	engine.SyncAll(t.Context(), nil)

	sub1, err := testDB.GetSession(t.Context(), "devin:devin-child-only:a1")
	require.NoError(t, err)
	require.NotNil(t, sub1)
	assert.Equal(t, 80, sub1.TotalOutputTokens)

	sub2, err := testDB.GetSession(t.Context(), "devin:devin-child-only:a2")
	require.NoError(t, err)
	require.NotNil(t, sub2)
	assert.Equal(t, 15, sub2.TotalOutputTokens)
}

func TestSyncSubagentArchiving_PrimeParentPruneReplayRemoteAndUnappliedTarget(t *testing.T) {
	t.Parallel()

	t.Run("parent pruning preserves established attribution", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		parentPath := filepath.Join(sessionsDir, "prime-prune.jsonl")
		childPath := filepath.Join(artifactsDir, "prime-prune", "child-1", "child.jsonl")

		writeSubagentFixtureFile(t, parentPath,
			`{"type":"session","version":3,"id":"prime-prune","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run child"}}`+"\n"+
				`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Running"}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n"+
				`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","aggregateUsage":{"input":800,"output":800}}`+"\n",
		)
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-prune","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Subtask"}}`+"\n"+
				`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		beforeUsage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, beforeUsage.Totals.OutputTokens)

		// Prune parent transcript from disk and re-sync twice.
		require.NoError(t, os.Remove(parentPath))
		engine.SyncAll(t.Context(), nil)
		second := engine.SyncAll(t.Context(), nil)
		assert.Zero(t, second.Synced, "pruned-parent steady state must stay fresh on subsequent syncs")

		afterUsage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, afterUsage.Totals.OutputTokens, "pruning parent must not double-count child tokens")

		child, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-child-prune")
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.Equal(t, 0, child.TotalOutputTokens)
		assert.Equal(t, "prime-parent-attributed:1:700:700:0:0", child.SourceVersion)
	})

	t.Run("unapplied targetId does not suppress child usage", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")

		writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-bad-target.jsonl"),
			`{"type":"session","version":3,"id":"prime-bad-target","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
				`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n"+
				`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"unknown-assistant","aggregateUsage":{"input":800,"output":800}}`+"\n",
		)
		writeSubagentFixtureFile(t, filepath.Join(artifactsDir, "prime-bad-target", "c1", "child.jsonl"),
			`{"type":"session","version":3,"id":"prime-child-bad-target","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Subtask"}}`+"\n"+
				`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, usage.Totals.OutputTokens, "unapplied child_usage_attributed must not suppress child tokens")
	})

	t.Run("hosted raw capture and renamed remote parent preserve attribution", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		// Renamed parent file whose header id differs from filename.
		parentPath := filepath.Join(sessionsDir, "renamed-parent-file.jsonl")
		childPath := filepath.Join(artifactsDir, "prime-cap", "c1", "child.jsonl")

		writeSubagentFixtureFile(t, parentPath,
			`{"type":"session","version":3,"id":"prime-cap","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
				`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n"+
				`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","aggregateUsage":{"input":800,"output":800}}`+"\n",
		)
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-cap","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Subtask"}}`+"\n"+
				`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		// 1. Remote import mode (PathRewriter != nil) with renamed parent file.
		remoteProv, ok := providers.New(parser.AgentPrimeAgent, parser.ProviderConfig{
			Roots: []string{sessionsDir, artifactsDir},
			PathRewriter: func(p string) string {
				return p
			},
		})
		require.True(t, ok)
		sources, err := remoteProv.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 2)
		totalOutput := 0
		for _, src := range sources {
			out, parseErr := remoteProv.Parse(t.Context(), parser.ParseRequest{Source: src, Machine: "remote"})
			require.NoError(t, parseErr)
			for _, r := range out.Results {
				totalOutput += r.Result.Session.TotalOutputTokens
			}
		}
		assert.Equal(t, 800, totalOutput, "remote import must discover renamed parent by header ID and suppress child usage")

		// 2. Hosted raw capture captures _prime_parent sidecar and replay suppresses child usage.
		localProv, ok := providers.New(parser.AgentPrimeAgent, parser.ProviderConfig{
			Roots: []string{sessionsDir, artifactsDir},
		})
		require.True(t, ok)
		var childSource parser.SourceRef
		localSources, err := localProv.Discover(t.Context())
		require.NoError(t, err)
		for _, s := range localSources {
			if filepath.Base(s.DisplayPath) == "child.jsonl" {
				childSource = s
			}
		}
		require.NotEmpty(t, childSource.Key)
		validated, supported, err := parser.ResolveRawCapturePlan(t.Context(), localProv, childSource)
		require.NoError(t, err)
		require.True(t, supported)
		require.Len(t, validated.Entries, 2, "raw capture plan must include child transcript and _prime_parent sidecar")

		replayRoot := t.TempDir()
		for _, entry := range validated.Entries {
			rawBytes, readErr := os.ReadFile(entry.LocalPath)
			require.NoError(t, readErr)
			writeSubagentFixtureFile(t, filepath.Join(replayRoot, filepath.FromSlash(entry.Path)), string(rawBytes))
		}
		replayProv, ok := providers.New(parser.AgentPrimeAgent, parser.ProviderConfig{
			Roots: []string{replayRoot},
			PathRewriter: func(p string) string {
				return p
			},
		})
		require.True(t, ok)
		replaySources, err := replayProv.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, replaySources, 1, "_prime_parent sidecar must not be discovered as a standalone session")
		replayOut, err := replayProv.Parse(t.Context(), parser.ParseRequest{Source: replaySources[0], Machine: "hosted"})
		require.NoError(t, err)
		require.Len(t, replayOut.Results, 1)
		assert.Equal(t, 0, replayOut.Results[0].Result.Session.TotalOutputTokens, "hosted replay must match local child attribution suppression")
	})
}

func TestSyncSubagentArchiving_OMORelevanceAndSteadyFreshness(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectsDir := filepath.Join(root, "projects")
	taskPath := filepath.Join(projectsDir, "demo", "senpi-task", "tasks", "task-9.json")
	childPath := filepath.Join(projectsDir, "demo", "senpi-task", "children", "task-9", "sessions", "task-9", "child.jsonl")

	writeSubagentFixtureFile(t, childPath,
		`{"type":"session","version":3,"id":"omo-child-9","timestamp":"2026-06-15T10:00:00Z","cwd":"/workspace/demo"}`+"\n"+
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-06-15T10:00:01Z","message":{"role":"user","content":"Review diff"}}`+"\n"+
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-06-15T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Looks good"}],"model":"claude-sonnet-4-5","usage":{"input":100,"output":25}}}`+"\n",
	)
	writeSubagentFixtureFile(t, taskPath, `{"task_id":"task-9","parent_session_id":"omo-parent-9","name":"Diff check"}`)

	omoProv, ok := providers.New(parser.AgentOMO, parser.ProviderConfig{Roots: []string{projectsDir}})
	require.True(t, ok)
	rel, err := parser.ResolveChangedPathRelevance(t.Context(), omoProv, parser.ChangedPathRequest{Path: taskPath, WatchRoot: projectsDir})
	require.NoError(t, err)
	assert.Equal(t, parser.ChangedPathDataBearing, rel, "OMO tasks/*.json must be classified as data-bearing")

	testDB := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOMO: {projectsDir}},
		Machine:   "local",
	})
	first := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, first.Synced)

	second := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 0, second.Synced, "unchanged OMO child with task metadata must not be rewritten on steady sync")
}

func TestSyncSubagentArchiving_VibeMetaBeforeParentTranscriptAndOpenHandsOlderAncestor(t *testing.T) {
	t.Parallel()

	t.Run("Vibe parent meta.json before parent messages.jsonl refreshes child", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		parentDir := filepath.Join(root, "session_20260613_140000_earlymeta")
		subDir := filepath.Join(parentDir, "agents", "sub_early")
		writeSubagentFixtureFile(t, filepath.Join(subDir, "messages.jsonl"),
			`{"role":"user","content":"Check","message_id":"m1"}`+"\n"+
				`{"role":"assistant","content":"Done.","message_id":"m2"}`+"\n",
		)
		writeSubagentFixtureFile(t, filepath.Join(subDir, "meta.json"), `{"session_id":"vibe-sub-early"}`)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		// Deliver ONLY parent meta.json (no parent messages.jsonl yet) via incremental SyncPathsContext.
		parentMeta := filepath.Join(parentDir, "meta.json")
		writeSubagentFixtureFile(t, parentMeta, `{"session_id":"vibe-parent-early","environment":{"working_directory":"/workspace/vibe-early"}}`)
		require.NoError(t, engine.SyncPathsContext(t.Context(), []string{parentMeta}))

		child, err := testDB.GetSession(t.Context(), "vibe:vibe-sub-early")
		require.NoError(t, err)
		require.NotNil(t, child)
		require.NotNil(t, child.ParentSessionID)
		assert.Equal(t, "vibe:vibe-parent-early", *child.ParentSessionID)
		assert.Equal(t, "/workspace/vibe-early", child.Cwd)
	})

	t.Run("OpenHands removing or backfilling older ancestor base_state refreshes grandchild", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		parentDir := filepath.Join(root, "ohroot")
		childDir := filepath.Join(parentDir, "subagents", "ohchild")
		grandDir := filepath.Join(childDir, "subagents", "ohgrand")

		parentBase := filepath.Join(parentDir, "base_state.json")
		writeSubagentFixtureFile(t, parentBase, `{"id":"ohroot","workspace":{"working_dir":"/workspace/oh-anc"}}`)
		writeSubagentFixtureFile(t, filepath.Join(parentDir, "events", "event-00000.json"),
			`{"id":"e0","timestamp":"2026-06-14T10:00:00Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Root"}]}}`)
		writeSubagentFixtureFile(t, filepath.Join(childDir, "base_state.json"), `{"id":"ohchild"}`)
		writeSubagentFixtureFile(t, filepath.Join(childDir, "events", "event-00000.json"),
			`{"id":"e1","timestamp":"2026-06-14T10:00:01Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Child"}]}}`)
		writeSubagentFixtureFile(t, filepath.Join(grandDir, "base_state.json"), `{"id":"ohgrand"}`)
		grandEvent := filepath.Join(grandDir, "events", "event-00000.json")
		writeSubagentFixtureFile(t, grandEvent,
			`{"id":"e2","timestamp":"2026-06-14T10:00:02Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Grand"}]}}`)

		// Make parent base_state.json strictly older than grandchild events so
		// removing or backfilling it leaves grandchild Size and max MTime identical.
		older := time.Now().Add(-2 * time.Hour)
		require.NoError(t, os.Chtimes(parentBase, older, older))

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		grand, err := testDB.GetSession(t.Context(), "openhands:ohgrand")
		require.NoError(t, err)
		require.NotNil(t, grand)
		assert.Equal(t, "/workspace/oh-anc", grand.Cwd)

		// Remove the older ancestor base_state.json and run full sync: grandchild must refresh.
		require.NoError(t, os.Remove(parentBase))
		engine.SyncAll(t.Context(), nil)

		grand, err = testDB.GetSession(t.Context(), "openhands:ohgrand")
		require.NoError(t, err)
		require.NotNil(t, grand)
		assert.Empty(t, grand.Cwd, "removing older ancestor base_state.json must refresh grandchild cwd")

		// Backfill an older ancestor base_state.json with a new cwd and run full sync.
		writeSubagentFixtureFile(t, parentBase, `{"id":"ohroot","workspace":{"working_dir":"/workspace/oh-new"}}`)
		require.NoError(t, os.Chtimes(parentBase, older, older))
		engine.SyncAll(t.Context(), nil)

		grand, err = testDB.GetSession(t.Context(), "openhands:ohgrand")
		require.NoError(t, err)
		require.NotNil(t, grand)
		assert.Equal(t, "/workspace/oh-new", grand.Cwd, "backfilling older ancestor base_state.json must refresh grandchild cwd")
	})
}

func TestSyncSubagentArchiving_Round3EdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("Prime parent removed and child truncated to header preserves archived child messages", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		parentPath := filepath.Join(sessionsDir, "prime-trunc-child.jsonl")
		childPath := filepath.Join(artifactsDir, "prime-trunc-child", "c1", "child.jsonl")

		writeSubagentFixtureFile(t, parentPath,
			`{"type":"session","version":3,"id":"prime-trunc-child","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
				`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n"+
				`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","aggregateUsage":{"input":800,"output":800}}`+"\n",
		)
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-trunc","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Keep this child turn"}}`+"\n"+
				`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Child answer"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		require.NoError(t, os.Remove(parentPath))
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-trunc","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n",
		)
		engine.SyncAll(t.Context(), nil)

		msgs, err := testDB.GetMessages(t.Context(), "prime-agent:prime-child-trunc", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, msgs, 2, "truncating child to header after parent removal must preserve archived child messages")
		assert.Equal(t, "Keep this child turn", msgs[0].Content)
	})

	t.Run("Prime parent truncated to header preserves child attribution suppression", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		parentPath := filepath.Join(sessionsDir, "prime-trunc-parent.jsonl")
		childPath := filepath.Join(artifactsDir, "prime-trunc-parent", "c1", "child.jsonl")

		writeSubagentFixtureFile(t, parentPath,
			`{"type":"session","version":3,"id":"prime-trunc-parent","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
				`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n"+
				`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","aggregateUsage":{"input":800,"output":800}}`+"\n",
		)
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-tp","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Subtask"}}`+"\n"+
				`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		// Truncate parent to header only: archived parent retains 800 tokens,
		// so child must stay suppressed and daily total must remain 800.
		writeSubagentFixtureFile(t, parentPath,
			`{"type":"session","version":3,"id":"prime-trunc-parent","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n",
		)
		engine.SyncAll(t.Context(), nil)

		usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, usage.Totals.OutputTokens, "truncating parent to header must not restore child tokens")
	})

	t.Run("Prime raw capture changed-path fans out parent updates to artifact children", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		parentPath := filepath.Join(sessionsDir, "prime-rc-fan.jsonl")
		childPath := filepath.Join(artifactsDir, "prime-rc-fan", "c1", "child.jsonl")

		writeSubagentFixtureFile(t, parentPath,
			`{"type":"session","version":3,"id":"prime-rc-fan","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"a1","parentId":null,"timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n",
		)
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-rc","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"ca1","parentId":null,"timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		prov, ok := providers.New(parser.AgentPrimeAgent, parser.ProviderConfig{
			Roots: []string{sessionsDir, artifactsDir},
		})
		require.True(t, ok)
		rcSrc, ok := prov.(parser.RawCaptureSourceProvider)
		require.True(t, ok)
		got, err := rcSrc.RawCaptureSourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: parentPath})
		require.NoError(t, err)
		require.Len(t, got, 2, "parent raw-capture change must recapture both parent and artifact child")
	})

	t.Run("Prime configuring only session-artifacts ignores unconfigured sibling sessions dir", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-unconf.jsonl"),
			`{"type":"session","version":3,"id":"prime-unconf","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"a1","parentId":null,"timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":100,"output":100}}}`+"\n"+
				`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","aggregateUsage":{"input":800,"output":800}}`+"\n",
		)
		childPath := filepath.Join(artifactsDir, "prime-unconf", "c1", "child.jsonl")
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-unconf","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"ca1","parentId":null,"timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {artifactsDir}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 700, usage.Totals.OutputTokens, "unconfigured sibling sessions dir must not suppress child usage")

		prov, ok := providers.New(parser.AgentPrimeAgent, parser.ProviderConfig{Roots: []string{artifactsDir}})
		require.True(t, ok)
		sources, err := prov.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), prov, sources[0])
		require.NoError(t, err)
		require.True(t, supported)
		assert.Len(t, plan.Entries, 1, "raw capture must not pull unconfigured sibling parent transcript")
	})

	t.Run("Vibe same-size older parent meta.json edit refreshes subagent", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		parentDir := filepath.Join(root, "session_20260613_150000_samesize")
		subDir := filepath.Join(parentDir, "agents", "sub_ss")
		parentMeta := filepath.Join(parentDir, "meta.json")
		writeSubagentFixtureFile(t, parentMeta, `{"session_id":"vibe-ss-p1","environment":{"working_directory":"/workspace/dir-aaa"}}`)
		writeSubagentFixtureFile(t, filepath.Join(subDir, "messages.jsonl"),
			`{"role":"user","content":"Check","message_id":"m1"}`+"\n"+
				`{"role":"assistant","content":"Done.","message_id":"m2"}`+"\n",
		)
		writeSubagentFixtureFile(t, filepath.Join(subDir, "meta.json"), `{"session_id":"vibe-ss-c1"}`)
		older := time.Now().Add(-2 * time.Hour)
		require.NoError(t, os.Chtimes(parentMeta, older, older))

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		// Rewrite parent meta.json with the EXACT same byte length and same older mtime.
		writeSubagentFixtureFile(t, parentMeta, `{"session_id":"vibe-ss-p1","environment":{"working_directory":"/workspace/dir-bbb"}}`)
		require.NoError(t, os.Chtimes(parentMeta, older, older))
		engine.SyncAll(t.Context(), nil)

		child, err := testDB.GetSession(t.Context(), "vibe:vibe-ss-c1")
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.Equal(t, "/workspace/dir-bbb", child.Cwd, "same-size older parent meta.json edit must refresh Vibe subagent")
	})

	t.Run("OpenHands parent base_state.json without parent events refreshes nested child", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		parentDir := filepath.Join(root, "ohnoevents")
		childDir := filepath.Join(parentDir, "subagents", "ohonlychild")
		writeSubagentFixtureFile(t, filepath.Join(childDir, "base_state.json"), `{"id":"ohonlychild"}`)
		writeSubagentFixtureFile(t, filepath.Join(childDir, "events", "event-00000.json"),
			`{"id":"e1","timestamp":"2026-06-14T10:00:01Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Child"}]}}`)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)

		// Deliver ONLY parent base_state.json (no parent events/ directory) via SyncPathsContext.
		parentBase := filepath.Join(parentDir, "base_state.json")
		writeSubagentFixtureFile(t, parentBase, `{"id":"ohnoevents","workspace":{"working_dir":"/workspace/oh-noevents"}}`)
		require.NoError(t, engine.SyncPathsContext(t.Context(), []string{parentBase}))

		child, err := testDB.GetSession(t.Context(), "openhands:ohonlychild")
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.Equal(t, "/workspace/oh-noevents", child.Cwd, "parent base_state.json without parent events/ must still refresh nested child")
	})

	t.Run("Prime late attribution after child truncation preserves archived child messages without double-counting", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionsDir := filepath.Join(root, "sessions")
		artifactsDir := filepath.Join(root, "session-artifacts")
		parentPath := filepath.Join(sessionsDir, "prime-late-trunc.jsonl")
		childPath := filepath.Join(artifactsDir, "prime-late-trunc", "c1", "child.jsonl")

		parentBase := `{"type":"session","version":3,"id":"prime-late-trunc","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
			`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
			`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":100,"output":100}}}` + "\n"
		writeSubagentFixtureFile(t, parentPath, parentBase)
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-lt","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
				`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Keep child prompt"}}`+"\n"+
				`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Keep child reply"}],"model":"intellect-3","usage":{"input":700,"output":700}}}`+"\n",
		)

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
			Machine:   "local",
		})
		engine.SyncAll(t.Context(), nil)
		u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, u1.Totals.OutputTokens)

		// Stage 2: truncate child to header only.
		writeSubagentFixtureFile(t, childPath,
			`{"type":"session","version":3,"id":"prime-child-lt","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n",
		)
		engine.SyncAll(t.Context(), nil)
		u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, u2.Totals.OutputTokens)

		// Stage 3: parent gains child_usage_attributed (via incremental parent update).
		writeSubagentFixtureFile(t, parentPath, parentBase+
			`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","aggregateUsage":{"input":800,"output":800}}`+"\n",
		)
		require.NoError(t, engine.SyncPathsContext(t.Context(), []string{parentPath}))

		u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, u3.Totals.OutputTokens, "late parent attribution on truncated child must not double-count usage")

		msgs, err := testDB.GetMessages(t.Context(), "prime-agent:prime-child-lt", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, msgs, 2, "archived child messages must survive late attribution")
		assert.Equal(t, "Keep child prompt", msgs[0].Content)

		// Stage 4: subsequent full sync stays at 800 and preserves messages.
		engine.SyncAll(t.Context(), nil)
		u4, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		assert.Equal(t, 800, u4.Totals.OutputTokens)
	})

	t.Run("Prime pruned v294 parent without attribution marker preserves legitimate child usage", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-upg-parent.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-upg-parent", "c1", "child.jsonl")

				// Modern Prime Agent session whose parent never attributed child usage.
				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-upg-parent","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run child"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":100,"output":50,"cacheRead":10,"cacheWrite":5}}}`+"\n",
				)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-upg-child","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Subtask"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Child done"}],"model":"intellect-3","usage":{"input":20,"output":6,"cacheRead":5,"cacheWrite":2}}}`+"\n",
				)

				// Simulate a v294 archive: only the parent was synced (without session-artifacts)
				// and without v295 SourceVersion attribution markers.
				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				v294Engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir}},
					Machine:   "local",
				})
				v294Engine.SyncAll(t.Context(), nil)
				require.NoError(t, testDB.Update(t.Context(), func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 294, source_version = '' WHERE id = 'prime-agent:prime-upg-parent'`); err != nil {
						return err
					}
					return db.WriteUserVersion(t.Context(), tx, 294)
				}))

				before, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 50, before.Totals.OutputTokens)

				// Prune parent transcript from disk BEFORE upgrading to DataVersion 295.
				require.NoError(t, os.Remove(parentPath))
				require.NoError(t, testDB.Update(t.Context(), func(tx *sql.Tx) error {
					return db.AdvanceDataVersion(t.Context(), tx, db.DataVersion)
				}))

				upgradedEngine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				upgradedEngine.SyncAll(t.Context(), nil)
				second := upgradedEngine.SyncAll(t.Context(), nil)
				assert.Zero(t, second.Synced, "second sync after pruned-parent upgrade must stay steady")

				after, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 56, after.Totals.OutputTokens, "pruned v294 parent without explicit attribution must preserve legitimate child usage")

				child, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-upg-child")
				require.NoError(t, err)
				require.NotNil(t, child)
				assert.Equal(t, 6, child.TotalOutputTokens)
				assert.Empty(t, child.SourceVersion)
			})
		}
	})

	t.Run("Prime child pruned before late attribution reconciles archived child usage", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-pruned-child.jsonl")
				child1Path := filepath.Join(artifactsDir, "prime-pruned-child", "c1", "child.jsonl")
				child2Path := filepath.Join(artifactsDir, "prime-pruned-child", "c2", "child.jsonl")

				parentBase := `{"type":"session","version":3,"id":"prime-pruned-child","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run children"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Running"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase)
				writeSubagentFixtureFile(t, child1Path,
					`{"type":"session","version":3,"id":"prime-child-deleted","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Deleted child prompt"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Deleted child reply"}],"model":"intellect-3","usage":{"input":20,"output":6,"cacheRead":5,"cacheWrite":2}}}`+"\n",
				)
				// Second sibling child was interrupted before its usage reached the parent.
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-child-kept","timestamp":"2026-08-06T12:00:06Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:06Z","message":{"role":"user","content":"Kept sibling prompt"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Kept sibling reply"}],"model":"intellect-3","usage":{"input":40,"output":9}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				// Initial total: parent 1 + child1 6 + child2 9 = 16.
				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u1.Totals.OutputTokens)

				// Prune child1 transcript from disk BEFORE parent records attribution.
				require.NoError(t, os.Remove(child1Path))

				// Parent appends child_usage_attributed for child1 only.
				writeSubagentFixtureFile(t, parentPath, parentBase+
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6,"cacheRead":5,"cacheWrite":2},"aggregateUsage":{"input":30,"output":7,"cacheRead":5,"cacheWrite":2}}`+"\n",
				)
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{parentPath}))

				// Total must stay 16 (parent 7 + child1 0 + child2 9), NOT 22!
				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u2.Totals.OutputTokens, "late parent attribution must zero deleted archived child usage while keeping unattributed sibling")

				// Subsequent full sync stays at 16 and preserves deleted child's archived messages.
				engine.SyncAll(t.Context(), nil)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u3.Totals.OutputTokens)

				child1, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-child-deleted")
				require.NoError(t, err)
				require.NotNil(t, child1)
				assert.Equal(t, 0, child1.TotalOutputTokens)
				assert.Equal(t, "prime-parent-attributed:1:20:6:5:2", child1.SourceVersion)

				child2, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-child-kept")
				require.NoError(t, err)
				require.NotNil(t, child2)
				assert.Equal(t, 9, child2.TotalOutputTokens)
				assert.Empty(t, child2.SourceVersion)

				if mode == config.ArchiveContentFull {
					msgs, err := testDB.GetMessages(t.Context(), "prime-agent:prime-child-deleted", 0, 10, true)
					require.NoError(t, err)
					require.Len(t, msgs, 2, "deleted child's archived messages must survive late attribution")
					assert.Equal(t, "Deleted child prompt", msgs[0].Content)
				}
			})
		}
	})
}

func TestSyncSubagentArchiving_Round4PrimeAttributionEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("partially truncated child preserves archived messages across late parent attribution", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-part-trunc.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-part-trunc", "c1", "child.jsonl")

				parentBase := `{"type":"session","version":3,"id":"prime-part-trunc","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run child"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-child-part-trunc","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child prompt"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Saved child reply"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				// Cut the final assistant JSON line short (leaving 1 valid message
				// instead of 2), then append parent attribution.
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-child-part-trunc","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child prompt"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Saved child`,
				)
				writeSubagentFixtureFile(t, parentPath, parentBase+
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, usage.Totals.OutputTokens)

				child, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-child-part-trunc")
				require.NoError(t, err)
				require.NotNil(t, child)
				assert.Equal(t, 2, child.MessageCount, "archived child message count must not shrink on partial truncation")
				assert.Equal(t, 0, child.TotalOutputTokens)

				if mode == config.ArchiveContentFull {
					msgs, err := testDB.GetMessages(t.Context(), child.ID, 0, 10, true)
					require.NoError(t, err)
					require.Len(t, msgs, 2, "saved assistant reply must survive partial child truncation + late attribution")
					assert.Equal(t, "Saved child reply", msgs[1].Content)
				}
			})
		}
	})

	t.Run("pruned parent preserves interrupted sibling when one of two identical children was attributed", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-pruned-sib.jsonl")
				child1Path := filepath.Join(artifactsDir, "prime-pruned-sib", "c1", "child.jsonl")
				child2Path := filepath.Join(artifactsDir, "prime-pruned-sib", "c2", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-pruned-sib","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run two"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Running"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				writeSubagentFixtureFile(t, child1Path,
					`{"type":"session","version":3,"id":"prime-sib-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"First"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				// Remove parent, then discover the interrupted second 6-token child.
				require.NoError(t, os.Remove(parentPath))
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-sib-2","timestamp":"2026-08-06T12:00:06Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:06Z","message":{"role":"user","content":"Second"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Interrupted"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 13, usage.Totals.OutputTokens, "pruned parent budget already consumed by child 1 must not suppress interrupted sibling child 2")
			})
		}
	})

	t.Run("partial attribution survives parent pruning and later child growth keeps new tokens", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-partial.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-partial", "c1", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-partial","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				childStage1 := `{"type":"session","version":3,"id":"prime-child-partial","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Step 1"}}` + "\n" +
					`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Turn 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}` + "\n" +
					`{"type":"message","id":"cu2","parentId":"ca1","timestamp":"2026-08-06T12:00:06Z","message":{"role":"user","content":"Step 2"}}` + "\n" +
					`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Turn 2"}],"model":"intellect-3","usage":{"input":30,"output":9}}}` + "\n"
				writeSubagentFixtureFile(t, childPath, childStage1)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				// Parent (7) + unattributed turn 2 (9) = 16.
				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u1.Totals.OutputTokens)

				// Prune parent: turn 1 stays suppressed, turn 2 stays counted -> 16 (not 22).
				require.NoError(t, os.Remove(parentPath))
				engine.SyncAll(t.Context(), nil)
				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u2.Totals.OutputTokens)

				// Child grows with a new 9-token turn after parent pruning -> 25 (not 7 or 31).
				writeSubagentFixtureFile(t, childPath, childStage1+
					`{"type":"message","id":"cu3","parentId":"ca2","timestamp":"2026-08-06T12:00:08Z","message":{"role":"user","content":"Step 3"}}`+"\n"+
					`{"type":"message","id":"ca3","parentId":"cu3","timestamp":"2026-08-06T12:00:09Z","message":{"role":"assistant","content":[{"type":"text","text":"Turn 3"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 25, u3.Totals.OutputTokens)
			})
		}
	})

	t.Run("full rebuild reconciles removed or header-truncated archived child after late attribution", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			for _, childState := range []string{"removed", "header-only"} {
				t.Run(string(mode)+"/"+childState, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					sessionsDir := filepath.Join(root, "sessions")
					artifactsDir := filepath.Join(root, "session-artifacts")
					parentPath := filepath.Join(sessionsDir, "prime-rebuild.jsonl")
					childPath := filepath.Join(artifactsDir, "prime-rebuild", "c1", "child.jsonl")

					parentBase := `{"type":"session","version":3,"id":"prime-rebuild","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
					writeSubagentFixtureFile(t, parentPath, parentBase)
					writeSubagentFixtureFile(t, childPath,
						`{"type":"session","version":3,"id":"prime-child-rebuild","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Rebuild child prompt"}}`+"\n"+
							`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Rebuild child reply"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
					)

					testDB := dbtest.OpenTestDB(t)
					testDB.SetArchiveContent(mode)
					engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
						Machine:   "local",
					})
					engine.SyncAll(t.Context(), nil)

					if childState == "removed" {
						require.NoError(t, os.Remove(childPath))
					} else {
						writeSubagentFixtureFile(t, childPath,
							`{"type":"session","version":3,"id":"prime-child-rebuild","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n",
						)
					}
					writeSubagentFixtureFile(t, parentPath, parentBase+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
					)

					resyncStats := engine.ResyncAll(t.Context(), nil)
					require.False(t, resyncStats.Aborted)

					usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 7, usage.Totals.OutputTokens, "rebuild must not restore 6 duplicate tokens on archived child")

					if mode == config.ArchiveContentFull {
						msgs, err := testDB.GetMessages(t.Context(), "prime-agent:prime-child-rebuild", 0, 10, true)
						require.NoError(t, err)
						require.Len(t, msgs, 2, "rebuild must preserve archived child messages")
					}
				})
			}
		}
	})

	t.Run("identical-token siblings arriving in separate discovery passes keep one unattributed", func(t *testing.T) {
		t.Parallel()
		for _, arrivalOrder := range []string{"earlier-second", "later-second"} {
			t.Run(arrivalOrder, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-dup-pass.jsonl")
				child1Path := filepath.Join(artifactsDir, "prime-dup-pass", "c1", "child.jsonl")
				child2Path := filepath.Join(artifactsDir, "prime-dup-pass", "c2", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-dup-pass","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				writeSubagentFixtureFile(t, child1Path,
					`{"type":"session","version":3,"id":"prime-dup-1","timestamp":"2026-08-06T12:00:05Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:05Z","message":{"role":"user","content":"Child 1"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u1.Totals.OutputTokens)

				tsStart, tsEnd := "2026-08-06T12:00:07Z", "2026-08-06T12:00:08Z"
				if arrivalOrder == "earlier-second" {
					tsStart, tsEnd = "2026-08-06T12:00:03Z", "2026-08-06T12:00:04Z"
				}
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-dup-2","timestamp":"`+tsStart+`","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"`+tsStart+`","message":{"role":"user","content":"Child 2"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"`+tsEnd+`","message":{"role":"assistant","content":[{"type":"text","text":"Done 2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 13, u2.Totals.OutputTokens, "only one identical-token sibling may be suppressed against a single parent attribution")
			})
		}
	})
}

func TestSyncSubagentArchiving_Round5PrimeAttributionEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("pruned or header-truncated attributed sibling does not suppress surviving sibling across sync and rebuild", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			for _, lossKind := range []string{"removed", "header-truncated"} {
				t.Run(string(mode)+"/"+lossKind, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					sessionsDir := filepath.Join(root, "sessions")
					artifactsDir := filepath.Join(root, "session-artifacts")
					parentPath := filepath.Join(sessionsDir, "prime-r5-sib.jsonl")
					child1Path := filepath.Join(artifactsDir, "prime-r5-sib", "c1", "child.jsonl")
					child2Path := filepath.Join(artifactsDir, "prime-r5-sib", "c2", "child.jsonl")

					writeSubagentFixtureFile(t, parentPath,
						`{"type":"session","version":3,"id":"prime-r5-sib","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
							`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
							`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
					)
					writeSubagentFixtureFile(t, child1Path,
						`{"type":"session","version":3,"id":"prime-r5-sib-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child 1"}}`+"\n"+
							`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
					)
					writeSubagentFixtureFile(t, child2Path,
						`{"type":"session","version":3,"id":"prime-r5-sib-2","timestamp":"2026-08-06T12:00:05Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:05Z","message":{"role":"user","content":"Child 2"}}`+"\n"+
							`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
					)

					testDB := dbtest.OpenTestDB(t)
					testDB.SetArchiveContent(mode)
					engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
						Machine:   "local",
					})
					engine.SyncAll(t.Context(), nil)

					u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 13, u1.Totals.OutputTokens)

					if lossKind == "removed" {
						require.NoError(t, os.Remove(child1Path))
					} else {
						writeSubagentFixtureFile(t, child1Path, `{"type":"session","version":3,"id":"prime-r5-sib-1"`+"\n")
					}

					engine.SyncAll(t.Context(), nil)
					u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 13, u2.Totals.OutputTokens, "surviving sibling must keep its 6 tokens after attributed sibling is "+lossKind)

					resyncStats := engine.ResyncAll(t.Context(), nil)
					require.False(t, resyncStats.Aborted)
					u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 13, u3.Totals.OutputTokens, "rebuild must keep surviving sibling's 6 tokens")
				})
			}
		}
	})

	t.Run("two identical children introduced together during rebuild against pruned attributed parent share budget cleanly", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r5-budget.jsonl")
				child1Path := filepath.Join(artifactsDir, "prime-r5-budget", "c1", "child.jsonl")
				child2Path := filepath.Join(artifactsDir, "prime-r5-budget", "c2", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r5-budget","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				require.NoError(t, os.Remove(parentPath))
				writeSubagentFixtureFile(t, child1Path,
					`{"type":"session","version":3,"id":"prime-r5-budget-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child 1"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-r5-budget-2","timestamp":"2026-08-06T12:00:05Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:05Z","message":{"role":"user","content":"Child 2"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)

				usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 13, usage.Totals.OutputTokens, "only one child may consume the pruned parent's 6-token budget during rebuild")
			})
		}
	})

	t.Run("partially truncated parent keeps child attribution suppressed on sync", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r5-parttrunc.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r5-parttrunc", "c1", "child.jsonl")

				parentTruncated := `{"type":"session","version":3,"id":"prime-r5-parttrunc","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentTruncated+
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r5-parttrunc-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u1.Totals.OutputTokens)

				// Truncate parent after its first user message.
				writeSubagentFixtureFile(t, parentPath, parentTruncated)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u2.Totals.OutputTokens, "partially truncated parent must not double-count child tokens on sync")
			})
		}
	})

	t.Run("prompt-only child restoring assistant reply after parent pruning consumes remaining budget", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r5-restore.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r5-restore", "c1", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r5-restore","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				childPromptOnly := `{"type":"session","version":3,"id":"prime-r5-restore-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}` + "\n"
				writeSubagentFixtureFile(t, childPath, childPromptOnly)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				require.NoError(t, os.Remove(parentPath))
				writeSubagentFixtureFile(t, childPath, childPromptOnly+
					`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				usage, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, usage.Totals.OutputTokens, "restored child reply must consume the pruned parent's remaining attribution budget")
			})
		}
	})
}

func TestSyncSubagentArchiving_Round6PrimeAttributionEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("survivor child written with parent before attributed sibling keeps its tokens", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r6-order.jsonl")
				child1Path := filepath.Join(artifactsDir, "prime-r6-order", "c1", "child.jsonl")
				child2Path := filepath.Join(artifactsDir, "prime-r6-order", "c2", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r6-order","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				writeSubagentFixtureFile(t, child1Path,
					`{"type":"session","version":3,"id":"prime-r6-order-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child 1"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-r6-order-2","timestamp":"2026-08-06T12:00:05Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:05Z","message":{"role":"user","content":"Child 2"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})

				// Force survivor-first order: write child2 and parent before child1
				// while child1 already exists on disk.
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{child2Path}))
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{parentPath}))
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{child1Path}))

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 13, u1.Totals.OutputTokens, "survivor-first write order must keep survivor's 6 tokens")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 13, u2.Totals.OutputTokens, "rebuild must keep survivor's 6 tokens")
			})
		}
	})

	t.Run("partially truncated parent retaining first of two attributions keeps second attribution suppressed", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r6-twoattr.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r6-twoattr", "c1", "child.jsonl")

				parentPrefix := `{"type":"session","version":3,"id":"prime-r6-twoattr","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Part 1"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n" +
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}` + "\n"
				parentFull := parentPrefix +
					`{"type":"message","id":"a2","parentId":"att-1","timestamp":"2026-08-06T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Part 2"}],"model":"intellect-3","usage":{"input":15,"output":2}}}` + "\n" +
					`{"type":"child_usage_attributed","id":"att-2","parentId":"a2","timestamp":"2026-08-06T12:00:09Z","targetId":"a2","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":45,"output":11}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentFull)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r6-twoattr-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"ca1","timestamp":"2026-08-06T12:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 2"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 18, u1.Totals.OutputTokens)

				// Truncate parent after the first attribution record.
				writeSubagentFixtureFile(t, parentPath, parentPrefix)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 18, u2.Totals.OutputTokens, "partial parent truncation must retain archived second attribution")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 18, u3.Totals.OutputTokens, "rebuild must retain archived second attribution")
			})
		}
	})

	t.Run("attribution-only parent truncation preserves parent tokens even when child refreshes first", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r6-attronly.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r6-attronly", "c1", "child.jsonl")

				parentWithoutAttr := `{"type":"session","version":3,"id":"prime-r6-attronly","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentWithoutAttr+
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r6-attronly-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u1.Totals.OutputTokens)

				// Drop only the trailing child_usage_attributed line; message count stays 2.
				// Refresh the child session explicitly before the parent session.
				writeSubagentFixtureFile(t, parentPath, parentWithoutAttr)
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "prime-agent:prime-r6-attronly-1"))
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "prime-agent:prime-r6-attronly"))

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u2.Totals.OutputTokens, "attribution-only truncation must preserve parent attribution and total tokens")

				engine.SyncAll(t.Context(), nil)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u3.Totals.OutputTokens, "subsequent sync must keep total tokens at 7")
			})
		}
	})

	t.Run("restored second attributed reply after parent pruning stays suppressed", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r6-reply2.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r6-reply2", "c1", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r6-reply2","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-2","parentId":"att-1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":60,"output":16}}`+"\n",
				)
				childOneReply := `{"type":"session","version":3,"id":"prime-r6-reply2-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}` + "\n" +
					`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}` + "\n"
				writeSubagentFixtureFile(t, childPath, childOneReply)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u1.Totals.OutputTokens)

				require.NoError(t, os.Remove(parentPath))
				writeSubagentFixtureFile(t, childPath, childOneReply+
					`{"type":"message","id":"ca2","parentId":"ca1","timestamp":"2026-08-06T12:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 2"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u2.Totals.OutputTokens, "restored second attributed reply must stay suppressed against pruned parent")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u3.Totals.OutputTokens, "rebuild must keep restored second reply suppressed")
			})
		}
	})

	t.Run("pruned parent does not suppress later unrelated smaller sibling before original reply returns", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r6-unrel.jsonl")
				child1Path := filepath.Join(artifactsDir, "prime-r6-unrel", "c1", "child.jsonl")
				child2Path := filepath.Join(artifactsDir, "prime-r6-unrel", "c2", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r6-unrel","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				child1PromptOnly := `{"type":"session","version":3,"id":"prime-r6-unrel-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child 1"}}` + "\n"
				writeSubagentFixtureFile(t, child1Path, child1PromptOnly)
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-r6-unrel-2","timestamp":"2026-08-06T12:00:11Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:11Z","message":{"role":"user","content":"Child 2"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:12Z","message":{"role":"assistant","content":[{"type":"text","text":"Unrelated"}],"model":"intellect-3","usage":{"input":10,"output":3}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 10, u1.Totals.OutputTokens)

				require.NoError(t, os.Remove(parentPath))
				// Force child2 refresh while parent is pruned.
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-r6-unrel-2","timestamp":"2026-08-06T12:00:11Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:11Z","message":{"role":"user","content":"Child 2"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:12Z","message":{"role":"assistant","content":[{"type":"text","text":"Unrelated refreshed"}],"model":"intellect-3","usage":{"input":10,"output":3}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 10, u2.Totals.OutputTokens, "unrelated later 3-token sibling must not consume parent's 6-token attribution")

				// Now original 6-token reply returns on child1.
				writeSubagentFixtureFile(t, child1Path, child1PromptOnly+
					`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 10, u3.Totals.OutputTokens, "returning 6-token reply must consume the 6-token attribution while unrelated sibling keeps its 3 tokens")
			})
		}
	})

	t.Run("remote host prefix matches local accounting for identical attributed children across passes", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r6-remote.jsonl")
				child1Path := filepath.Join(artifactsDir, "prime-r6-remote", "c1", "child.jsonl")
				child2Path := filepath.Join(artifactsDir, "prime-r6-remote", "c2", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r6-remote","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-2","parentId":"att-1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":50,"output":13}}`+"\n",
				)
				writeSubagentFixtureFile(t, child1Path,
					`{"type":"session","version":3,"id":"prime-r6-remote-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child 1"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "remote-host",
					IDPrefix:  "remote-host~",
				})
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 13, u1.Totals.OutputTokens)

				// Pass 2: introduce the second identical attributed child.
				writeSubagentFixtureFile(t, child2Path,
					`{"type":"session","version":3,"id":"prime-r6-remote-2","timestamp":"2026-08-06T12:00:06Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu2","parentId":null,"timestamp":"2026-08-06T12:00:06Z","message":{"role":"user","content":"Child 2"}}`+"\n"+
						`{"type":"message","id":"ca2","parentId":"cu2","timestamp":"2026-08-06T12:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Done 2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 13, u2.Totals.OutputTokens, "remote host prefix must not duplicate disk sibling and unsuppress second attributed child")
			})
		}
	})
}

func TestSyncSubagentArchiving_Round7PrimeAndReasonixEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("pruning multi-turn attributed sibling A does not restore sibling B tokens", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r7-sib.jsonl")
				childAPath := filepath.Join(artifactsDir, "prime-r7-sib", "ca", "child.jsonl")
				childBPath := filepath.Join(artifactsDir, "prime-r7-sib", "cb", "child.jsonl")

				// Parent own 1 + B(3) + A(6) + A(9) = 19 output tokens.
				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r7-sib","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-b","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":10,"output":3},"aggregateUsage":{"input":20,"output":4}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-a1","parentId":"att-b","timestamp":"2026-08-06T12:00:07Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":40,"output":10}}`+"\n"+
						`{"type":"child_usage_attributed","id":"att-a2","parentId":"att-a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":70,"output":19}}`+"\n",
				)
				writeSubagentFixtureFile(t, childAPath,
					`{"type":"session","version":3,"id":"prime-r7-sib-a","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cau1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child A"}}`+"\n"+
						`{"type":"message","id":"caa1","parentId":"cau1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"A1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n"+
						`{"type":"message","id":"caa2","parentId":"caa1","timestamp":"2026-08-06T12:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"A2"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
				)
				writeSubagentFixtureFile(t, childBPath,
					`{"type":"session","version":3,"id":"prime-r7-sib-b","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cbu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child B"}}`+"\n"+
						`{"type":"message","id":"cba1","parentId":"cbu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"B1"}],"model":"intellect-3","usage":{"input":10,"output":3}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 19, u1.Totals.OutputTokens)

				require.NoError(t, os.Remove(childAPath))
				engine.SyncAll(t.Context(), nil)
				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 19, u2.Totals.OutputTokens, "pruning A must not restore B's attributed tokens")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 19, u3.Totals.OutputTokens, "rebuild must keep total at 19")
			})
		}
	})

	t.Run("refreshing child against unarchived parent attribution before parent pruning preserves 7 tokens", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r7-unarch.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r7-unarch", "c1", "child.jsonl")

				parentBase := `{"type":"session","version":3,"id":"prime-r7-unarch","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r7-unarch-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u1.Totals.OutputTokens)

				// Append parent attribution on disk, refresh ONLY child, then prune parent before parent syncs.
				writeSubagentFixtureFile(t, parentPath, parentBase+
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:09Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "prime-agent:prime-r7-unarch-1"))
				require.NoError(t, os.Remove(parentPath))
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u2.Totals.OutputTokens, "unarchived parent attribution must not suppress child before parent commits")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u3.Totals.OutputTokens, "rebuild must preserve 7 tokens")
			})
		}
	})

	t.Run("removing parent attribution and appending new parent turn after child pruning retains 11 tokens", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r7-remapp.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r7-remapp", "c1", "child.jsonl")

				parentBase := `{"type":"session","version":3,"id":"prime-r7-remapp","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase+
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
				)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r7-remapp-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				// Keep an unrelated clean session on disk so ResyncAll swaps
				// the rebuilt DB and exercises orphan copy + reconciliation.
				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r7-remapp-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r7-remapp-anchor","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)
				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u1.Totals.OutputTokens)

				// Prune child, remove parent attribution, and append a new 4-token parent turn.
				require.NoError(t, os.Remove(childPath))
				writeSubagentFixtureFile(t, parentPath, parentBase+
					`{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-08-06T12:00:10Z","message":{"role":"user","content":"Next"}}`+"\n"+
					`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-08-06T12:00:11Z","message":{"role":"assistant","content":[{"type":"text","text":"Followup"}],"model":"intellect-3","usage":{"input":15,"output":4}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u2.Totals.OutputTokens, "must preserve archived 6-token attribution alongside new 4-token parent turn")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u3.Totals.OutputTokens, "rebuild must retain 11 tokens")
			})
		}
	})

	t.Run("rebuild does not apply rejected parent attribution after child pruning", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r7-reject.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r7-reject", "c1", "child.jsonl")

				parentFirstTurn := `{"type":"session","version":3,"id":"prime-r7-reject","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"First"}],"model":"intellect-3","usage":{"input":10,"output":2}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentFirstTurn+
					`{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-08-06T12:00:06Z","message":{"role":"user","content":"Second"}}`+"\n"+
					`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-08-06T12:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Second reply"}],"model":"intellect-3","usage":{"input":15,"output":3}}}`+"\n",
				)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r7-reject-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r7-reject-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r7-reject-anchor","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)
				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u1.Totals.OutputTokens)

				// Prune child and replace parent's final turn with an attribution on a1.
				require.NoError(t, os.Remove(childPath))
				writeSubagentFixtureFile(t, parentPath, parentFirstTurn+
					`{"type":"child_usage_attributed","id":"att-1","parentId":"a1","timestamp":"2026-08-06T12:00:08Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":8}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u2.Totals.OutputTokens, "ordinary sync must preserve 11 tokens")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u3.Totals.OutputTokens, "rebuild must not apply rejected on-disk parent attribution")
			})
		}
	})

	t.Run("child truncation followed by different reply restoring message count retains both replies", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(string(mode), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r7-diverge.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r7-diverge", "c1", "child.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r7-diverge","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-06T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n",
				)
				childPrefix := `{"type":"session","version":3,"id":"prime-r7-diverge-1","timestamp":"2026-08-06T12:00:03Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-06T12:00:03Z","message":{"role":"user","content":"Child"}}` + "\n"
				writeSubagentFixtureFile(t, childPath, childPrefix+
					`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-06T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Archived reply"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
				)

				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r7-diverge-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r7-diverge-anchor","timestamp":"2026-08-06T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-06T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)
				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 10, u1.Totals.OutputTokens)

				// Prune parent, truncate child, then append a different 10-token reply restoring message count 2.
				require.NoError(t, os.Remove(parentPath))
				writeSubagentFixtureFile(t, childPath, childPrefix)
				engine.SyncAll(t.Context(), nil)
				writeSubagentFixtureFile(t, childPath, childPrefix+
					`{"type":"message","id":"ca2","parentId":"cu1","timestamp":"2026-08-06T12:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"Different reply"}],"model":"intellect-3","usage":{"input":35,"output":10}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 20, u2.Totals.OutputTokens, "must preserve archived 9-token reply alongside new 10-token reply")
				childAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r7-diverge-1")
				require.NoError(t, err)
				require.NotNil(t, childAfter)
				assert.Equal(t, 3, childAfter.MessageCount, "divergent reply to existing prompt must report 3 messages")
				assert.Equal(t, 1, childAfter.UserMessageCount, "divergent reply to existing prompt must report 1 user prompt")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 20, u3.Totals.OutputTokens, "rebuild must retain 20 tokens without erasing or duplicating replies")
			})
		}
	})

	t.Run("reasonix equal-size metadata rewrite refreshes parent link after missed watcher event", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		subPath := filepath.Join(root, "sessions", "subagents", "sub-1.jsonl")
		metaPath := filepath.Join(root, "sessions", "subagents", "sub-1.meta.json")
		writeSubagentFixtureFile(t, subPath,
			`{"createdAt":1722945601000,"role":"user","content":"Check build"}`+"\n"+
				`{"createdAt":1722945602000,"role":"assistant","content":"Done"}`+"\n",
		)
		metaA := `{"ref":"sub-1","parentSession":"parent-aaa","parentToolCallId":"call-1","workspaceRoot":"/workspace/demo"}`
		metaB := `{"ref":"sub-1","parentSession":"parent-bbb","parentToolCallId":"call-1","workspaceRoot":"/workspace/demo"}`
		require.Len(t, metaB, len(metaA), "fixture must be equal-size")
		writeSubagentFixtureFile(t, metaPath, metaA)

		// Pin subPath slightly newer than metaPath so rewriting metaPath with
		// the original mtime leaves max(mtime) and sum(size) identical.
		baseTime := time.Date(2026, 8, 6, 12, 0, 10, 0, time.UTC)
		olderTime := baseTime.Add(-5 * time.Second)
		require.NoError(t, os.Chtimes(subPath, baseTime, baseTime))
		require.NoError(t, os.Chtimes(metaPath, olderTime, olderTime))

		testDB := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentReasonix: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		engine.SyncAll(t.Context(), nil)

		sess1, err := testDB.GetSessionFull(t.Context(), "reasonix:sub-1")
		require.NoError(t, err)
		require.NotNil(t, sess1)
		require.NotNil(t, sess1.ParentSessionID)
		assert.Equal(t, "reasonix:parent-aaa", *sess1.ParentSessionID)

		mtimeBefore := engine.SourceMtime(t.Context(), "reasonix:sub-1")

		// Equal-size rewrite with preserved older mtime (simulating missed watcher event).
		require.NoError(t, os.WriteFile(metaPath, []byte(metaB), 0o644))
		require.NoError(t, os.Chtimes(metaPath, olderTime, olderTime))

		mtimeAfter := engine.SourceMtime(t.Context(), "reasonix:sub-1")
		assert.NotEqual(t, mtimeBefore, mtimeAfter, "SourceMtime must detect equal-size sidecar metadata rewrite")

		engine.SyncAll(t.Context(), nil)
		sess2, err := testDB.GetSessionFull(t.Context(), "reasonix:sub-1")
		require.NoError(t, err)
		require.NotNil(t, sess2)
		require.NotNil(t, sess2.ParentSessionID)
		assert.Equal(t, "reasonix:parent-bbb", *sess2.ParentSessionID, "SyncAll must refresh parent link after equal-size metadata rewrite")
	})
}

func TestSyncSubagentRound8PrimeAndWatcherFreshness(t *testing.T) {
	t.Parallel()

	modes := []struct {
		name string
		mode config.ArchiveContent
	}{
		{"full", config.ArchiveContentFull},
		{"usage_only", config.ArchiveContentUsage},
	}

	// Blocker 1: Archive parent 1 + attributed A 6. Prune A, remove A's
	// attribution, append parent turn 4. Add B 9, then attribute B to the new
	// turn. Expected 20 whether B is available or unavailable.
	t.Run("prime_replace_pruned_attribution_with_new_larger_attribution", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			for _, bAvailable := range []bool{true, false} {
				name := fmt.Sprintf("%s_bAvailable=%t", tc.name, bAvailable)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					sessionsDir := filepath.Join(root, "sessions")
					artifactsDir := filepath.Join(root, "session-artifacts")
					parentPath := filepath.Join(sessionsDir, "prime-r8-swap.jsonl")
					childAPath := filepath.Join(artifactsDir, "prime-r8-swap", "a", "child-a.jsonl")
					childBPath := filepath.Join(artifactsDir, "prime-r8-swap", "b", "child-b.jsonl")

					parentHeader := `{"type":"session","version":3,"id":"prime-r8-swap","timestamp":"2026-08-07T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-07T12:00:01Z","message":{"role":"user","content":"Step 1"}}` + "\n" +
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-07T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Turn 1"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
					attrA := `{"type":"child_usage_attributed","id":"attr-a","parentId":"a1","timestamp":"2026-08-07T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}` + "\n"
					writeSubagentFixtureFile(t, parentPath, parentHeader+attrA)
					writeSubagentFixtureFile(t, childAPath,
						`{"type":"session","version":3,"id":"prime-r8-swap-a","timestamp":"2026-08-07T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-07T12:00:03Z","message":{"role":"user","content":"Child A"}}`+"\n"+
							`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-07T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"A done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
					)
					writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r8-swap-anchor.jsonl"),
						`{"type":"session","version":3,"id":"prime-r8-swap-anchor","timestamp":"2026-08-07T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"anch-u1","parentId":null,"timestamp":"2026-08-07T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
					)

					testDB := dbtest.OpenTestDB(t)
					testDB.SetArchiveContent(tc.mode)
					engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
						Machine:   "local",
					})
					t.Cleanup(engine.Close)
					engine.SyncAll(t.Context(), nil)

					u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 7, u1.Totals.OutputTokens)

					// Prune A, remove A's attribution, append parent turn 4. Add B 9 (when available), then attribute B to the new turn.
					require.NoError(t, os.Remove(childAPath))
					turn2 := `{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-08-07T12:00:10Z","message":{"role":"user","content":"Step 2"}}` + "\n" +
						`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-08-07T12:00:11Z","message":{"role":"assistant","content":[{"type":"text","text":"Turn 2"}],"model":"intellect-3","usage":{"input":15,"output":4}}}` + "\n"
					writeSubagentFixtureFile(t, parentPath, parentHeader+turn2)
					if bAvailable {
						writeSubagentFixtureFile(t, childBPath,
							`{"type":"session","version":3,"id":"prime-r8-swap-b","timestamp":"2026-08-07T12:00:12Z","cwd":"/workspace/prime"}`+"\n"+
								`{"type":"message","id":"bu1","parentId":null,"timestamp":"2026-08-07T12:00:12Z","message":{"role":"user","content":"Child B"}}`+"\n"+
								`{"type":"message","id":"ba1","parentId":"bu1","timestamp":"2026-08-07T12:00:13Z","message":{"role":"assistant","content":[{"type":"text","text":"B done"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
						)
					}
					engine.SyncAll(t.Context(), nil)

					attrB := `{"type":"child_usage_attributed","id":"attr-b","parentId":"a2","timestamp":"2026-08-07T12:00:15Z","targetId":"a2","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":45,"output":13}}` + "\n"
					writeSubagentFixtureFile(t, parentPath, parentHeader+turn2+attrB)
					engine.SyncAll(t.Context(), nil)

					u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 20, u2.Totals.OutputTokens, "must preserve archived A (6) alongside parent turns (1+4) and B (9)")
					parentAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r8-swap")
					require.NoError(t, err)
					require.NotNil(t, parentAfter)
					assert.Equal(t, 20, parentAfter.TotalOutputTokens, "parent must retain A (6) and incorporate B (9)")

					resyncStats := engine.ResyncAll(t.Context(), nil)
					require.False(t, resyncStats.Aborted)
					u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 20, u3.Totals.OutputTokens, "rebuild must retain exact total 20")
				})
			}
		}
	})

	// Blocker 2: Archive parent turns 1 and 5. Replace the second turn with a
	// different 4-token turn that attributes a new 6-token child. Expected 16.
	t.Run("prime_divergent_parent_turn_carries_new_child_attribution", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r8-div.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r8-div", "c1", "child.jsonl")

				prefix := `{"type":"session","version":3,"id":"prime-r8-div","timestamp":"2026-08-07T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-07T12:00:01Z","message":{"role":"user","content":"Turn 1"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-07T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 1"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				oldTurn2 := `{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-08-07T12:00:03Z","message":{"role":"user","content":"Turn 2"}}` + "\n" +
					`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-08-07T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Old reply 2"}],"model":"intellect-3","usage":{"input":20,"output":5}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, prefix+oldTurn2)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 6, u1.Totals.OutputTokens)

				// Replace turn 2 with a different 4-token turn attributing a new 6-token child.
				newTurn2 := `{"type":"message","id":"u2b","parentId":"a1","timestamp":"2026-08-07T12:00:06Z","message":{"role":"user","content":"Turn 2 replaced"}}` + "\n" +
					`{"type":"message","id":"a2b","parentId":"u2b","timestamp":"2026-08-07T12:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"New reply 2"}],"model":"intellect-3","usage":{"input":15,"output":4}}}` + "\n" +
					`{"type":"child_usage_attributed","id":"attr-c","parentId":"a2b","timestamp":"2026-08-07T12:00:09Z","targetId":"a2b","childUsage":{"input":25,"output":6},"aggregateUsage":{"input":40,"output":10}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, prefix+newTurn2)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r8-div-c","timestamp":"2026-08-07T12:00:07Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"cu1","parentId":null,"timestamp":"2026-08-07T12:00:07Z","message":{"role":"user","content":"Subtask"}}`+"\n"+
						`{"type":"message","id":"ca1","parentId":"cu1","timestamp":"2026-08-07T12:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"Subtask done"}],"model":"intellect-3","usage":{"input":25,"output":6}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u2.Totals.OutputTokens, "divergent parent merge must record new attribution so child is not double-counted")
				parentAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r8-div")
				require.NoError(t, err)
				require.NotNil(t, parentAfter)
				assert.Equal(t, 16, parentAfter.TotalOutputTokens)
				childAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r8-div-c")
				require.NoError(t, err)
				require.NotNil(t, childAfter)
				assert.Equal(t, 0, childAfter.TotalOutputTokens)

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u3.Totals.OutputTokens, "rebuild must retain exact total 16")
			})
		}
	})

	// Blocker 3: Attribute both siblings completely. A has (20,6) and (30,9),
	// B has (17,5) and (33,10). Record B's attributions first, then A's. Prune
	// A. Expected 31 in both modern and legacy aggregate-only archives.
	t.Run("prime_pruned_sibling_equal_sum_does_not_steal_live_sibling_entries", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			for _, legacyAggregateOnly := range []bool{false, true} {
				name := fmt.Sprintf("%s_legacy=%t", tc.name, legacyAggregateOnly)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					sessionsDir := filepath.Join(root, "sessions")
					artifactsDir := filepath.Join(root, "session-artifacts")
					parentPath := filepath.Join(sessionsDir, "prime-r8-eqsum.jsonl")
					childAPath := filepath.Join(artifactsDir, "prime-r8-eqsum", "a", "child-a.jsonl")
					childBPath := filepath.Join(artifactsDir, "prime-r8-eqsum", "b", "child-b.jsonl")

					writeSubagentFixtureFile(t, parentPath,
						`{"type":"session","version":3,"id":"prime-r8-eqsum","timestamp":"2026-08-07T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-07T12:00:01Z","message":{"role":"user","content":"Run both"}}`+"\n"+
							`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-07T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
							`{"type":"child_usage_attributed","id":"attr-b1","parentId":"a1","timestamp":"2026-08-07T12:00:10Z","targetId":"a1","childUsage":{"input":17,"output":5},"aggregateUsage":{"input":27,"output":6}}`+"\n"+
							`{"type":"child_usage_attributed","id":"attr-b2","parentId":"attr-b1","timestamp":"2026-08-07T12:00:11Z","targetId":"a1","childUsage":{"input":33,"output":10},"aggregateUsage":{"input":60,"output":16}}`+"\n"+
							`{"type":"child_usage_attributed","id":"attr-a1","parentId":"attr-b2","timestamp":"2026-08-07T12:00:12Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":80,"output":22}}`+"\n"+
							`{"type":"child_usage_attributed","id":"attr-a2","parentId":"attr-a1","timestamp":"2026-08-07T12:00:13Z","targetId":"a1","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":110,"output":31}}`+"\n",
					)
					writeSubagentFixtureFile(t, childAPath,
						`{"type":"session","version":3,"id":"prime-r8-eqsum-a","timestamp":"2026-08-07T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-07T12:00:03Z","message":{"role":"user","content":"A1"}}`+"\n"+
							`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-07T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"A1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n"+
							`{"type":"message","id":"au2","parentId":"aa1","timestamp":"2026-08-07T12:00:05Z","message":{"role":"user","content":"A2"}}`+"\n"+
							`{"type":"message","id":"aa2","parentId":"au2","timestamp":"2026-08-07T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"A2"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
					)
					writeSubagentFixtureFile(t, childBPath,
						`{"type":"session","version":3,"id":"prime-r8-eqsum-b","timestamp":"2026-08-07T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"bu1","parentId":null,"timestamp":"2026-08-07T12:00:03Z","message":{"role":"user","content":"B1"}}`+"\n"+
							`{"type":"message","id":"ba1","parentId":"bu1","timestamp":"2026-08-07T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"B1"}],"model":"intellect-3","usage":{"input":17,"output":5}}}`+"\n"+
							`{"type":"message","id":"bu2","parentId":"ba1","timestamp":"2026-08-07T12:00:05Z","message":{"role":"user","content":"B2"}}`+"\n"+
							`{"type":"message","id":"ba2","parentId":"bu2","timestamp":"2026-08-07T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"B2"}],"model":"intellect-3","usage":{"input":33,"output":10}}}`+"\n",
					)

					testDB := dbtest.OpenTestDB(t)
					testDB.SetArchiveContent(tc.mode)
					engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
						Machine:   "local",
					})
					t.Cleanup(engine.Close)
					engine.SyncAll(t.Context(), nil)

					u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 31, u1.Totals.OutputTokens)

					if legacyAggregateOnly {
						require.NoError(t, testDB.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = 'prime-parent-attributed:1,3:50:15:0:0' WHERE id = 'prime-agent:prime-r8-eqsum-a'`,
							)
							return err
						}))
					}

					// Prune A and re-sync B (touching B or running SyncAll).
					require.NoError(t, os.Remove(childAPath))
					engine.SyncAll(t.Context(), nil)

					u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 31, u2.Totals.OutputTokens, "pruning A must not restore B's already-attributed tokens")
					parentAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r8-eqsum")
					require.NoError(t, err)
					require.NotNil(t, parentAfter)
					assert.Equal(t, 31, parentAfter.TotalOutputTokens)
					childBAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r8-eqsum-b")
					require.NoError(t, err)
					require.NotNil(t, childBAfter)
					assert.Equal(t, 0, childBAfter.TotalOutputTokens)

					resyncStats := engine.ResyncAll(t.Context(), nil)
					require.False(t, resyncStats.Aborted)
					u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 31, u3.Totals.OutputTokens, "rebuild must retain exact total 31")
				})
			}
		}
	})

	// Blocker 4: Equal-size, preserved-mtime edits to OMO task parent metadata,
	// Vibe parent working directories, and OpenHands ancestor working
	// directories must invalidate SourceMtime and refresh on single-session sync.
	t.Run("omo_equal_size_preserved_mtime_task_metadata_invalidates_source_mtime", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				projectsDir := filepath.Join(root, "projects")
				taskPath := filepath.Join(projectsDir, "demo", "senpi-task", "tasks", "task-1.json")
				childPath := filepath.Join(projectsDir, "demo", "senpi-task", "children", "task-1", "sessions", "task-1", "child.jsonl")

				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"omo-watch-child","timestamp":"2026-08-07T10:00:00Z","cwd":"/workspace/demo"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-07T10:00:01Z","message":{"role":"user","content":"Check"}}`+"\n"+
						`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-07T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"OK"}],"model":"claude-sonnet-4-5","usage":{"input":10,"output":5}}}`+"\n",
				)
				taskA := `{"task_id":"task-1","parent_session_id":"omo-parent-aaa","name":"Check"}`
				taskB := `{"task_id":"task-1","parent_session_id":"omo-parent-bbb","name":"Check"}`
				require.Len(t, taskB, len(taskA))
				writeSubagentFixtureFile(t, taskPath, taskA)

				baseTime := time.Date(2026, 8, 7, 10, 0, 10, 0, time.UTC)
				olderTime := baseTime.Add(-5 * time.Second)
				require.NoError(t, os.Chtimes(childPath, baseTime, baseTime))
				require.NoError(t, os.Chtimes(taskPath, olderTime, olderTime))

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOMO: {projectsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				before := engine.SourceMtime(t.Context(), "omo:omo-watch-child")
				require.NotZero(t, before)

				require.NoError(t, os.WriteFile(taskPath, []byte(taskB), 0o644))
				require.NoError(t, os.Chtimes(taskPath, olderTime, olderTime))

				after := engine.SourceMtime(t.Context(), "omo:omo-watch-child")
				assert.NotEqual(t, before, after, "SourceMtime must change on equal-size preserved-mtime OMO task metadata edit")

				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "omo:omo-watch-child"))
				sess, err := testDB.GetSessionFull(t.Context(), "omo:omo-watch-child")
				require.NoError(t, err)
				require.NotNil(t, sess)
				require.NotNil(t, sess.ParentSessionID)
				assert.Equal(t, "omo:omo-parent-bbb", *sess.ParentSessionID)
			})
		}
	})

	t.Run("vibe_equal_size_preserved_mtime_parent_cwd_invalidates_source_mtime", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				parentDir := filepath.Join(root, "session_20260807_100000_watchparent")
				subDir := filepath.Join(parentDir, "agents", "sub_watch")
				subMessages := filepath.Join(subDir, "messages.jsonl")
				parentMeta := filepath.Join(parentDir, "meta.json")

				writeSubagentFixtureFile(t, subMessages,
					`{"role":"user","content":"Check","message_id":"m1"}`+"\n"+
						`{"role":"assistant","content":"Done.","message_id":"m2"}`+"\n",
				)
				writeSubagentFixtureFile(t, filepath.Join(subDir, "meta.json"), `{"session_id":"vibe-watch-sub"}`)
				metaA := `{"session_id":"vibe-watch-parent","environment":{"working_directory":"/workspace/dir-aaa"}}`
				metaB := `{"session_id":"vibe-watch-parent","environment":{"working_directory":"/workspace/dir-bbb"}}`
				require.Len(t, metaB, len(metaA))
				writeSubagentFixtureFile(t, parentMeta, metaA)

				baseTime := time.Date(2026, 8, 7, 10, 0, 10, 0, time.UTC)
				olderTime := baseTime.Add(-5 * time.Second)
				require.NoError(t, os.Chtimes(subMessages, baseTime, baseTime))
				require.NoError(t, os.Chtimes(parentMeta, olderTime, olderTime))

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				before := engine.SourceMtime(t.Context(), "vibe:vibe-watch-sub")
				require.NotZero(t, before)

				require.NoError(t, os.WriteFile(parentMeta, []byte(metaB), 0o644))
				require.NoError(t, os.Chtimes(parentMeta, olderTime, olderTime))

				after := engine.SourceMtime(t.Context(), "vibe:vibe-watch-sub")
				assert.NotEqual(t, before, after, "SourceMtime must change on equal-size preserved-mtime Vibe parent cwd edit")

				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "vibe:vibe-watch-sub"))
				sess, err := testDB.GetSessionFull(t.Context(), "vibe:vibe-watch-sub")
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, "/workspace/dir-bbb", sess.Cwd)
			})
		}
	})

	t.Run("openhands_equal_size_preserved_mtime_ancestor_cwd_invalidates_source_mtime", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				parentDir := filepath.Join(root, "ohwatchroot")
				childDir := filepath.Join(parentDir, "subagents", "ohwatchchild")
				grandDir := filepath.Join(childDir, "subagents", "ohwatchgrand")

				parentBase := filepath.Join(parentDir, "base_state.json")
				baseA := `{"id":"ohwatchroot","workspace":{"working_dir":"/workspace/oh-aaa"}}`
				baseB := `{"id":"ohwatchroot","workspace":{"working_dir":"/workspace/oh-bbb"}}`
				require.Len(t, baseB, len(baseA))
				writeSubagentFixtureFile(t, parentBase, baseA)
				writeSubagentFixtureFile(t, filepath.Join(parentDir, "events", "event-00000.json"),
					`{"id":"e0","timestamp":"2026-08-07T10:00:00Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Root"}]}}`)
				writeSubagentFixtureFile(t, filepath.Join(childDir, "base_state.json"), `{"id":"ohwatchchild"}`)
				writeSubagentFixtureFile(t, filepath.Join(childDir, "events", "event-00000.json"),
					`{"id":"e1","timestamp":"2026-08-07T10:00:01Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Child"}]}}`)
				writeSubagentFixtureFile(t, filepath.Join(grandDir, "base_state.json"), `{"id":"ohwatchgrand"}`)
				grandEvent := filepath.Join(grandDir, "events", "event-00000.json")
				writeSubagentFixtureFile(t, grandEvent,
					`{"id":"e2","timestamp":"2026-08-07T10:00:02Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Grand"}]}}`)

				baseTime := time.Date(2026, 8, 7, 10, 0, 10, 0, time.UTC)
				olderTime := baseTime.Add(-5 * time.Second)
				require.NoError(t, os.Chtimes(grandEvent, baseTime, baseTime))
				require.NoError(t, os.Chtimes(parentBase, olderTime, olderTime))

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				before := engine.SourceMtime(t.Context(), "openhands:ohwatchgrand")
				require.NotZero(t, before)

				require.NoError(t, os.WriteFile(parentBase, []byte(baseB), 0o644))
				require.NoError(t, os.Chtimes(parentBase, olderTime, olderTime))

				after := engine.SourceMtime(t.Context(), "openhands:ohwatchgrand")
				assert.NotEqual(t, before, after, "SourceMtime must change on equal-size preserved-mtime OpenHands ancestor cwd edit")

				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "openhands:ohwatchgrand"))
				sess, err := testDB.GetSessionFull(t.Context(), "openhands:ohwatchgrand")
				require.NoError(t, err)
				require.NotNil(t, sess)
				assert.Equal(t, "/workspace/oh-bbb", sess.Cwd)
			})
		}
	})
}

func TestSyncSubagentRound9PrimeAndFreshness(t *testing.T) {
	t.Parallel()

	modes := []struct {
		name string
		mode config.ArchiveContent
	}{
		{"full", config.ArchiveContentFull},
		{"usage_only", config.ArchiveContentUsage},
	}

	// Blocker 1: Replacing an attribution on the same reply must keep the
	// archived attribution alongside the new attribution (expected 16).
	t.Run("prime_same_reply_attribution_replacement", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r9-same.jsonl")
				childAPath := filepath.Join(artifactsDir, "prime-r9-same", "a", "child-a.jsonl")
				childBPath := filepath.Join(artifactsDir, "prime-r9-same", "b", "child-b.jsonl")

				parentBase := `{"type":"session","version":3,"id":"prime-r9-same","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Step 1"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-08T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 1"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				attrA := `{"type":"child_usage_attributed","id":"attr-a","parentId":"a1","timestamp":"2026-08-08T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase+attrA)
				writeSubagentFixtureFile(t, childAPath,
					`{"type":"session","version":3,"id":"prime-r9-same-a","timestamp":"2026-08-08T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-08T12:00:03Z","message":{"role":"user","content":"Child A"}}`+"\n"+
						`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-08T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"A done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r9-same-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r9-same-anchor","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"anch-u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 7, u1.Totals.OutputTokens)

				// Prune A, remove A's attribution, add B (30,9) and attribute B
				// to the same reply a1 with aggregate (40,10).
				require.NoError(t, os.Remove(childAPath))
				attrB := `{"type":"child_usage_attributed","id":"attr-b","parentId":"a1","timestamp":"2026-08-08T12:00:10Z","targetId":"a1","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":40,"output":10}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase+attrB)
				writeSubagentFixtureFile(t, childBPath,
					`{"type":"session","version":3,"id":"prime-r9-same-b","timestamp":"2026-08-08T12:00:08Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"bu1","parentId":null,"timestamp":"2026-08-08T12:00:08Z","message":{"role":"user","content":"Child B"}}`+"\n"+
						`{"type":"message","id":"ba1","parentId":"bu1","timestamp":"2026-08-08T12:00:09Z","message":{"role":"assistant","content":[{"type":"text","text":"B done"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u2.Totals.OutputTokens, "same-reply attribution replacement must preserve A (6) alongside parent (1) and B (9)")
				parentAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r9-same")
				require.NoError(t, err)
				require.NotNil(t, parentAfter)
				assert.Equal(t, 16, parentAfter.TotalOutputTokens)
				childBAfter, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r9-same-b")
				require.NoError(t, err)
				require.NotNil(t, childBAfter)
				assert.Equal(t, 0, childBAfter.TotalOutputTokens)

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u3.Totals.OutputTokens, "rebuild must retain exact total 16")
			})
		}
	})

	// Blocker 2: Partial child truncation must not suppress an unrelated
	// sibling with identical tokens (expected 22, local and remote prefixes).
	t.Run("prime_partial_child_truncation_does_not_suppress_sibling", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			for _, idPrefix := range []string{"", "remote-host~"} {
				name := fmt.Sprintf("%s_prefix=%q", tc.name, idPrefix)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					sessionsDir := filepath.Join(root, "sessions")
					artifactsDir := filepath.Join(root, "session-artifacts")
					parentPath := filepath.Join(sessionsDir, "prime-r9-trunc.jsonl")
					childAPath := filepath.Join(artifactsDir, "prime-r9-trunc", "a", "child-a.jsonl")
					childBPath := filepath.Join(artifactsDir, "prime-r9-trunc", "b", "child-b.jsonl")

					writeSubagentFixtureFile(t, parentPath,
						`{"type":"session","version":3,"id":"prime-r9-trunc","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n"+
							`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-08T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}`+"\n"+
							`{"type":"child_usage_attributed","id":"attr-a2","parentId":"a1","timestamp":"2026-08-08T12:00:10Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}`+"\n",
					)
					childATurn1 := `{"type":"session","version":3,"id":"prime-r9-trunc-a","timestamp":"2026-08-08T12:00:03Z","cwd":"/workspace/prime"}` + "\n" +
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-08T12:00:03Z","message":{"role":"user","content":"A1"}}` + "\n" +
						`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-08T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"A1"}],"model":"intellect-3","usage":{"input":30,"output":9}}}` + "\n"
					childATurn2 := `{"type":"message","id":"au2","parentId":"aa1","timestamp":"2026-08-08T12:00:05Z","message":{"role":"user","content":"A2"}}` + "\n" +
						`{"type":"message","id":"aa2","parentId":"au2","timestamp":"2026-08-08T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"A2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}` + "\n"
					writeSubagentFixtureFile(t, childAPath, childATurn1+childATurn2)
					writeSubagentFixtureFile(t, childBPath,
						`{"type":"session","version":3,"id":"prime-r9-trunc-b","timestamp":"2026-08-08T12:00:07Z","cwd":"/workspace/prime"}`+"\n"+
							`{"type":"message","id":"bu1","parentId":null,"timestamp":"2026-08-08T12:00:07Z","message":{"role":"user","content":"B1"}}`+"\n"+
							`{"type":"message","id":"ba1","parentId":"bu1","timestamp":"2026-08-08T12:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"B1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
					)

					testDB := dbtest.OpenTestDB(t)
					testDB.SetArchiveContent(tc.mode)
					machine := "local"
					if idPrefix != "" {
						machine = "remote-host"
					}
					engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
						Machine:   machine,
						IDPrefix:  idPrefix,
					})
					t.Cleanup(engine.Close)
					engine.SyncAll(t.Context(), nil)

					u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 22, u1.Totals.OutputTokens)

					// Truncate A to its first turn (30,9) and re-sync.
					writeSubagentFixtureFile(t, childAPath, childATurn1)
					engine.SyncAll(t.Context(), nil)

					u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 22, u2.Totals.OutputTokens, "truncating A must not suppress unrelated sibling B")
					childBAfter, err := testDB.GetSessionFull(t.Context(), idPrefix+"prime-agent:prime-r9-trunc-b")
					require.NoError(t, err)
					require.NotNil(t, childBAfter)
					assert.Equal(t, 6, childBAfter.TotalOutputTokens)
					assert.Empty(t, childBAfter.SourceVersion)

					resyncStats := engine.ResyncAll(t.Context(), nil)
					require.False(t, resyncStats.Aborted)
					u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
					require.NoError(t, err)
					assert.Equal(t, 22, u3.Totals.OutputTokens, "rebuild must retain exact total 22")
				})
			}
		}
	})

	// Blocker 3: Shortening a parent transcript while adding a valid
	// attribution targeting the surviving turn must retain both the archived
	// second turn and the new attribution (expected 14).
	t.Run("prime_shortened_parent_retains_new_attribution", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r9-short.jsonl")

				turn1 := `{"type":"session","version":3,"id":"prime-r9-short","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Turn 1"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-08T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 1"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				turn2 := `{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-08-08T12:00:03Z","message":{"role":"user","content":"Turn 2"}}` + "\n" +
					`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-08-08T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 2"}],"model":"intellect-3","usage":{"input":20,"output":4}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, turn1+turn2)
				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r9-short-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r9-short-anchor","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"anch-u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 5, u1.Totals.OutputTokens)

				// Remove turn 2 and append a valid 9-token attribution on turn 1.
				attr := `{"type":"child_usage_attributed","id":"attr-1","parentId":"a1","timestamp":"2026-08-08T12:00:09Z","targetId":"a1","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":40,"output":10}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, turn1+attr)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 14, u2.Totals.OutputTokens, "shortened parent must keep archived turn 2 (4) and apply new attribution (9) on turn 1 (1)")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 14, u3.Totals.OutputTokens, "rebuild must retain exact total 14")
			})
		}
	})

	// Blocker 4: Cline equal-size preserved-mtime edits to parent cwd or child
	// output must invalidate SourceMtime and refresh on ordinary SyncAll.
	t.Run("cline_equal_size_preserved_mtime_freshness", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionDir := filepath.Join(root, "data", "sessions", "cline-r9-fresh")
				metaPath := filepath.Join(sessionDir, "cline-r9-fresh.json")
				msgsPath := filepath.Join(sessionDir, "cline-r9-fresh.messages.json")
				childPath := filepath.Join(sessionDir, "agent_worker1.messages.json")

				metaA := `{"version":1,"session_id":"cline-r9-fresh","started_at":"2026-08-08T10:00:00Z","ended_at":"2026-08-08T10:05:00Z","status":"completed","provider":"anthropic","model":"claude-sonnet-4-5","cwd":"/workspace/project-aaa","prompt":"Coordinate"}`
				metaB := `{"version":1,"session_id":"cline-r9-fresh","started_at":"2026-08-08T10:00:00Z","ended_at":"2026-08-08T10:05:00Z","status":"completed","provider":"anthropic","model":"claude-sonnet-4-5","cwd":"/workspace/project-bbb","prompt":"Coordinate"}`
				require.Len(t, metaB, len(metaA))
				writeSubagentFixtureFile(t, metaPath, metaA)
				writeSubagentFixtureFile(t, msgsPath, `{"version":1,"messages":[{"id":"m1","role":"user","ts":1786183201000,"content":[{"type":"text","text":"Coordinate"}]},{"id":"m2","role":"assistant","ts":1786183202000,"content":[{"type":"text","text":"Done"}],"metrics":{"inputTokens":20,"outputTokens":10}}]}`)

				childA := `{"version":1,"agent":"worker1","origin":{"parentThreadId":"cline-r9-fresh","subagent":"worker1"},"messages":[{"id":"c1","role":"user","ts":1786183203000,"content":[{"type":"text","text":"Work"}]},{"id":"c2","role":"assistant","ts":1786183204000,"content":[{"type":"text","text":"Done"}],"metrics":{"inputTokens":50,"outputTokens":34}}]}`
				childB := `{"version":1,"agent":"worker1","origin":{"parentThreadId":"cline-r9-fresh","subagent":"worker1"},"messages":[{"id":"c1","role":"user","ts":1786183203000,"content":[{"type":"text","text":"Work"}]},{"id":"c2","role":"assistant","ts":1786183204000,"content":[{"type":"text","text":"Done"}],"metrics":{"inputTokens":50,"outputTokens":56}}]}`
				require.Len(t, childB, len(childA))
				writeSubagentFixtureFile(t, childPath, childA)

				pinned := time.Date(2026, 8, 8, 10, 5, 0, 0, time.UTC)
				for _, p := range []string{metaPath, msgsPath, childPath} {
					require.NoError(t, os.Chtimes(p, pinned, pinned))
				}

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {root}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				parentID := "cline:cline-r9-fresh"
				childID := "cline:cline-r9-fresh__subagent__agent_worker1"
				p1, err := testDB.GetSessionFull(t.Context(), parentID)
				require.NoError(t, err)
				require.NotNil(t, p1)
				assert.Equal(t, "/workspace/project-aaa", p1.Cwd)
				c1, err := testDB.GetSessionFull(t.Context(), childID)
				require.NoError(t, err)
				require.NotNil(t, c1)
				assert.Equal(t, "/workspace/project-aaa", c1.Cwd)
				assert.Equal(t, 34, c1.TotalOutputTokens)

				pMtime1 := engine.SourceMtime(t.Context(), parentID)
				cMtime1 := engine.SourceMtime(t.Context(), childID)
				require.NotZero(t, pMtime1)
				require.NotZero(t, cMtime1)

				// Rewrite parent cwd preserving size and mtime.
				require.NoError(t, os.WriteFile(metaPath, []byte(metaB), 0o644))
				require.NoError(t, os.Chtimes(metaPath, pinned, pinned))

				pMtime2 := engine.SourceMtime(t.Context(), parentID)
				cMtime2 := engine.SourceMtime(t.Context(), childID)
				assert.NotEqual(t, pMtime1, pMtime2, "Cline parent SourceMtime must detect equal-size preserved-mtime metadata edit")
				assert.NotEqual(t, cMtime1, cMtime2, "Cline child SourceMtime must detect equal-size preserved-mtime parent cwd edit")

				engine.SyncAll(t.Context(), nil)
				p2, err := testDB.GetSessionFull(t.Context(), parentID)
				require.NoError(t, err)
				require.NotNil(t, p2)
				assert.Equal(t, "/workspace/project-bbb", p2.Cwd, "ordinary sync must refresh Cline parent cwd")
				c2, err := testDB.GetSessionFull(t.Context(), childID)
				require.NoError(t, err)
				require.NotNil(t, c2)
				assert.Equal(t, "/workspace/project-bbb", c2.Cwd, "ordinary sync must refresh Cline child inherited cwd")

				// Rewrite child output tokens 34 -> 56 preserving size and mtime.
				require.NoError(t, os.WriteFile(childPath, []byte(childB), 0o644))
				require.NoError(t, os.Chtimes(childPath, pinned, pinned))

				cMtime3 := engine.SourceMtime(t.Context(), childID)
				assert.NotEqual(t, cMtime2, cMtime3, "Cline child SourceMtime must detect equal-size preserved-mtime output edit")

				engine.SyncAll(t.Context(), nil)
				c3, err := testDB.GetSessionFull(t.Context(), childID)
				require.NoError(t, err)
				require.NotNil(t, c3)
				assert.Equal(t, 56, c3.TotalOutputTokens, "ordinary sync must refresh Cline child output tokens")
			})
		}
	})

	// Blocker 5a: Vibe equal-size preserved-mtime parent meta.json rewrite must
	// refresh BOTH the parent and its subagent during ordinary SyncAll.
	t.Run("vibe_equal_size_preserved_mtime_parent_cwd_refreshes_parent_and_child", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				parentDir := filepath.Join(root, "session_20260808_100000_r9parent")
				subDir := filepath.Join(parentDir, "agents", "sub_r9")
				parentMessages := filepath.Join(parentDir, "messages.jsonl")
				subMessages := filepath.Join(subDir, "messages.jsonl")
				parentMeta := filepath.Join(parentDir, "meta.json")

				writeSubagentFixtureFile(t, parentMessages,
					`{"role":"user","content":"Root","message_id":"pm1"}`+"\n"+
						`{"role":"assistant","content":"Done.","message_id":"pm2"}`+"\n",
				)
				writeSubagentFixtureFile(t, subMessages,
					`{"role":"user","content":"Sub","message_id":"sm1"}`+"\n"+
						`{"role":"assistant","content":"Done.","message_id":"sm2"}`+"\n",
				)
				writeSubagentFixtureFile(t, filepath.Join(subDir, "meta.json"), `{"session_id":"vibe-r9-sub"}`)
				metaA := `{"session_id":"vibe-r9-parent","environment":{"working_directory":"/workspace/vibe-aaa"}}`
				metaB := `{"session_id":"vibe-r9-parent","environment":{"working_directory":"/workspace/vibe-bbb"}}`
				require.Len(t, metaB, len(metaA))
				writeSubagentFixtureFile(t, parentMeta, metaA)

				baseTime := time.Date(2026, 8, 8, 10, 0, 10, 0, time.UTC)
				olderTime := baseTime.Add(-5 * time.Second)
				require.NoError(t, os.Chtimes(parentMessages, baseTime, baseTime))
				require.NoError(t, os.Chtimes(subMessages, baseTime, baseTime))
				require.NoError(t, os.Chtimes(parentMeta, olderTime, olderTime))

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				pMtime1 := engine.SourceMtime(t.Context(), "vibe:vibe-r9-parent")
				cMtime1 := engine.SourceMtime(t.Context(), "vibe:vibe-r9-sub")

				require.NoError(t, os.WriteFile(parentMeta, []byte(metaB), 0o644))
				require.NoError(t, os.Chtimes(parentMeta, olderTime, olderTime))

				assert.NotEqual(t, pMtime1, engine.SourceMtime(t.Context(), "vibe:vibe-r9-parent"))
				assert.NotEqual(t, cMtime1, engine.SourceMtime(t.Context(), "vibe:vibe-r9-sub"))

				engine.SyncAll(t.Context(), nil)
				pAfter, err := testDB.GetSessionFull(t.Context(), "vibe:vibe-r9-parent")
				require.NoError(t, err)
				require.NotNil(t, pAfter)
				assert.Equal(t, "/workspace/vibe-bbb", pAfter.Cwd, "ordinary sync must refresh Vibe parent cwd")
				cAfter, err := testDB.GetSessionFull(t.Context(), "vibe:vibe-r9-sub")
				require.NoError(t, err)
				require.NotNil(t, cAfter)
				assert.Equal(t, "/workspace/vibe-bbb", cAfter.Cwd, "ordinary sync must refresh Vibe child inherited cwd")
			})
		}
	})

	// Blocker 5b: OpenHands equal-size preserved-mtime edits to parent's own
	// base_state.json AND child's own base_state.json must refresh both on
	// ordinary SyncAll.
	t.Run("openhands_equal_size_preserved_mtime_own_base_state_refreshes_parent_and_child", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				parentDir := filepath.Join(root, "ohr9parent")
				childDir := filepath.Join(parentDir, "subagents", "ohr9child")

				parentBase := filepath.Join(parentDir, "base_state.json")
				parentBaseA := `{"id":"ohr9parent","workspace":{"working_dir":"/workspace/ohp-aaa"}}`
				parentBaseB := `{"id":"ohr9parent","workspace":{"working_dir":"/workspace/ohp-bbb"}}`
				require.Len(t, parentBaseB, len(parentBaseA))
				writeSubagentFixtureFile(t, parentBase, parentBaseA)
				parentEvent := filepath.Join(parentDir, "events", "event-00000.json")
				writeSubagentFixtureFile(t, parentEvent,
					`{"id":"e0","timestamp":"2026-08-08T10:00:00Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Root"}]}}`)

				childBase := filepath.Join(childDir, "base_state.json")
				childBaseA := `{"id":"ohr9child","workspace":{"working_dir":"/workspace/ohc-aaa"}}`
				childBaseB := `{"id":"ohr9child","workspace":{"working_dir":"/workspace/ohc-bbb"}}`
				require.Len(t, childBaseB, len(childBaseA))
				writeSubagentFixtureFile(t, childBase, childBaseA)
				childEvent := filepath.Join(childDir, "events", "event-00000.json")
				writeSubagentFixtureFile(t, childEvent,
					`{"id":"e1","timestamp":"2026-08-08T10:00:01Z","source":"user","kind":"MessageEvent","llm_message":{"role":"user","content":[{"type":"text","text":"Child"}]}}`)

				baseTime := time.Date(2026, 8, 8, 10, 0, 10, 0, time.UTC)
				olderTime := baseTime.Add(-5 * time.Second)
				require.NoError(t, os.Chtimes(parentEvent, baseTime, baseTime))
				require.NoError(t, os.Chtimes(childEvent, baseTime, baseTime))
				require.NoError(t, os.Chtimes(parentBase, olderTime, olderTime))
				require.NoError(t, os.Chtimes(childBase, olderTime, olderTime))

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				pMtime1 := engine.SourceMtime(t.Context(), "openhands:ohr9parent")
				cMtime1 := engine.SourceMtime(t.Context(), "openhands:ohr9child")

				require.NoError(t, os.WriteFile(parentBase, []byte(parentBaseB), 0o644))
				require.NoError(t, os.Chtimes(parentBase, olderTime, olderTime))
				require.NoError(t, os.WriteFile(childBase, []byte(childBaseB), 0o644))
				require.NoError(t, os.Chtimes(childBase, olderTime, olderTime))

				assert.NotEqual(t, pMtime1, engine.SourceMtime(t.Context(), "openhands:ohr9parent"))
				assert.NotEqual(t, cMtime1, engine.SourceMtime(t.Context(), "openhands:ohr9child"))

				engine.SyncAll(t.Context(), nil)
				pAfter, err := testDB.GetSessionFull(t.Context(), "openhands:ohr9parent")
				require.NoError(t, err)
				require.NotNil(t, pAfter)
				assert.Equal(t, "/workspace/ohp-bbb", pAfter.Cwd, "ordinary sync must refresh OpenHands parent own base_state.json")
				cAfter, err := testDB.GetSessionFull(t.Context(), "openhands:ohr9child")
				require.NoError(t, err)
				require.NotNil(t, cAfter)
				assert.Equal(t, "/workspace/ohc-bbb", cAfter.Cwd, "ordinary sync must refresh OpenHands child own base_state.json")
			})
		}
	})
}

func TestSyncSubagentRound10PrimeAccounting(t *testing.T) {
	t.Parallel()

	modes := []struct {
		name string
		mode config.ArchiveContent
	}{
		{"full", config.ArchiveContentFull},
		{"usage_only", config.ArchiveContentUsage},
	}

	// Blocker 1: Replacing A's attribution on reply 1 with B's while replacing
	// a later 4-token parent turn with a new (40,12) turn must preserve A (6)
	// on reply 1 alongside parent (1 + 4 + 12) and B (9) = 32.
	t.Run("prime_same_reply_attr_replacement_with_later_turn_replacement", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r10-b1.jsonl")
				childAPath := filepath.Join(artifactsDir, "prime-r10-b1", "a", "child-a.jsonl")
				childBPath := filepath.Join(artifactsDir, "prime-r10-b1", "b", "child-b.jsonl")

				parentTurn1 := `{"type":"session","version":3,"id":"prime-r10-b1","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Step 1"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-08T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 1"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				parentTurn2Old := `{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-08-08T12:00:06Z","message":{"role":"user","content":"Step 2 old"}}` + "\n" +
					`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-08-08T12:00:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 2 old"}],"model":"intellect-3","usage":{"input":20,"output":4}}}` + "\n"
				attrA := `{"type":"child_usage_attributed","id":"attr-a","parentId":"a1","timestamp":"2026-08-08T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentTurn1+attrA+parentTurn2Old)
				writeSubagentFixtureFile(t, childAPath,
					`{"type":"session","version":3,"id":"prime-r10-b1-a","timestamp":"2026-08-08T12:00:03Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-08T12:00:03Z","message":{"role":"user","content":"Child A"}}`+"\n"+
						`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-08T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"A done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)
				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r10-b1-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r10-b1-anchor","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"anch-u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u1.Totals.OutputTokens)

				// Prune A, replace A's attribution on a1 with B (30,9), and
				// replace turn 2 (20,4) with a new turn (40,12).
				require.NoError(t, os.Remove(childAPath))
				attrB := `{"type":"child_usage_attributed","id":"attr-b","parentId":"a1","timestamp":"2026-08-08T12:00:10Z","targetId":"a1","childUsage":{"input":30,"output":9},"aggregateUsage":{"input":40,"output":10}}` + "\n"
				parentTurn2New := `{"type":"message","id":"u2-new","parentId":"a1","timestamp":"2026-08-08T12:00:11Z","message":{"role":"user","content":"Step 2 new"}}` + "\n" +
					`{"type":"message","id":"a2-new","parentId":"u2-new","timestamp":"2026-08-08T12:00:12Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 2 new"}],"model":"intellect-3","usage":{"input":40,"output":12}}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentTurn1+attrB+parentTurn2New)
				writeSubagentFixtureFile(t, childBPath,
					`{"type":"session","version":3,"id":"prime-r10-b1-b","timestamp":"2026-08-08T12:00:08Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"bu1","parentId":null,"timestamp":"2026-08-08T12:00:08Z","message":{"role":"user","content":"Child B"}}`+"\n"+
						`{"type":"message","id":"ba1","parentId":"bu1","timestamp":"2026-08-08T12:00:09Z","message":{"role":"assistant","content":[{"type":"text","text":"B done"}],"model":"intellect-3","usage":{"input":30,"output":9}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 32, u2.Totals.OutputTokens, "must retain A (6) + B (9) + parent (1 + 4 + 12) = 32")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 32, u3.Totals.OutputTokens, "rebuild must retain exact total 32")
			})
		}
	})

	// Blocker 2: Archiving the partial-truncation fixture BEFORE attribution,
	// then adding attribution and truncating A together and syncing/rebuilding
	// in parent -> B -> A order must yield 22 (Parent 7, A 9, B 6).
	t.Run("prime_pre_attribution_archive_then_truncate_sync_parent_B_A", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r10-b2.jsonl")
				childAPath := filepath.Join(artifactsDir, "prime-r10-b2", "a", "child-a.jsonl")
				childBPath := filepath.Join(artifactsDir, "prime-r10-b2", "b", "child-b.jsonl")

				parentBase := `{"type":"session","version":3,"id":"prime-r10-b2","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-08T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Working"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				childATurn1 := `{"type":"session","version":3,"id":"prime-r10-b2-a","timestamp":"2026-08-08T12:00:03Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-08T12:00:03Z","message":{"role":"user","content":"A1"}}` + "\n" +
					`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-08T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"A1"}],"model":"intellect-3","usage":{"input":30,"output":9}}}` + "\n"
				childATurn2 := `{"type":"message","id":"au2","parentId":"aa1","timestamp":"2026-08-08T12:00:05Z","message":{"role":"user","content":"A2"}}` + "\n" +
					`{"type":"message","id":"aa2","parentId":"au2","timestamp":"2026-08-08T12:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"A2"}],"model":"intellect-3","usage":{"input":20,"output":6}}}` + "\n"
				childB := `{"type":"session","version":3,"id":"prime-r10-b2-b","timestamp":"2026-08-08T12:00:07Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"bu1","parentId":null,"timestamp":"2026-08-08T12:00:07Z","message":{"role":"user","content":"B1"}}` + "\n" +
					`{"type":"message","id":"ba1","parentId":"bu1","timestamp":"2026-08-08T12:00:08Z","message":{"role":"assistant","content":[{"type":"text","text":"B1"}],"model":"intellect-3","usage":{"input":20,"output":6}}}` + "\n"

				// Initial archive BEFORE attribution exists.
				writeSubagentFixtureFile(t, parentPath, parentBase)
				writeSubagentFixtureFile(t, childAPath, childATurn1+childATurn2)
				writeSubagentFixtureFile(t, childBPath, childB)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 22, u1.Totals.OutputTokens)

				// Add parent attribution and truncate A to turn 1 together,
				// then sync explicitly in parent -> B -> A order.
				attr := `{"type":"child_usage_attributed","id":"attr-a2","parentId":"a1","timestamp":"2026-08-08T12:00:10Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase+attr)
				writeSubagentFixtureFile(t, childAPath, childATurn1)

				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "prime-agent:prime-r10-b2"))
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "prime-agent:prime-r10-b2-b"))
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "prime-agent:prime-r10-b2-a"))

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 22, u2.Totals.OutputTokens, "parent -> B -> A sync must preserve exact total 22")
				p2, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r10-b2")
				require.NoError(t, err)
				assert.Equal(t, 7, p2.TotalOutputTokens)
				a2, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r10-b2-a")
				require.NoError(t, err)
				assert.Equal(t, 9, a2.TotalOutputTokens)
				b2, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r10-b2-b")
				require.NoError(t, err)
				assert.Equal(t, 6, b2.TotalOutputTokens)

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 22, u3.Totals.OutputTokens, "rebuild must retain exact total 22")
			})
		}
	})

	// Blocker 3: Removing an earlier aggregate-only attribution record while
	// retaining the final cumulative aggregate (60,16) must not double-count
	// (expected 16, not 31).
	t.Run("prime_aggregate_only_first_record_removed_keeps_exact_total", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r10-b3.jsonl")

				parentBase := `{"type":"session","version":3,"id":"prime-r10-b3","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Run"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-08T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				agg1 := `{"type":"child_usage_attributed","id":"agg-1","parentId":"a1","timestamp":"2026-08-08T12:00:05Z","targetId":"a1","aggregateUsage":{"input":30,"output":7}}` + "\n"
				agg2 := `{"type":"child_usage_attributed","id":"agg-2","parentId":"a1","timestamp":"2026-08-08T12:00:08Z","targetId":"a1","aggregateUsage":{"input":60,"output":16}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, parentBase+agg1+agg2)
				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r10-b3-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r10-b3-anchor","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"anch-u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u1.Totals.OutputTokens)

				// Remove agg1, retaining final cumulative aggregate (60,16).
				writeSubagentFixtureFile(t, parentPath, parentBase+agg2)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u2.Totals.OutputTokens, "removing earlier aggregate-only record must keep total 16")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 16, u3.Totals.OutputTokens, "rebuild must retain exact total 16")
			})
		}
	})

	// Blocker 4: Removing turn 2 and retargeting turn 2's same 6-token
	// attribution ID and timestamp to turn 1 must not double-count (expected 11).
	t.Run("prime_retargeted_attribution_on_removed_turn_keeps_exact_total", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r10-b4.jsonl")

				turn1 := `{"type":"session","version":3,"id":"prime-r10-b4","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}` + "\n" +
					`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Turn 1"}}` + "\n" +
					`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-08-08T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 1"}],"model":"intellect-3","usage":{"input":10,"output":1}}}` + "\n"
				turn2 := `{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-08-08T12:00:03Z","message":{"role":"user","content":"Turn 2"}}` + "\n" +
					`{"type":"message","id":"a2","parentId":"u2","timestamp":"2026-08-08T12:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Reply 2"}],"model":"intellect-3","usage":{"input":20,"output":4}}}` + "\n"
				attrOnTurn2 := `{"type":"child_usage_attributed","id":"attr-1","parentId":"a2","timestamp":"2026-08-08T12:00:05Z","targetId":"a2","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":40,"output":10}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, turn1+turn2+attrOnTurn2)
				writeSubagentFixtureFile(t, filepath.Join(sessionsDir, "prime-r10-b4-anchor.jsonl"),
					`{"type":"session","version":3,"id":"prime-r10-b4-anchor","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"anch-u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Anchor"}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				u1, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u1.Totals.OutputTokens)

				// Remove turn 2 and retarget the same attribution ID and
				// timestamp onto turn 1.
				attrOnTurn1 := `{"type":"child_usage_attributed","id":"attr-1","parentId":"a1","timestamp":"2026-08-08T12:00:05Z","targetId":"a1","childUsage":{"input":20,"output":6},"aggregateUsage":{"input":30,"output":7}}` + "\n"
				writeSubagentFixtureFile(t, parentPath, turn1+attrOnTurn1)
				engine.SyncAll(t.Context(), nil)

				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u2.Totals.OutputTokens, "retargeting archived attribution onto turn 1 must keep total 11")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 11, u3.Totals.OutputTokens, "rebuild must retain exact total 11")
			})
		}
	})

	// Blocker 5: Correcting an unattributed child reply from 6 to 8 tokens
	// retaining its message ID and timestamp must update cleanly to 8 in both
	// session totals and daily usage without duplicating the reply.
	t.Run("prime_unattributed_child_token_correction_replaces_in_place", func(t *testing.T) {
		t.Parallel()
		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "sessions")
				artifactsDir := filepath.Join(root, "session-artifacts")
				parentPath := filepath.Join(sessionsDir, "prime-r10-b5.jsonl")
				childPath := filepath.Join(artifactsDir, "prime-r10-b5", "a", "child-a.jsonl")

				writeSubagentFixtureFile(t, parentPath,
					`{"type":"session","version":3,"id":"prime-r10-b5","timestamp":"2026-08-08T12:00:00Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-08-08T12:00:01Z","message":{"role":"user","content":"Run"}}`+"\n",
				)
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r10-b5-a","timestamp":"2026-08-08T12:00:02Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-08T12:00:02Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-08T12:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":6}}}`+"\n",
				)

				testDB := dbtest.OpenTestDB(t)
				testDB.SetArchiveContent(tc.mode)
				engine := sync.NewEngine(t.Context(), testDB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentPrimeAgent: {sessionsDir, artifactsDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				engine.SyncAll(t.Context(), nil)

				c1, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r10-b5-a")
				require.NoError(t, err)
				assert.Equal(t, 6, c1.TotalOutputTokens)

				// Correct reply aa1 from 6 to 8 output tokens retaining id and timestamp.
				writeSubagentFixtureFile(t, childPath,
					`{"type":"session","version":3,"id":"prime-r10-b5-a","timestamp":"2026-08-08T12:00:02Z","cwd":"/workspace/prime"}`+"\n"+
						`{"type":"message","id":"au1","parentId":null,"timestamp":"2026-08-08T12:00:02Z","message":{"role":"user","content":"Child"}}`+"\n"+
						`{"type":"message","id":"aa1","parentId":"au1","timestamp":"2026-08-08T12:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}],"model":"intellect-3","usage":{"input":20,"output":8}}}`+"\n",
				)
				engine.SyncAll(t.Context(), nil)

				c2, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r10-b5-a")
				require.NoError(t, err)
				assert.Equal(t, 8, c2.TotalOutputTokens, "corrected child reply must not duplicate tokens")
				u2, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 8, u2.Totals.OutputTokens, "daily usage must reflect corrected child total 8")

				resyncStats := engine.ResyncAll(t.Context(), nil)
				require.False(t, resyncStats.Aborted)
				c3, err := testDB.GetSessionFull(t.Context(), "prime-agent:prime-r10-b5-a")
				require.NoError(t, err)
				assert.Equal(t, 8, c3.TotalOutputTokens)
				u3, err := testDB.GetDailyUsage(t.Context(), usagedb.UsageFilter{})
				require.NoError(t, err)
				assert.Equal(t, 8, u3.Totals.OutputTokens, "rebuild must retain exact total 8")
			})
		}
	})
}

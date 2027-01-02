// Package almafixture builds synthetic Alma databases without importing the parser.
package almafixture

import (
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// schema has the tables the parser reads, with their column types and
// constraints from the pinned producer:
// https://github.com/yetone/alma/blob/007150e3e8e2582ac43768856fd96dfdd469d896/electron/database-sqlite.ts
const schema = `
CREATE TABLE workspaces (
	id TEXT PRIMARY KEY, path TEXT NOT NULL, name TEXT NOT NULL,
	created_at TEXT NOT NULL, updated_at TEXT NOT NULL, worktree_branch TEXT
);
CREATE TABLE chat_threads (
	id TEXT PRIMARY KEY, title TEXT NOT NULL, model TEXT,
	is_generating BOOLEAN DEFAULT FALSE, reasoning_effort TEXT DEFAULT 'medium',
	metadata TEXT DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
	is_incognito INTEGER DEFAULT 0,
	workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL
);
CREATE TABLE chat_messages (
	id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, parent_id TEXT, slot_id TEXT,
	depth INTEGER NOT NULL DEFAULT 0, message TEXT NOT NULL, timestamp TEXT NOT NULL,
	metadata TEXT DEFAULT '{}', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
	parent_tool_call_id TEXT,
	FOREIGN KEY (thread_id) REFERENCES chat_threads(id) ON DELETE CASCADE
);
CREATE INDEX idx_messages_thread_id ON chat_messages(thread_id);
CREATE TABLE usage_records (
	id TEXT PRIMARY KEY, message_id TEXT NOT NULL, thread_id TEXT NOT NULL,
	model TEXT, provider_id TEXT, date TEXT NOT NULL,
	input_tokens INTEGER DEFAULT 0, output_tokens INTEGER DEFAULT 0,
	cached_input_tokens INTEGER DEFAULT 0, cache_write_input_tokens INTEGER DEFAULT 0,
	reasoning_tokens INTEGER DEFAULT 0, total_tokens INTEGER DEFAULT 0,
	timestamp TEXT NOT NULL, created_at TEXT NOT NULL,
	FOREIGN KEY (message_id) REFERENCES chat_messages(id) ON DELETE CASCADE,
	FOREIGN KEY (thread_id) REFERENCES chat_threads(id) ON DELETE CASCADE
);
CREATE TABLE aux_usage_records (
	id TEXT PRIMARY KEY, purpose TEXT NOT NULL, model TEXT, provider_id TEXT,
	thread_id TEXT, date TEXT NOT NULL,
	input_tokens INTEGER DEFAULT 0, output_tokens INTEGER DEFAULT 0,
	cached_input_tokens INTEGER DEFAULT 0, cache_write_input_tokens INTEGER DEFAULT 0,
	reasoning_tokens INTEGER DEFAULT 0, total_tokens INTEGER DEFAULT 0,
	timestamp TEXT NOT NULL, created_at TEXT NOT NULL
);`

// DB is a writable synthetic chat_threads.db.
type DB struct {
	*sql.DB

	Path string
}

// Open creates the database inside root and closes it when the test ends.
func Open(t *testing.T, root string) *DB {
	t.Helper()
	path := filepath.Join(root, "chat_threads.db")
	conn, err := sql.Open("sqlite3", path+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	db := &DB{DB: conn, Path: path}
	db.Run(t, schema)
	return db
}

// Run executes one or more statements.
func (d *DB) Run(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := d.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
}

// Thread is a chat_threads row. Zero fields get working defaults.
type Thread struct {
	ID         string
	Title      string
	ActivePath []string
	Incognito  bool
	Path       string // workspace folder
	Branch     string
}

const (
	Created = "2026-11-12T05:29:00.000Z"
	Updated = "2026-11-12T05:40:00.000Z"
)

// AddThread inserts a thread and, when it has a Path, its workspace.
func (d *DB) AddThread(t *testing.T, thread Thread) {
	t.Helper()
	metadata := map[string]any{}
	if thread.ActivePath != nil {
		metadata["activePath"] = thread.ActivePath
	}
	var workspace any
	if thread.Path != "" {
		workspace = "ws-" + thread.ID
		d.Run(t, `INSERT INTO workspaces (id, path, name, created_at, updated_at, worktree_branch)
			VALUES (?, ?, 'demo', ?, ?, ?)`,
			workspace, thread.Path, Created, Updated, thread.Branch)
	}
	d.Run(t, `INSERT INTO chat_threads
		(id, title, model, reasoning_effort, metadata, created_at, updated_at, is_incognito, workspace_id)
		VALUES (?, ?, 'p1:claude-sonnet-4-5', 'high', ?, ?, ?, ?, ?)`,
		thread.ID, thread.Title, encode(t, metadata), Created, Updated, thread.Incognito, workspace)
}

// Message is a chat_messages row. Body is the raw message JSON; when it is
// empty, the row holds Role and Parts.
type Message struct {
	ID             string
	ThreadID       string
	Role           string
	Parts          []map[string]any
	Body           string
	Timestamp      string
	Metadata       map[string]any
	ParentToolCall string
}

// Text returns a text part.
func Text(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

// AddMessage inserts a message.
func (d *DB) AddMessage(t *testing.T, m Message) {
	t.Helper()
	if m.Body == "" {
		m.Body = encode(t, map[string]any{"id": m.ID, "role": m.Role, "parts": m.Parts})
	}
	if m.Metadata == nil {
		m.Metadata = map[string]any{}
	}
	d.Run(t, `INSERT INTO chat_messages
		(id, thread_id, slot_id, message, timestamp, metadata, created_at, updated_at, parent_tool_call_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		m.ID, m.ThreadID, m.ID, m.Body, m.Timestamp, encode(t, m.Metadata),
		m.Timestamp, m.Timestamp, m.ParentToolCall)
}

// Usage holds token counts as Alma stores them: Input includes both caches.
type Usage struct {
	Model                                           string
	Input, Output, CacheRead, CacheWrite, Reasoning int
	Timestamp                                       string
}

// AddUsage records a message's usage.
func (d *DB) AddUsage(t *testing.T, threadID, messageID string, u Usage) {
	t.Helper()
	d.Run(t, `INSERT INTO usage_records
		(id, message_id, thread_id, model, provider_id, date, input_tokens, output_tokens,
		 cached_input_tokens, cache_write_input_tokens, reasoning_tokens, total_tokens, timestamp, created_at)
		VALUES (?, ?, ?, ?, 'p1', '2026-11-12', ?, ?, ?, ?, ?, ?, ?, ?)`,
		"usage_"+messageID, messageID, threadID, u.Model, u.Input, u.Output,
		u.CacheRead, u.CacheWrite, u.Reasoning, u.Input+u.Output, u.Timestamp, u.Timestamp)
}

// AddAuxUsage records usage that has no message.
func (d *DB) AddAuxUsage(t *testing.T, threadID, id, purpose string, u Usage) {
	t.Helper()
	d.Run(t, `INSERT INTO aux_usage_records
		(id, purpose, model, provider_id, thread_id, date, input_tokens, output_tokens,
		 cached_input_tokens, cache_write_input_tokens, reasoning_tokens, total_tokens, timestamp, created_at)
		VALUES (?, ?, ?, 'p1', ?, '2026-11-12', ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, purpose, u.Model, threadID, u.Input, u.Output,
		u.CacheRead, u.CacheWrite, u.Reasoning, u.Input+u.Output, u.Timestamp, u.Timestamp)
}

// AddTaskThread inserts a thread whose user asks for a parser review, which the
// assistant delegates to the subagent task-<id>.
func (d *DB) AddTaskThread(t *testing.T, id string) {
	t.Helper()
	d.AddThread(t, Thread{
		ID: id, Title: "Review the parser", ActivePath: []string{id + "--ask", id + "--reply"},
		Path: "/home/alice/dev/demo", Branch: "feat/review",
	})
	d.AddMessage(t, Message{
		ID: id + "--ask", ThreadID: id, Role: "user", Timestamp: "2026-11-12T05:30:00.000Z",
		Parts: []map[string]any{Text("Review the parser")},
	})
	d.AddMessage(t, Message{
		ID: id + "--reply", ThreadID: id, Role: "assistant", Timestamp: "2026-11-12T05:30:01.000Z",
		Metadata: map[string]any{"usage": map[string]any{"inputTokens": 700}},
		Parts: []map[string]any{
			{"type": "step-start"},
			{"type": "reasoning", "text": "A subagent can do this."},
			{
				"type": "tool-Task", "toolCallId": "call-" + id, "state": "output-available",
				"input": map[string]any{
					"description": "Review parser", "prompt": "Read parser.go and report bugs",
				},
				"output":             map[string]any{"taskId": "task-" + id, "status": "completed"},
				"executionStartedAt": 1794461402000, "executionDurationMs": 1500,
			},
			Text("The parser is fine."),
		},
	})
	d.AddMessage(t, Message{
		ID: id + "--subagent-task-" + id + "-1794461402000", ThreadID: id, Role: "assistant",
		Timestamp: "2026-11-12T05:30:02.000Z", ParentToolCall: "call-" + id,
		Metadata: map[string]any{
			"subagentTaskId": "task-" + id, "subagentModel": "p2:gpt-5-mini", "subagentEffort": "low",
		},
		Parts: []map[string]any{Text("No bugs found.")},
	})
	d.AddUsage(t, id, id+"--reply", Usage{
		Model: "p1:claude-sonnet-4-5", Input: 1000, Output: 200, CacheRead: 300,
		CacheWrite: 100, Reasoning: 50, Timestamp: "2026-11-12T05:30:01.000Z",
	})
	d.AddAuxUsage(t, id, "aux-"+id, "subagent", Usage{
		Model: "p2:gpt-5-mini", Input: 500, Output: 40, CacheRead: 100,
		Timestamp: "2026-11-12T05:30:04.000Z",
	})
}

func encode(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value, json.Deterministic(true))
	require.NoError(t, err)
	return string(raw)
}

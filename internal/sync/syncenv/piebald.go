package syncenv

import (
	"database/sql"
	"path/filepath"
	stdsync "sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

type PiebaldTestDB struct {
	Path string
	db   *sql.DB
}

const piebaldTestSchema = `
	CREATE TABLE projects (
		id INTEGER PRIMARY KEY,
		directory TEXT NOT NULL,
		name TEXT NOT NULL
	);
	CREATE TABLE chats (
		id INTEGER PRIMARY KEY,
		title TEXT NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		is_deleted BOOLEAN NOT NULL DEFAULT 0,
		message_count INTEGER NOT NULL DEFAULT 0,
		current_directory TEXT,
		worktree_path TEXT,
		branch_name TEXT,
		project_id INTEGER
	);
	CREATE TABLE messages (
		id INTEGER PRIMARY KEY,
		parent_chat_id INTEGER NOT NULL,
		parent_message_id INTEGER,
		role TEXT NOT NULL,
		model TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		input_tokens BIGINT,
		output_tokens BIGINT,
		reasoning_tokens BIGINT,
		cache_read_tokens BIGINT,
		cache_write_tokens BIGINT,
		status TEXT NOT NULL,
		finish_reason TEXT,
		error TEXT,
		enabled INTEGER NOT NULL DEFAULT 1
	);
	CREATE TABLE message_parts (
		id INTEGER PRIMARY KEY,
		parent_chat_message_id INTEGER NOT NULL,
		part_index INTEGER NOT NULL,
		part_type TEXT NOT NULL
	);
	CREATE TABLE message_part_text (
		message_part_id INTEGER PRIMARY KEY,
		is_thinking BOOLEAN NOT NULL DEFAULT FALSE
	);
	CREATE TABLE message_content_nodes (
		id INTEGER PRIMARY KEY,
		parent_text_part_id INTEGER NOT NULL,
		node_index INTEGER NOT NULL,
		node_type TEXT NOT NULL
	);
	CREATE TABLE message_node_text (
		node_id INTEGER PRIMARY KEY,
		content TEXT NOT NULL
	);
	CREATE TABLE message_part_tool_call (
		message_part_id INTEGER PRIMARY KEY,
		provider_tool_use_id TEXT NOT NULL,
		tool_name TEXT NOT NULL,
		tool_input TEXT NOT NULL,
		tool_result TEXT,
		tool_error TEXT,
		tool_state TEXT NOT NULL DEFAULT 'pending',
		sub_agent_chat_id INTEGER
	);
`

func CreatePiebaldDB(t *testing.T, dir string) *PiebaldTestDB {
	t.Helper()
	path := filepath.Join(dir, "app.db")
	CopySQLiteSchemaTemplate(
		t, path, "piebald", &piebaldSchemaOnce,
		&piebaldSchemaBytes, &errPiebaldSchema,
		piebaldTestSchema,
	)
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening piebald test db")
	t.Cleanup(func() { d.Close() })
	return &PiebaldTestDB{Path: path, db: d}
}

func (p *PiebaldTestDB) MustExec(t *testing.T, msg, query string, args ...any) {
	t.Helper()
	_, err := p.db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err, msg)
}

func (p *PiebaldTestDB) AddChat(t *testing.T, id int64, title, prompt, answer, updatedAt string) {
	t.Helper()
	p.MustExec(t, "insert project",
		`INSERT OR IGNORE INTO projects (id, directory, name) VALUES (1, '/repo/app', 'app')`,
	)
	p.MustExec(t, "insert chat",
		`INSERT INTO chats
			(id, title, created_at, updated_at, is_deleted, message_count, current_directory, branch_name, project_id)
		 VALUES (?, ?, '2026-05-01T10:00:00Z', ?, 0, 2, '/repo/app', 'main', 1)`,
		id, title, updatedAt,
	)
	userID := id*100 + 1
	assistantID := id*100 + 2
	p.MustExec(t, "insert user message",
		`INSERT INTO messages (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (?, ?, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`,
		userID, id,
	)
	p.AddTextPart(t, userID*10, userID, 0, prompt, false)
	p.MustExec(t, "insert assistant message",
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at,
			 input_tokens, output_tokens, cache_read_tokens, status, finish_reason)
		 VALUES (?, ?, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z',
			 10, 20, 5, 'completed', 'end_turn')`,
		assistantID, id,
	)
	p.AddTextPart(t, assistantID*10, assistantID, 0, answer, false)
	p.addToolPart(t, assistantID*10+1, assistantID, 1)
}

func (p *PiebaldTestDB) AddLegacyChat(
	t *testing.T, id int64, title, prompt, answer, updatedAt string,
) {
	t.Helper()
	p.MustExec(t, "insert project",
		`INSERT OR IGNORE INTO projects (id, directory, name) VALUES (1, '/repo/project', 'project')`,
	)
	p.MustExec(t, "insert legacy chat",
		`INSERT INTO chats
			(id, title, created_at, updated_at, is_deleted, message_count, worktree_path, branch_name, project_id)
		 VALUES (?, ?, '2026-05-01T10:00:00Z', ?, 0, 2, '/repo/worktree', 'feature', 1)`,
		id, title, updatedAt,
	)
	userID := id*100 + 1
	assistantID := id*100 + 2
	p.MustExec(t, "insert legacy user message",
		`INSERT INTO messages (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (?, ?, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`,
		userID, id,
	)
	p.AddTextPart(t, userID*10, userID, 0, prompt, false)
	p.MustExec(t, "insert legacy assistant message",
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at,
			 input_tokens, output_tokens, status)
		 VALUES (?, ?, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z',
			 10, 20, 'completed')`,
		assistantID, id,
	)
	p.AddTextPart(t, assistantID*10, assistantID, 0, answer, false)
}

func (p *PiebaldTestDB) AddTextPart(t *testing.T, partID, msgID int64, idx int, text string, thinking bool) {
	t.Helper()
	p.MustExec(t, "insert text part",
		`INSERT INTO message_parts (id, parent_chat_message_id, part_index, part_type)
		 VALUES (?, ?, ?, 'text')`, partID, msgID, idx)
	p.MustExec(t, "insert text part metadata",
		`INSERT INTO message_part_text (message_part_id, is_thinking) VALUES (?, ?)`, partID, thinking)
	p.MustExec(t, "insert text node",
		`INSERT INTO message_content_nodes (id, parent_text_part_id, node_index, node_type)
		 VALUES (?, ?, 0, 'text')`, partID+100000, partID)
	p.MustExec(t, "insert text node content",
		`INSERT INTO message_node_text (node_id, content) VALUES (?, ?)`, partID+100000, text)
}

func (p *PiebaldTestDB) addToolPart(t *testing.T, partID, msgID int64, idx int) {
	t.Helper()
	p.MustExec(t, "insert tool part",
		`INSERT INTO message_parts (id, parent_chat_message_id, part_index, part_type)
		 VALUES (?, ?, ?, 'tool_call')`, partID, msgID, idx)
	p.MustExec(t, "insert tool call",
		`INSERT INTO message_part_tool_call
			(message_part_id, provider_tool_use_id, tool_name, tool_input, tool_result, tool_state)
		 VALUES (?, 'toolu_1', 'ReadFile', '{"path":"README.md"}', 'file contents', 'completed')`,
		partID,
	)
}

func (p *PiebaldTestDB) AddChatWithFork(t *testing.T, chatID int64) {
	t.Helper()
	p.MustExec(t, "insert project",
		`INSERT OR IGNORE INTO projects (id, directory, name) VALUES (1, '/repo/app', 'app')`)
	p.MustExec(t, "insert chat",
		`INSERT INTO chats
			(id, title, created_at, updated_at, is_deleted, message_count, current_directory, branch_name, project_id)
		 VALUES (?, 'Forked chat', '2026-05-01T10:00:00Z', '2026-05-01T10:05:00Z', 0, 6, '/repo/app', 'main', 1)`,
		chatID)
	p.MustExec(t, "insert messages",
		`INSERT INTO messages (id, parent_chat_id, parent_message_id, role, model, created_at, updated_at, status, enabled)
		 VALUES (100, ?, NULL, 'user',      '',             '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed', 1),
		        (101, ?, 100,  'assistant', 'claude-test',  '2026-05-01T10:00:02Z', '2026-05-01T10:00:02Z', 'completed', 1),
		        (102, ?, 101,  'user',      '',             '2026-05-01T10:00:03Z', '2026-05-01T10:00:03Z', 'completed', 1),
		        (103, ?, 102,  'assistant', 'claude-test',  '2026-05-01T10:00:04Z', '2026-05-01T10:00:04Z', 'completed', 1),
		        (200, ?, 101,  'user',      '',             '2026-05-01T10:01:00Z', '2026-05-01T10:01:00Z', 'completed', 0),
		        (201, ?, 200,  'assistant', 'claude-test',  '2026-05-01T10:01:01Z', '2026-05-01T10:01:01Z', 'completed', 1)`,
		chatID, chatID, chatID, chatID, chatID, chatID)
	p.AddTextPart(t, 1100, 100, 0, "Main start", false)
	p.AddTextPart(t, 1101, 101, 0, "Main answer", false)
	p.AddTextPart(t, 1102, 102, 0, "Main followup", false)
	p.AddTextPart(t, 1103, 103, 0, "Main final", false)
	p.AddTextPart(t, 1200, 200, 0, "Fork question", false)
	p.AddTextPart(t, 1201, 201, 0, "Fork answer", false)
}

var piebaldSchemaOnce stdsync.Once

var piebaldSchemaBytes []byte

var errPiebaldSchema error

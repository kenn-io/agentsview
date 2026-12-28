package syncfixture

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

var (
	processProviderPiebaldSchemaOnce  stdsync.Once
	processProviderPiebaldSchemaBytes []byte
	errProcessProviderPiebaldSchema   error
)

const processProviderPiebaldSchema = `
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

func PiebaldSource(path string) parser.SourceRef {
	return parser.SourceRef{
		Provider:       parser.AgentPiebald,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
	}
}

func OpenPiebaldDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	copyProcessProviderPiebaldSchemaTemplate(t, path)
	database, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	return database
}

func copyProcessProviderPiebaldSchemaTemplate(t *testing.T, path string) {
	t.Helper()
	processProviderPiebaldSchemaOnce.Do(func() {
		processProviderPiebaldSchemaBytes, errProcessProviderPiebaldSchema = buildProcessProviderPiebaldSchemaTemplate()
	})
	require.NoError(t, errProcessProviderPiebaldSchema)
	require.NoError(t, os.WriteFile(path, processProviderPiebaldSchemaBytes, 0o644))
}

func buildProcessProviderPiebaldSchemaTemplate() ([]byte, error) {
	dir, err := os.MkdirTemp("", "agentsview-process-piebald-schema-*")
	if err != nil {
		return nil, fmt.Errorf("create piebald provider schema dir: %w", err)
	}
	defer os.RemoveAll(dir)

	path := filepath.Join(dir, "template.db")
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		return nil, fmt.Errorf("open piebald provider schema template: %w", err)
	}
	if _, err = database.ExecContext(context.Background(), processProviderPiebaldSchema); err != nil {
		_ = database.Close()
		return nil, fmt.Errorf("create piebald provider schema template: %w", err)
	}
	if err = database.Close(); err != nil {
		return nil, fmt.Errorf("close piebald provider schema template: %w", err)
	}
	bytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read piebald provider schema template: %w", err)
	}
	return bytes, nil
}

func SeedPiebaldChat(t *testing.T, database *sql.DB) {
	t.Helper()
	MustExec(t, database,
		`INSERT INTO projects (id, directory, name) VALUES (1, '/repo/app', 'app')`,
	)
	MustExec(t, database,
		`INSERT INTO chats
			(id, title, created_at, updated_at, is_deleted, message_count,
			 current_directory, branch_name, project_id)
		 VALUES (42, 'Provider Process', '2026-05-01T10:00:00Z',
			 '2026-05-01T10:05:00Z', 0, 2, '/repo/app', 'main', 1)`,
	)
	MustExec(t, database,
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (100, 42, 'user', '', '2026-05-01T10:00:01Z',
			 '2026-05-01T10:00:01Z', 'completed')`,
	)
	SeedPiebaldTextPart(
		t, database, 200, 100, 0, "Use the provider parser.",
	)
	MustExec(t, database,
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at,
			 input_tokens, output_tokens, cache_read_tokens, status, finish_reason)
		 VALUES (101, 42, 'assistant', 'claude-test',
			 '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z',
			 10, 20, 5, 'completed', 'end_turn')`,
	)
	SeedPiebaldTextPart(
		t, database, 201, 101, 0, "Provider parse complete.",
	)
}

func SeedPiebaldTextPart(
	t *testing.T,
	database *sql.DB,
	partID, msgID int64,
	idx int,
	text string,
) {
	t.Helper()
	MustExec(t, database,
		`INSERT INTO message_parts
			(id, parent_chat_message_id, part_index, part_type)
		 VALUES (?, ?, ?, 'text')`,
		partID, msgID, idx,
	)
	MustExec(t, database,
		`INSERT INTO message_part_text
			(message_part_id, is_thinking)
		 VALUES (?, 0)`,
		partID,
	)
	nodeID := partID + 100000
	MustExec(t, database,
		`INSERT INTO message_content_nodes
			(id, parent_text_part_id, node_index, node_type)
		 VALUES (?, ?, 0, 'text')`,
		nodeID, partID,
	)
	MustExec(t, database,
		`INSERT INTO message_node_text
			(node_id, content)
		 VALUES (?, ?)`,
		nodeID, text,
	)
}

func MustExec(
	t *testing.T,
	database *sql.DB,
	query string,
	args ...any,
) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
}

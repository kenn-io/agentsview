package piebald

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzPiebald = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentPiebald,
	Place:      placePiebaldFuzzInput,
	Seeds: []fuzztest.Seed{
		{File: "piebald/tool_input.json", Want: "go test ./internal/auth/..."},
		{File: "piebald/plain_text.txt", Want: "Please fix the flaky login test"},
	},
}

func FuzzProviderPiebald(f *testing.F) { fuzztest.Run(f, fuzzPiebald) }

// placePiebaldFuzzInput uses the input as the user's text node and as the
// assistant tool call's input and result. Piebald stores parts in
// normalized tables, so these are the columns that carry agent output.
func placePiebaldFuzzInput(t *testing.T, root string, data []byte) {
	t.Helper()
	dbPath := filepath.Join(root, PiebaldDBFilename)
	require.NoError(t, os.Rename(newPiebaldTestDB(t), dbPath))
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO chats
		 (id, title, created_at, updated_at, is_deleted, message_count, current_directory)
		 VALUES (42, 'Fuzz chat', '2026-05-01T10:00:00Z', '2026-05-01T10:05:00Z', 0, 2, '/home/user/code/app')`)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO messages
		 (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (100, 42, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`)
	seedPiebaldTextPart(t, dbPath, 200, 100, 0, string(data), false)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO messages
		 (id, parent_chat_id, role, model, created_at, updated_at, status, finish_reason)
		 VALUES (101, 42, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z', 'completed', 'end_turn')`)
	withPiebaldTestTx(t, dbPath, func(tx *sql.Tx) {
		execPiebaldTestTx(t, tx,
			`INSERT INTO message_parts (id, parent_chat_message_id, part_index, part_type)
			 VALUES (201, 101, 0, 'tool_call')`)
		execPiebaldTestTx(t, tx,
			`INSERT INTO message_part_tool_call
			 (message_part_id, provider_tool_use_id, tool_name, tool_input, tool_result, tool_state)
			 VALUES (201, 'toolu_1', 'Bash', ?, ?, 'completed')`, string(data), string(data))
	})
}

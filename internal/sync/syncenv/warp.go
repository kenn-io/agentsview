package syncenv

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// warpTestDB is a minimal Warp SQLite store for the sync test package,
// mirroring the schema the parser reads (agent_conversations + ai_queries).
type warpTestDB struct {
	Path string
	DB   *sql.DB
}

func CreateWarpDB(t *testing.T, dir string) *warpTestDB {
	t.Helper()
	path := filepath.Join(dir, "warp.sqlite")
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening warp test db")
	t.Cleanup(func() { _ = d.Close() })
	_, err = d.ExecContext(t.Context(), `
		CREATE TABLE agent_conversations (
			id INTEGER PRIMARY KEY NOT NULL,
			conversation_id TEXT NOT NULL,
			conversation_data TEXT NOT NULL,
			last_modified_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE UNIQUE INDEX ux_agent_conversations_conversation_id
			ON agent_conversations (conversation_id);
		CREATE TABLE ai_queries (
			id INTEGER PRIMARY KEY NOT NULL,
			exchange_id TEXT NOT NULL,
			conversation_id TEXT NOT NULL,
			start_ts DATETIME NOT NULL,
			input TEXT NOT NULL,
			working_directory TEXT,
			output_status TEXT NOT NULL,
			model_id TEXT NOT NULL DEFAULT ''
		);
		CREATE UNIQUE INDEX ux_ai_queries_exchange_id
			ON ai_queries(exchange_id);
	`)
	require.NoError(t, err, "creating warp schema")
	return &warpTestDB{Path: path, DB: d}
}

// AddConversation seeds one Warp conversation with one user-query exchange per
// prompt. conversation_data stays "{}" so no aggregate tool messages are
// synthesized and the message count equals the number of prompts.
func (w *warpTestDB) AddConversation(
	t *testing.T, convID, lastModified string, prompts ...string,
) {
	t.Helper()
	_, err := w.DB.ExecContext(t.Context(),
		`INSERT INTO agent_conversations
			(conversation_id, conversation_data, last_modified_at)
		 VALUES (?, '{}', ?)`,
		convID, lastModified,
	)
	require.NoError(t, err, "insert warp conversation")
	for i, p := range prompts {
		input := fmt.Sprintf(`[{"Query":{"text":%q,"context":[]}}]`, p)
		_, err := w.DB.ExecContext(t.Context(),
			`INSERT INTO ai_queries
				(exchange_id, conversation_id, start_ts, input,
				 working_directory, output_status, model_id)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("%s-ex-%d", convID, i), convID,
			fmt.Sprintf("2026-04-07 09:5%d:00.000000", i), input,
			"/Users/alice/code/myproject", `"Completed"`, "auto-genius",
		)
		require.NoError(t, err, "insert warp exchange")
	}
}

package syncenv

import (
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

type forgeTestDB struct {
	Path string
	db   *sql.DB
}

func CreateForgeDB(t *testing.T, dir string) *forgeTestDB {
	t.Helper()
	path := filepath.Join(dir, ".forge.db")
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening forge test db")
	fixture := &forgeTestDB{Path: path, db: d}
	t.Cleanup(func() {
		if fixture.db != nil {
			_ = fixture.db.Close()
		}
	})

	schema := `
		CREATE TABLE conversations (
			conversation_id TEXT PRIMARY KEY NOT NULL,
			title TEXT,
			workspace_id BIGINT NOT NULL,
			context TEXT,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP,
			metrics TEXT
		);
	`
	_, err = d.ExecContext(t.Context(), schema)
	require.NoError(t, err, "creating forge schema")
	return fixture
}

func (f *forgeTestDB) Close(t *testing.T) {
	t.Helper()
	require.NoError(t, f.db.Close())
	f.db = nil
}

func (f *forgeTestDB) MustExec(t *testing.T, msg, query string, args ...any) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err, msg)
}

func (f *forgeTestDB) AddConversation(
	t *testing.T,
	conversationID, title, context, createdAt, updatedAt, metrics string,
) {
	t.Helper()
	f.MustExec(t, "insert conversation",
		`INSERT INTO conversations
			(conversation_id, title, workspace_id, context, created_at, updated_at, metrics)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		conversationID, title, int64(1), context, createdAt, updatedAt, metrics,
	)
}

func ForgeTestContext(t *testing.T, userPrompt, finalAnswer string) string {
	t.Helper()
	messages := []map[string]any{
		{
			"message": map[string]any{
				"text": map[string]any{
					"role":      "System",
					"content":   "<system_information>\n<current_working_directory>/home/mj/dev/projects/agentsview</current_working_directory>\n</system_information>",
					"model":     "gpt-5.4",
					"timestamp": "2026-05-02T09:58:15.741021507Z",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     map[string]any{"actual": 0},
				"completion_tokens": map[string]any{"actual": 0},
				"cached_tokens":     map[string]any{"actual": 0},
			},
		},
		{
			"message": map[string]any{
				"text": map[string]any{
					"role":        "User",
					"content":     userPrompt,
					"raw_content": map[string]any{"Text": userPrompt},
					"model":       "gpt-5.4",
					"timestamp":   "2026-05-02T09:58:16.000000000Z",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     map[string]any{"actual": 100},
				"completion_tokens": map[string]any{"actual": 5},
				"cached_tokens":     map[string]any{"actual": 20},
			},
		},
		{
			"message": map[string]any{
				"text": map[string]any{
					"role":    "Assistant",
					"content": "",
					"tool_calls": []map[string]any{{
						"name":      "read",
						"call_id":   "call_read_1",
						"arguments": map[string]any{"file_path": "/tmp/example.go", "show_line_numbers": true},
					}},
					"model": "gpt-5.4",
					"reasoning_details": []map[string]any{{
						"text": "Inspecting the code first.",
					}},
					"timestamp": "2026-05-02T09:58:17.000000000Z",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     map[string]any{"actual": 120},
				"completion_tokens": map[string]any{"actual": 10},
				"cached_tokens":     map[string]any{"actual": 30},
			},
		},
		{
			"message": map[string]any{
				"tool": map[string]any{
					"name":    "read",
					"call_id": "call_read_1",
					"output": map[string]any{
						"is_error": false,
						"values": []map[string]any{{
							"text": "<file path=\"/tmp/example.go\">package main</file>",
						}},
					},
				},
			},
		},
		{
			"message": map[string]any{
				"text": map[string]any{
					"role":        "Assistant",
					"content":     finalAnswer,
					"raw_content": map[string]any{"Text": finalAnswer},
					"model":       "gpt-5.4",
					"timestamp":   "2026-05-02T09:58:18.000000000Z",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     map[string]any{"actual": 140},
				"completion_tokens": map[string]any{"actual": 40},
				"cached_tokens":     map[string]any{"actual": 35},
			},
		},
	}
	root := map[string]any{
		"conversation_id": "forge-sync-1",
		"messages":        messages,
	}
	raw, err := json.Marshal(root)
	require.NoError(t, err)
	return string(raw)
}

func (f *forgeTestDB) SaveContext(t *testing.T, updatedAt string, entries ...map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"messages": entries})
	require.NoError(t, err)
	f.MustExec(t, "save conversation", `INSERT INTO conversations
		(conversation_id, title, workspace_id, context, created_at, updated_at, metrics)
		VALUES ('compacted', 'Garden', 1, ?, '2026-05-02 09:00:00', ?, '{}')
		ON CONFLICT(conversation_id) DO UPDATE SET context = excluded.context, updated_at = excluded.updated_at`,
		string(raw), updatedAt)
}

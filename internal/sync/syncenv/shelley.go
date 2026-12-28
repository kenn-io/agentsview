package syncenv

import (
	"database/sql"
	"path/filepath"
	stdsync "sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

const shelleyTestSchema = `
CREATE TABLE conversations (
	conversation_id TEXT PRIMARY KEY,
	slug TEXT,
	user_initiated BOOLEAN NOT NULL DEFAULT TRUE,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	cwd TEXT,
	archived BOOLEAN NOT NULL DEFAULT FALSE,
	parent_conversation_id TEXT,
	model TEXT,
	current_generation INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE messages (
	message_id TEXT PRIMARY KEY,
	conversation_id TEXT NOT NULL,
	sequence_id INTEGER NOT NULL,
	type TEXT NOT NULL,
	llm_data TEXT,
	user_data TEXT,
	usage_data TEXT,
	display_data TEXT,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	generation INTEGER NOT NULL DEFAULT 1,
	excluded_from_context BOOLEAN NOT NULL DEFAULT FALSE
);
`

// ShelleyMsg is a minimal message fixture for the integration DB.
type ShelleyMsg struct {
	Seq      int
	MsgType  string
	LlmData  string
	UsageDat string
	Created  string
}

func CreateShelleyDB(t *testing.T, dir string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "shelley.db")
	CopySQLiteSchemaTemplate(
		t, dbPath, "shelley", &shelleySchemaOnce,
		&shelleySchemaBytes, &errShelleySchema,
		shelleyTestSchema,
	)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open shelley test db")
	defer db.Close()
	return dbPath
}

func SeedShelleyConvo(
	t *testing.T, dbPath, id, slug, cwd, model, parent string,
	userInitiated bool, created, updated string, msgs []ShelleyMsg,
) {
	t.Helper()

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO conversations
			(conversation_id, slug, user_initiated, created_at,
			 updated_at, cwd, parent_conversation_id, model)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, slug, userInitiated, created, updated, cwd,
		nullIfEmpty(parent), nullIfEmpty(model),
	)
	require.NoError(t, err, "insert conversation %s", id)
	for _, m := range msgs {
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO messages
				(message_id, conversation_id, sequence_id, type,
				 llm_data, usage_data, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id+"-m"+string(rune('0'+m.Seq)), id, m.Seq, m.MsgType,
			nullIfEmpty(m.LlmData), nullIfEmpty(m.UsageDat), m.Created,
		)
		require.NoError(t, err, "insert message %s/%d", id, m.Seq)
	}
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func MainConvoMsgs() []ShelleyMsg {
	return []ShelleyMsg{
		{
			1, "user",
			`{"Role":0,"Content":[{"Type":2,"Text":"hello shelley"}]}`,
			"", "2026-06-15T10:00:00Z",
		},
		{
			2, "agent",
			`{"Role":1,"Content":[{"Type":2,"Text":"hi"},` +
				`{"ID":"toolu_x","Type":5,"ToolName":"bash","ToolInput":{"cmd":"ls"}}]}`,
			`{"input_tokens":500,"cache_read_input_tokens":0,` +
				`"cache_creation_input_tokens":0,"output_tokens":50,` +
				`"model":"claude-sonnet-4-6"}`,
			"2026-06-15T10:00:05Z",
		},
		{
			3, "tool",
			`{"Role":0,"Content":[{"Type":6,"ToolUseID":"toolu_x",` +
				`"ToolResult":[{"Type":2,"Text":"file1"}]}]}`,
			"", "2026-06-15T10:00:06Z",
		},
	}
}

var shelleySchemaOnce stdsync.Once

var shelleySchemaBytes []byte

var errShelleySchema error

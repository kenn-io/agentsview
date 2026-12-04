package testutil

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

const omnigentSplitSyncDDL = `
CREATE TABLE conversations (
	workspace_id BIGINT NOT NULL DEFAULT 0, id VARCHAR(64),
	created_at INTEGER, updated_at INTEGER, title TEXT,
	parent_conversation_id VARCHAR(64), root_conversation_id VARCHAR(64),
	next_position INTEGER, PRIMARY KEY (workspace_id, id)
);
CREATE INDEX ix_conversations_updated_at
	ON conversations(workspace_id, updated_at, id);
CREATE TABLE omnigent_conversation_metadata (
	workspace_id BIGINT NOT NULL DEFAULT 0, id VARCHAR(64),
	kind SMALLINT, sub_agent_name VARCHAR(128), session_usage TEXT,
	workspace VARCHAR(2048), git_branch VARCHAR(255),
	PRIMARY KEY (workspace_id, id)
);
CREATE TABLE agent_configuration (
	workspace_id BIGINT NOT NULL DEFAULT 0, conversation_id VARCHAR(64),
	agent_id VARCHAR(64), reasoning_effort VARCHAR(32),
	model_override VARCHAR(128), harness_override VARCHAR(64),
	PRIMARY KEY (workspace_id, conversation_id)
);
CREATE TABLE conversation_items (
	workspace_id BIGINT NOT NULL DEFAULT 0,
	conversation_id VARCHAR(64) NOT NULL, id VARCHAR(64) NOT NULL,
	position INTEGER NOT NULL, type SMALLINT NOT NULL,
	data TEXT NOT NULL, search_text TEXT NOT NULL,
	PRIMARY KEY (workspace_id, conversation_id, id)
);
CREATE INDEX ix_conversation_items_conversation_id_position
	ON conversation_items(workspace_id, conversation_id, position);`

// WriteOmnigentSplitSyncDB creates a database with the requested conversations.
func WriteOmnigentSplitSyncDB(t *testing.T, root string, count int) string {
	t.Helper()

	path := filepath.Join(root, "chat.db")
	database, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(),
		`CREATE TABLE alembic_version (version_num VARCHAR(32) NOT NULL)`,
	)
	require.NoError(t, err)
	for statement := range strings.SplitSeq(omnigentSplitSyncDDL, ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		_, err = database.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	_, err = database.ExecContext(t.Context(), `INSERT INTO alembic_version VALUES ('split-sync-test')`)
	require.NoError(t, err)
	tx, err := database.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	for i := range count {
		id := fmt.Sprintf("conv_%04d", i)
		updatedAt := int64(1_700_000_000 + i)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO conversations
			(workspace_id, id, created_at, updated_at, title, root_conversation_id)
			VALUES (0, ?, ?, ?, ?, ?)`,
			id, updatedAt-1, updatedAt, id, id)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO omnigent_conversation_metadata
			(workspace_id, id, kind, workspace)
			VALUES (0, ?, 1, '/work/project')`, id)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO conversation_items
			(workspace_id, conversation_id, id, position, type, data, search_text)
			VALUES (0, ?, ?, 0, 1, ?, 'initial')`, id, id+"_0",
			`{"role":"user","content":[{"type":"input_text","text":"initial"}]}`)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, database.Close())
	return path
}

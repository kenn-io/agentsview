package syncfixture

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func WritePiCopy(t *testing.T, root, id string, prompts int) string {
	t.Helper()
	lines := []string{fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-01-01T00:00:00Z","cwd":"/workspace/app"}`, id)}
	for i := range prompts {
		lines = append(lines, fmt.Sprintf(`{"type":"message","id":"m%d","message":{"role":"user","content":[{"type":"text","text":"prompt %d"}]}}`, i, i))
	}
	path := filepath.Join(root, "encoded-cwd", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func SeedActiveBaselineSource(
	t *testing.T,
	database *archivedb.DB,
	agent parser.AgentType,
	id string,
	path string,
) {
	t.Helper()
	size := int64(1)
	mtime := int64(1)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: id, Agent: string(agent), Project: "project", Machine: "local",
		FilePath: &path, FileSize: &size, FileMtime: &mtime,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), id, db.CurrentDataVersion()))
}

// NewContainerTestDB creates a real SQLite file named like an OpenCode
// container, so the pass's post-discovery recapture has something to stat.
func NewContainerTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open container db")
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), "CREATE TABLE session (id TEXT PRIMARY KEY)")
	require.NoError(t, err, "create session table")
	return path, conn
}

const SemanticTestAgent parser.AgentType = "semantic-sync-test"

func MissingS3ObjectError() error {
	return &types.NoSuchKey{Message: new("not found")}
}

func JSONString(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}

func CountSQLiteQueryPreparations(t *testing.T, database *sql.DB) *atomic.Int64 {
	t.Helper()
	var preparations atomic.Int64
	conn, err := database.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		// SQLite calls the authorizer during SQL compilation.
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, _, _, _ string) int {
			if op == sqlite3.SQLITE_SELECT {
				preparations.Add(1)
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	return &preparations
}

func SeedUnrelatedSessions(
	t *testing.T, database *archivedb.DB, count int, prefix string,
) {
	t.Helper()

	root := t.TempDir()
	// These rows supply archive cardinality while changed-source ingestion stays real.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(t.Context(), `INSERT INTO sessions (id, agent, project, machine, file_path, message_count, user_message_count, parser_relationship_type) VALUES (?, 'claude', 'cold', 'local', ?, 1, 1, '')`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := range count {
			id := fmt.Sprintf("%s%05d", prefix, i)
			path := filepath.Join(root, fmt.Sprintf("%05d.jsonl", i))
			if _, err := stmt.ExecContext(t.Context(), id, path); err != nil {
				return err
			}
		}
		return nil
	}))

	var stored int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		"SELECT count(*) FROM sessions WHERE project = 'cold' AND agent = 'claude' AND machine = 'local' AND message_count = 1 AND user_message_count = 1 AND file_path IS NOT NULL",
	).Scan(&stored))
	require.Equal(t, count, stored)
}

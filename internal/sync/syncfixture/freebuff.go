package syncfixture

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser/freebuff"
)

const freebuffDesktopSyncSchema = `
	CREATE TABLE projects (id TEXT PRIMARY KEY, root_path TEXT NOT NULL, created_at INTEGER NOT NULL);
	CREATE TABLE threads (
		id TEXT PRIMARY KEY, project_id TEXT NOT NULL, project_path TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT 'New thread', status TEXT NOT NULL DEFAULT 'open',
		model TEXT, branch TEXT, last_turn_finished_at INTEGER, last_turn_outcome TEXT,
		created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, harness_state TEXT
	);
	CREATE TABLE messages (
		seq INTEGER PRIMARY KEY AUTOINCREMENT, thread_id TEXT NOT NULL, role TEXT NOT NULL,
		parts_json TEXT NOT NULL DEFAULT '[]', attachments_json TEXT NOT NULL DEFAULT '[]',
		metrics_json TEXT NOT NULL DEFAULT '{}', ts INTEGER NOT NULL
	);
`

const FreebuffDesktopSyncTS = int64(1_789_093_626_487)

func SeedFreebuffDesktopStore(t *testing.T, projectsRoot, slug, threadID, rootPath string) string {
	t.Helper()
	dir := filepath.Join(projectsRoot, slug)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	dbPath := filepath.Join(dir, freebuff.FreebuffDesktopDBName)
	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	MustExec(t, store, freebuffDesktopSyncSchema)
	MustExec(t, store,
		`INSERT INTO projects (id, root_path, created_at) VALUES ('p1', ?, ?)`,
		rootPath, FreebuffDesktopSyncTS)
	MustExec(t, store, `
		INSERT INTO threads (id, project_id, project_path, title, status, model, branch, last_turn_outcome, created_at, updated_at)
		VALUES (?, 'p1', ?, 'Desktop thread', 'closed', 'z-ai/glm-5.3-flash', 'main', 'completed', ?, ?)
	`, threadID, rootPath, FreebuffDesktopSyncTS, FreebuffDesktopSyncTS)
	MustExec(t, store, `
		INSERT INTO messages (thread_id, role, parts_json, metrics_json, ts) VALUES
		(?, 'user', '[{"kind":"text","text":"Inspect auth."}]', '{}', ?),
		(?, 'assistant', '[{"kind":"text","text":"Checked."}]',
		 '{"context":{"usedTokens":64799},"usage":{"inputTokens":4000,"cachedInputTokens":3000,"outputTokens":120},"costUsd":0,"usageIncomplete":0}', ?)
	`, threadID, FreebuffDesktopSyncTS, threadID, FreebuffDesktopSyncTS+1)
	return dbPath
}

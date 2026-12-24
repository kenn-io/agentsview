package opencodefixture

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func WriteStorageSession(
	tb testing.TB,
	root, sessionSubdir, sessionID, project, title string,
) string {
	tb.Helper()
	sessionPath := filepath.Join(
		root, "storage", sessionSubdir, "global", sessionID+".json",
	)
	WriteStorageFile(tb, sessionPath, map[string]any{
		"id":        sessionID,
		"directory": filepath.Join("/home/user/code", project),
		"title":     title,
		"time": map[string]any{
			"created": int64(1700000000000),
			"updated": int64(1700000060000),
		},
	})
	WriteStorageFile(tb, filepath.Join(
		root, "storage", "message", sessionID, "msg_1.json",
	), map[string]any{
		"id":        "msg_1",
		"sessionID": sessionID,
		"role":      "user",
		"time": map[string]any{
			"created": int64(1700000000000),
		},
	})
	WriteStorageFile(tb, filepath.Join(
		root, "storage", "part", "msg_1", "prt_1.json",
	), map[string]any{
		"id":        "prt_1",
		"sessionID": sessionID,
		"messageID": "msg_1",
		"type":      "text",
		"text":      "Hello from storage",
		"time": map[string]any{
			"created": int64(1700000000000),
		},
	})
	return sessionPath
}

func NewDBAt(
	t *testing.T,
	dbPath string,
) (string, *Seeder, *sql.DB) {
	t.Helper()
	CopyOpenCodeSchemaTemplate(t, dbPath)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open test db")
	// Close before TempDir cleanup: Windows cannot delete a database file
	// that still has an open handle. Close is idempotent, so tests that
	// close the writer themselves are unaffected.
	t.Cleanup(func() { _ = db.Close() })
	return dbPath, &Seeder{DB: db, T: t}, db
}

// openCodeSchema matches the real OpenCode database schema.
// Role and part type live inside the JSON data columns.
const openCodeSchema = `
CREATE TABLE project (
	id TEXT PRIMARY KEY,
	worktree TEXT NOT NULL,
	time_created INTEGER NOT NULL DEFAULT 0,
	time_updated INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE session (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	parent_id TEXT,
	title TEXT,
	directory TEXT NOT NULL DEFAULT '',
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	FOREIGN KEY (project_id) REFERENCES project(id)
);

CREATE TABLE message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL,
	FOREIGN KEY (session_id) REFERENCES session(id)
);

CREATE TABLE part (
	id TEXT PRIMARY KEY,
	message_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL,
	FOREIGN KEY (message_id) REFERENCES message(id)
);

-- SQLite does not index a foreign key automatically. Production OpenCode
-- declares these, and the per-session freshness lookups depend on them, so the
-- fixture must carry them or plan assertions prove nothing.
CREATE INDEX message_session_time_created_id_idx
	ON message (session_id, time_created, id);
CREATE INDEX part_session_idx ON part (session_id);
CREATE INDEX part_message_id_id_idx ON part (message_id, id);
`

type openCodeSeedExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type Seeder struct {
	DB   *sql.DB
	exec openCodeSeedExecer
	T    *testing.T
}

func (s *Seeder) executor() openCodeSeedExecer {
	if s.exec != nil {
		return s.exec
	}
	return s.DB
}

func (s *Seeder) InTransaction(ctx context.Context, seed func(*Seeder)) {
	s.T.Helper()
	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(s.T, err, "begin seed transaction")
	defer func() { _ = tx.Rollback() }()

	seed(&Seeder{DB: s.DB, exec: tx, T: s.T})
	require.NoError(s.T, tx.Commit(), "commit seed transaction")
}

func (s *Seeder) AddProject(id, worktree string) {
	s.T.Helper()
	_, err := s.executor().Exec(`INSERT INTO project (id, worktree) VALUES (?, ?)`, id, worktree)
	require.NoError(s.T, err, "add project")
}

func (s *Seeder) AddSession(id, projectID, parentID, title string, timeCreated, timeUpdated int64) {
	s.T.Helper()

	var pID, tStr any
	if parentID != "" {
		pID = parentID
	}
	if title != "" {
		tStr = title
	}

	// Omit directory so the same helper works on legacy schemas that
	// lack the column; modern fixtures default directory to ''.
	_, err := s.executor().Exec(
		`INSERT INTO session
			(id, project_id, parent_id, title, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, projectID, pID, tStr, timeCreated, timeUpdated,
	)
	require.NoError(s.T, err, "add session")
}

func (s *Seeder) AddSessionDirectory(
	id, projectID, parentID, title, directory string,
	timeCreated, timeUpdated int64,
) {
	s.T.Helper()

	var pID, tStr any
	if parentID != "" {
		pID = parentID
	}
	if title != "" {
		tStr = title
	}

	_, err := s.executor().Exec(
		`INSERT INTO session
			(id, project_id, parent_id, title, directory,
			 time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, projectID, pID, tStr, directory, timeCreated, timeUpdated,
	)
	require.NoError(s.T, err, "add session with directory")
}

func (s *Seeder) AddMessage(id, sessionID string, timeCreated, timeUpdated int64, data string) {
	s.T.Helper()
	_, err := s.executor().Exec(`INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)`,
		id, sessionID, timeCreated, timeUpdated, data)
	require.NoError(s.T, err, "add message")
}

func (s *Seeder) AddPart(id, messageID, sessionID string, timeCreated, timeUpdated int64, data string) {
	s.T.Helper()
	_, err := s.executor().Exec(`INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?)`,
		id, messageID, sessionID, timeCreated, timeUpdated, data)
	require.NoError(s.T, err, "add part")
}

func NewDB(t *testing.T) (string, *Seeder, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	CopyOpenCodeSchemaTemplate(t, dbPath)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open test db")
	// Close before TempDir cleanup: Windows cannot delete a database file
	// that still has an open handle. Close is idempotent, so tests that
	// close the writer themselves are unaffected.
	t.Cleanup(func() { _ = db.Close() })

	seeder := &Seeder{DB: db, T: t}
	return dbPath, seeder, db
}

var (
	openCodeSchemaTemplateOnce  sync.Once
	openCodeSchemaTemplateBytes []byte
	errOpenCodeSchemaTemplate   error
)

func CopyOpenCodeSchemaTemplate(t *testing.T, dbPath string) {
	t.Helper()

	openCodeSchemaTemplateOnce.Do(func() {
		openCodeSchemaTemplateBytes, errOpenCodeSchemaTemplate = buildOpenCodeSchemaTemplate(t.Context())
	})
	require.NoError(t, errOpenCodeSchemaTemplate)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755),
		"mkdir opencode test db dir")
	require.NoError(t, os.WriteFile(dbPath, openCodeSchemaTemplateBytes, 0o644),
		"copy opencode schema template")
}

func buildOpenCodeSchemaTemplate(ctx context.Context) ([]byte, error) {
	dir, err := os.MkdirTemp("", "agentsview-opencode-schema-*")
	if err != nil {
		return nil, fmt.Errorf("create opencode schema template dir: %w", err)
	}
	defer os.RemoveAll(dir)

	dbPath := filepath.Join(dir, "opencode.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open opencode schema template: %w", err)
	}
	if _, err = db.ExecContext(ctx, openCodeSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create opencode schema template: %w", err)
	}
	if err = db.Close(); err != nil {
		return nil, fmt.Errorf("close opencode schema template: %w", err)
	}
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		return nil, fmt.Errorf("read opencode schema template: %w", err)
	}
	return raw, nil
}

func WriteStorageFile(
	tb testing.TB, path string, data any,
) {
	tb.Helper()

	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755),
		"mkdir %s", filepath.Dir(path))
	raw, err := json.Marshal(data)
	require.NoError(tb, err, "marshal %s", path)
	require.NoError(tb, os.WriteFile(path, raw, 0o644), "write %s", path)
}

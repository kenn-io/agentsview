package syncenv

import (
	"database/sql"
	"encoding/json/v2"
	"maps"
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// OpenCodeTestDB manages an OpenCode SQLite database for tests.
type openCodeTestExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type OpenCodeTestDB struct {
	Path string
	DB   *sql.DB
	exec openCodeTestExecer
}

var openCodeLikeSchemaOnce stdsync.Once

var openCodeLikeSchemaBytes []byte

var errOpenCodeLikeSchema error

// OpenCodeLikeSchema mirrors the production OpenCode container schema,
// including the project/message/part time_updated columns. Those columns are
// the per-session change signal (openCodeCompositeMtimeExpr); a fixture that
// omitted them could not model shared-container freshness at all, which is how
// the whole-container re-parse regression went unnoticed.
const OpenCodeLikeSchema = `
	CREATE TABLE project (
		id TEXT PRIMARY KEY,
		worktree TEXT NOT NULL,
		time_updated INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE session (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		parent_id TEXT,
		title TEXT,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL
	);
	CREATE TABLE message (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		data TEXT NOT NULL,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE part (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		message_id TEXT NOT NULL,
		data TEXT NOT NULL,
		time_created INTEGER NOT NULL,
		time_updated INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX message_session_time_created_id_idx
		ON message (session_id, time_created, id);
	CREATE INDEX part_session_idx ON part (session_id);
	CREATE INDEX part_message_id_id_idx ON part (message_id, id);
`

// CreateOpenCodeDB creates a minimal OpenCode SQLite database
// with the required schema (project, session, message, part
// tables). Returns a handle for inserting test data.
func CreateOpenCodeDB(t *testing.T, dir string) *OpenCodeTestDB {
	t.Helper()
	return CreateOpenCodeLikeDB(
		t, filepath.Join(dir, "opencode.db"), "opencode",
	)
}

func CreateKiloDB(t *testing.T, dir string) *OpenCodeTestDB {
	t.Helper()
	return CreateOpenCodeLikeDB(
		t, filepath.Join(dir, "kilo.db"), "kilo",
	)
}

func CreateOpenCodeLikeDB(
	t *testing.T, path, label string,
) *OpenCodeTestDB {
	t.Helper()
	CopySQLiteSchemaTemplate(
		t, path, label, &openCodeLikeSchemaOnce,
		&openCodeLikeSchemaBytes, &errOpenCodeLikeSchema,
		OpenCodeLikeSchema,
	)
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening %s test db", label)
	t.Cleanup(func() { d.Close() })
	return &OpenCodeTestDB{Path: path, DB: d}
}

func (oc *OpenCodeTestDB) MustExec(t *testing.T, msg, query string, args ...any) {
	t.Helper()
	executor := oc.exec
	if executor == nil {
		executor = oc.DB
	}
	_, err := executor.Exec(query, args...)
	require.NoError(t, err, msg)
}

func (oc *OpenCodeTestDB) InTransaction(
	t *testing.T,
	seed func(*OpenCodeTestDB),
) {
	t.Helper()
	tx, err := oc.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err, "begin OpenCode seed transaction")
	defer func() { _ = tx.Rollback() }()

	seed(&OpenCodeTestDB{Path: oc.Path, DB: oc.DB, exec: tx})
	require.NoError(t, tx.Commit(), "commit OpenCode seed transaction")
}

func (oc *OpenCodeTestDB) AddProject(
	t *testing.T, id, worktree string,
) {
	t.Helper()
	oc.MustExec(t, "insert project",
		"INSERT INTO project (id, worktree, time_updated) VALUES (?, ?, ?)",
		id, worktree, 0,
	)
}

// UpdateProjectWorktree changes both fields as OpenCode does on a move.
func (oc *OpenCodeTestDB) UpdateProjectWorktree(
	t *testing.T, id, worktree string, timeUpdated int64,
) {
	t.Helper()
	oc.MustExec(t, "update project worktree",
		"UPDATE project SET worktree = ?, time_updated = ? WHERE id = ?",
		worktree, timeUpdated, id,
	)
}

func (oc *OpenCodeTestDB) AddSession(
	t *testing.T,
	id, projectID string,
	timeCreated, timeUpdated int64,
) {
	t.Helper()
	oc.MustExec(t, "insert session",
		`INSERT INTO session
			(id, project_id, time_created, time_updated)
		 VALUES (?, ?, ?, ?)`,
		id, projectID, timeCreated, timeUpdated,
	)
}

func (oc *OpenCodeTestDB) UpdateSessionTime(
	t *testing.T, id string, timeUpdated int64,
) {
	t.Helper()
	oc.MustExec(t, "update session time",
		"UPDATE session SET time_updated = ? WHERE id = ?",
		timeUpdated, id,
	)
}

func (oc *OpenCodeTestDB) AddMessage(
	t *testing.T,
	id, sessionID, role string,
	timeCreated int64,
) {
	t.Helper()
	data, err := json.Marshal(map[string]string{
		"role": role,
	})
	require.NoError(t, err, "marshal message")
	oc.MustExec(t, "insert message",
		`INSERT INTO message
			(id, session_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?)`,
		id, sessionID, string(data), timeCreated, timeCreated,
	)
}

func (oc *OpenCodeTestDB) UpdateMessageData(
	t *testing.T, id string, data map[string]any,
) {
	t.Helper()
	raw, err := json.Marshal(data)
	require.NoError(t, err, "marshal message update")
	// Production OpenCode bumps time_updated on an in-place row edit; the
	// per-session composite freshness signal depends on it.
	oc.MustExec(t, "update message data",
		`UPDATE message SET data = ?, time_updated = time_updated + 1
		 WHERE id = ?`,
		string(raw), id,
	)
}

func (oc *OpenCodeTestDB) AddTextPart(
	t *testing.T,
	id, sessionID, messageID, content string,
	timeCreated int64,
) {
	t.Helper()
	data, err := json.Marshal(map[string]string{
		"type":    "text",
		"content": content,
	})
	require.NoError(t, err, "marshal text part")
	oc.MustExec(t, "insert part",
		`INSERT INTO part
			(id, session_id, message_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, sessionID, messageID, string(data), timeCreated, timeCreated,
	)
}

func (oc *OpenCodeTestDB) AddToolPart(
	t *testing.T,
	id, sessionID, messageID string,
	toolName, callID string,
	timeCreated int64,
) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"type":   "tool",
		"tool":   toolName,
		"callID": callID,
	})
	require.NoError(t, err, "marshal tool part")
	oc.MustExec(t, "insert tool part",
		`INSERT INTO part
			(id, session_id, message_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, sessionID, messageID, string(data), timeCreated, timeCreated,
	)
}

func (oc *OpenCodeTestDB) DeleteMessages(
	t *testing.T, sessionID string,
) {
	t.Helper()
	oc.MustExec(t, "delete messages",
		"DELETE FROM message WHERE session_id = ?",
		sessionID,
	)
}

func (oc *OpenCodeTestDB) DeleteParts(
	t *testing.T, sessionID string,
) {
	t.Helper()
	oc.MustExec(t, "delete parts",
		"DELETE FROM part WHERE session_id = ?",
		sessionID,
	)
}

// ReplaceTextContent deletes all messages and parts for a
// session, then re-inserts them with new content but the same
// ordinal structure (user msg + assistant msg).
func (oc *OpenCodeTestDB) ReplaceTextContent(
	t *testing.T,
	sessionID string,
	userContent, assistantContent string,
	timeCreated int64,
) {
	t.Helper()
	oc.DeleteMessages(t, sessionID)
	oc.DeleteParts(t, sessionID)

	umID := sessionID + "-msg-user-v2"
	amID := sessionID + "-msg-asst-v2"
	oc.AddMessage(t, umID, sessionID, "user", timeCreated)
	oc.AddMessage(
		t, amID, sessionID, "assistant", timeCreated+1,
	)
	oc.AddTextPart(
		t, umID+"-p", sessionID, umID,
		userContent, timeCreated,
	)
	oc.AddTextPart(
		t, amID+"-p", sessionID, amID,
		assistantContent, timeCreated+1,
	)
}

type OpenCodeStorageFixture struct {
	Root          string
	SessionSubdir string
}

func CreateOpenCodeStorageFixture(
	t *testing.T, root string,
) *OpenCodeStorageFixture {
	t.Helper()
	return &OpenCodeStorageFixture{Root: root, SessionSubdir: "session"}
}

func (oc *OpenCodeStorageFixture) WriteJSON(
	t *testing.T, path string, data any,
) string {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "mkdir %s", filepath.Dir(path))
	raw, err := json.Marshal(data)
	require.NoError(t, err, "marshal %s", path)
	require.NoError(t, os.WriteFile(path, raw, 0o644), "write %s", path)
	return path
}

func (oc *OpenCodeStorageFixture) AddSession(
	t *testing.T,
	projectID, sessionID, directory, title string,
	timeCreated, timeUpdated int64,
) string {
	t.Helper()
	return oc.WriteJSON(t, filepath.Join(
		oc.Root, "storage", oc.SessionSubdir, projectID,
		sessionID+".json",
	), map[string]any{
		"id":        sessionID,
		"projectID": projectID,
		"directory": directory,
		"title":     title,
		"time": map[string]any{
			"created": timeCreated,
			"updated": timeUpdated,
		},
	})
}

func (oc *OpenCodeStorageFixture) AddMessage(
	t *testing.T,
	sessionID, messageID, role string,
	timeCreated int64,
	extra map[string]any,
) string {
	t.Helper()
	data := map[string]any{
		"id":        messageID,
		"sessionID": sessionID,
		"role":      role,
		"time": map[string]any{
			"created": timeCreated,
		},
	}
	maps.Copy(data, extra)
	return oc.WriteJSON(t, filepath.Join(
		oc.Root, "storage", "message", sessionID,
		messageID+".json",
	), data)
}

func (oc *OpenCodeStorageFixture) AddTextPart(
	t *testing.T,
	sessionID, messageID, partID, text string,
	timeCreated int64,
) string {
	t.Helper()
	return oc.WriteJSON(t, filepath.Join(
		oc.Root, "storage", "part", messageID,
		partID+".json",
	), map[string]any{
		"id":        partID,
		"sessionID": sessionID,
		"messageID": messageID,
		"type":      "text",
		"text":      text,
		"time": map[string]any{
			"created": timeCreated,
		},
	})
}

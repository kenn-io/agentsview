package sync_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	stdsync "sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/sync"
)

// Timestamp constants for test data.
const (
	tsZero    = "2024-01-01T00:00:00Z"
	tsZeroS1  = "2024-01-01T00:00:01Z"
	tsZeroS5  = "2024-01-01T00:00:05Z"
	tsEarly   = "2024-01-01T10:00:00Z"
	tsEarlyS1 = "2024-01-01T10:00:01Z"
	tsEarlyS5 = "2024-01-01T10:00:05Z"
)

type emptyDBFixture struct {
	engine                  *sync.Engine
	database                *db.DB
	path, first, last, live string
	messages                int
	removeFirst, removeLast func()
	recreate                func()
}

func testEmptyDBPreservesSessions(t *testing.T, setup func(*testing.T) emptyDBFixture) {
	t.Helper()
	for _, reset := range []string{"cleared", "recreated"} {
		for _, method := range []string{"SyncAll", "SyncPaths", "ResyncAll"} {
			t.Run(reset+"/"+method, func(t *testing.T) {
				t.Parallel()
				f := setup(t)
				t.Cleanup(f.engine.Close)
				require.Equal(t, 3, f.engine.SyncAll(t.Context(), nil).Synced)
				f.removeFirst()
				require.False(t, f.engine.SyncAll(t.Context(), nil).Aborted)
				assertSessionMessageCount(t, f.database, f.first, f.messages)
				if reset == "recreated" {
					require.NoError(t, os.Remove(f.path))
					f.recreate()
				} else {
					f.removeLast()
				}
				switch method {
				case "SyncAll":
					require.False(t, f.engine.SyncAll(t.Context(), nil).Aborted)
				case "SyncPaths":
					f.engine.SyncPaths([]string{f.path})
				case "ResyncAll":
					require.False(t, f.engine.ResyncAll(t.Context(), nil).Aborted)
				}
				for _, id := range []string{f.first, f.last} {
					assertSessionMessageCount(t, f.database, id, f.messages)
					if method != "ResyncAll" {
						sess, err := f.database.GetSessionFull(t.Context(), id)
						require.NoError(t, err)
						assertSourceMissingState(t, sess)
					}
				}
				page, err := f.database.Search(t.Context(), db.SearchFilter{Query: "hello"})
				require.NoError(t, err)
				require.Len(t, page.Results, 3)
				assert.ElementsMatch(t, []string{f.first, f.last, f.live}, []string{page.Results[0].SessionID, page.Results[1].SessionID, page.Results[2].SessionID})
			})
		}
	}
}

// --- Assertion Helpers ---

func assertSessionState(t *testing.T, database *db.DB, sessionID string, check func(*db.Session)) {
	t.Helper()
	sess, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err, "GetSession(%q)", sessionID)
	require.NotNil(t, sess, "Session %q not found", sessionID)
	if check != nil {
		check(sess)
	}
}

func assertSessionMessageCount(t *testing.T, database *db.DB, sessionID string, want int) {
	t.Helper()
	assertSessionState(t, database, sessionID, func(sess *db.Session) {
		assert.Equal(t, want, sess.MessageCount, "session %q message_count", sessionID)
	})
}

func assertSessionProject(t *testing.T, database *db.DB, sessionID string, want string) {
	t.Helper()
	assertSessionState(t, database, sessionID, func(sess *db.Session) {
		assert.Equal(t, want, sess.Project, "session %q project", sessionID)
	})
}

func assertSessionProjectAndCwd(
	t *testing.T, database *db.DB, sessionID, wantProject, wantCwd string,
) {
	t.Helper()
	assertSessionState(t, database, sessionID, func(sess *db.Session) {
		assert.Equal(t, wantProject, sess.Project, "session %q project", sessionID)
		assert.Equal(t, wantCwd, sess.Cwd, "session %q cwd", sessionID)
	})
}

func runSyncAndAssert(t *testing.T, engine *sync.Engine, want sync.SyncStats) sync.SyncStats {
	t.Helper()
	stats := engine.SyncAll(t.Context(), nil)
	diff := cmp.Diff(want, stats,
		cmpopts.IgnoreUnexported(sync.SyncStats{}),
		cmpopts.IgnoreFields(sync.SyncStats{}, "FileFailure"),
	)
	require.Empty(t, diff, "SyncAll() mismatch (-want +got):\n%s", diff)
	return stats
}

// assertResyncRoundTrip clears file_mtime to force a resync,
// runs SyncSingleSession, and verifies the session is stored
// and a subsequent SyncAll skips.
func (e *testEnv) assertResyncRoundTrip(
	t *testing.T, sessionID string,
) {
	t.Helper()

	// Clear mtime to force resync on next check.
	err := e.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = NULL"+
				" WHERE id = ?",
			sessionID,
		)
		return err
	})
	require.NoError(t, err, "clear mtime for %s", sessionID)

	require.NoError(t, e.engine.SyncSingleSession(sessionID))

	_, mtime, ok := e.db.GetSessionFileInfo(t.Context(), sessionID)
	require.True(t, ok, "session file info not found")
	assert.NotZero(t, mtime, "SyncSingleSession did not store mtime")

	runSyncAndAssert(t, e.engine, sync.SyncStats{TotalSessions: 0 + 1, Synced: 0, Skipped: 1})
}

func fetchMessages(t *testing.T, database *db.DB, sessionID string) []db.Message {
	t.Helper()
	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err, "GetAllMessages(%q)", sessionID)
	return msgs
}

// assertMessageRoles verifies that a session's messages have
// the expected roles in order.
func assertMessageRoles(
	t *testing.T, database *db.DB,
	sessionID string, wantRoles ...string,
) {
	t.Helper()
	msgs := fetchMessages(t, database, sessionID)
	require.Len(t, msgs, len(wantRoles))
	for i, want := range wantRoles {
		assert.Equal(t, want, msgs[i].Role, "msgs[%d].Role", i)
	}
}

// assertMessageContent verifies that a session's messages
// have the expected content strings in ordinal order.
func assertMessageContent(
	t *testing.T, database *db.DB,
	sessionID string, wantContent ...string,
) {
	t.Helper()
	msgs := fetchMessages(t, database, sessionID)
	require.Len(t, msgs, len(wantContent))
	for i, want := range wantContent {
		assert.Equal(t, want, msgs[i].Content, "msgs[%d].Content", i)
	}
}

// assertToolCallCount verifies that the total number of
// tool_calls rows for a session matches the expected count.
func assertToolCallCount(
	t *testing.T, database *db.DB,
	sessionID string, want int,
) {
	t.Helper()
	var got int
	err := database.Reader().QueryRow(t.Context(),
		"SELECT COUNT(*) FROM tool_calls"+
			" WHERE session_id = ?",
		sessionID,
	).Scan(&got)
	require.NoError(t, err, "count tool_calls for %q", sessionID)
	assert.Equal(t, want, got, "tool_calls count for %q", sessionID)
}

// updateSessionProject fetches the session, updates its
// Project field, and upserts it back. Reduces boilerplate
// for tests that need to override a single field.
func (e *testEnv) updateSessionProject(
	t *testing.T, sessionID, project string,
) {
	t.Helper()

	sess, err := e.db.GetSessionFull(
		t.Context(), sessionID,
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "session %q not found", sessionID)
	sess.Project = project
	require.NoError(t, e.db.UpsertSession(t.Context(), *sess), "UpsertSession")
}

// openCodeTestDB manages an OpenCode SQLite database for tests.
type openCodeTestExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type openCodeTestDB struct {
	path string
	db   *sql.DB
	exec openCodeTestExecer
}

type kiroSQLiteTestDB struct {
	path string
	db   *sql.DB
}

var (
	openCodeLikeSchemaOnce  stdsync.Once
	openCodeLikeSchemaBytes []byte
	errOpenCodeLikeSchema   error

	kiroSQLiteSchemaOnce  stdsync.Once
	kiroSQLiteSchemaBytes []byte
	errKiroSQLiteSchema   error

	antigravityCLISchemaOnce  stdsync.Once
	antigravityCLISchemaBytes []byte
	errAntigravityCLISchema   error

	piebaldSchemaOnce  stdsync.Once
	piebaldSchemaBytes []byte
	errPiebaldSchema   error

	shelleySchemaOnce  stdsync.Once
	shelleySchemaBytes []byte
	errShelleySchema   error

	zedSchemaOnce  stdsync.Once
	zedSchemaBytes []byte
	errZedSchema   error

	kiroSQLiteFixtureCache stdsync.Map
)

// openCodeLikeSchema mirrors the production OpenCode container schema,
// including the project/message/part time_updated columns. Those columns are
// the per-session change signal (openCodeCompositeMtimeExpr); a fixture that
// omitted them could not model shared-container freshness at all, which is how
// the whole-container re-parse regression went unnoticed.
const openCodeLikeSchema = `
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

const kiroSQLiteSchema = `
	CREATE TABLE conversations_v2 (
		key TEXT NOT NULL,
		conversation_id TEXT NOT NULL,
		value TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (key, conversation_id)
	);
`

// createOpenCodeDB creates a minimal OpenCode SQLite database
// with the required schema (project, session, message, part
// tables). Returns a handle for inserting test data.
func createOpenCodeDB(t *testing.T, dir string) *openCodeTestDB {
	t.Helper()
	return createOpenCodeLikeDB(
		t, filepath.Join(dir, "opencode.db"), "opencode",
	)
}

func createKiloDB(t *testing.T, dir string) *openCodeTestDB {
	t.Helper()
	return createOpenCodeLikeDB(
		t, filepath.Join(dir, "kilo.db"), "kilo",
	)
}

func createOpenCodeLikeDB(
	t *testing.T, path, label string,
) *openCodeTestDB {
	t.Helper()
	copySQLiteSchemaTemplate(
		t, path, label, &openCodeLikeSchemaOnce,
		&openCodeLikeSchemaBytes, &errOpenCodeLikeSchema,
		openCodeLikeSchema,
	)
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening %s test db", label)
	t.Cleanup(func() { d.Close() })
	return &openCodeTestDB{path: path, db: d}
}

func createKiroSQLiteDB(t *testing.T, dir string) *kiroSQLiteTestDB {
	t.Helper()
	path := filepath.Join(dir, "data.sqlite3")
	copySQLiteSchemaTemplate(
		t, path, "kiro sqlite", &kiroSQLiteSchemaOnce,
		&kiroSQLiteSchemaBytes, &errKiroSQLiteSchema,
		kiroSQLiteSchema,
	)
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening kiro sqlite test db")
	fixture := &kiroSQLiteTestDB{path: path, db: d}
	t.Cleanup(func() {
		if fixture.db != nil {
			_ = fixture.db.Close()
		}
	})
	return fixture
}

func (k *kiroSQLiteTestDB) close(t *testing.T) {
	t.Helper()
	require.NoError(t, k.db.Close())
	k.db = nil
}

func copySQLiteSchemaTemplate(
	t *testing.T,
	path, label string,
	once *stdsync.Once,
	templateBytes *[]byte,
	templateErr *error,
	schema string,
) {
	t.Helper()
	bytes := sqliteSchemaTemplateBytes(
		t, label, once, templateBytes, templateErr, schema,
	)
	require.NoError(t, os.WriteFile(path, bytes, 0o644),
		"copy %s schema template", label)
}

func sqliteSchemaTemplateBytes(
	t *testing.T,
	label string,
	once *stdsync.Once,
	templateBytes *[]byte,
	templateErr *error,
	schema string,
) []byte {
	t.Helper()
	once.Do(func() {
		dir := t.TempDir()

		path := filepath.Join(dir, "template.db")
		d, err := sql.Open("sqlite3", path)
		if err != nil {
			*templateErr = fmt.Errorf("open %s schema template: %w", label, err)
			return
		}
		if _, err = d.ExecContext(t.Context(), schema); err != nil {
			_ = d.Close()
			*templateErr = fmt.Errorf("create %s schema template: %w", label, err)
			return
		}
		if err = d.Close(); err != nil {
			*templateErr = fmt.Errorf("close %s schema template: %w", label, err)
			return
		}
		*templateBytes, err = os.ReadFile(path)
		if err != nil {
			*templateErr = fmt.Errorf("read %s schema template: %w", label, err)
		}
	})
	require.NoError(t, *templateErr, "prepare %s schema template", label)
	require.NotEmpty(t, *templateBytes, "prepare %s schema template", label)
	return *templateBytes
}

func readKiroSQLiteFixture(t *testing.T, name string) string {
	t.Helper()
	if v, ok := kiroSQLiteFixtureCache.Load(name); ok {
		return v.(string)
	}
	path := filepath.Join(
		"..", "parser", "testdata", "kiro_sqlite", name,
	)
	data, err := os.ReadFile(path)
	require.NoError(t, err, "read kiro sqlite fixture %s", name)
	value := string(data)
	v, _ := kiroSQLiteFixtureCache.LoadOrStore(name, value)
	return v.(string)
}

func (ks *kiroSQLiteTestDB) addSession(
	t *testing.T, key, id, payload string,
	createdAt, updatedAt int64,
) {
	t.Helper()
	_, err := ks.db.ExecContext(t.Context(),
		`INSERT INTO conversations_v2
			(key, conversation_id, value, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)`,
		key, id, payload, createdAt, updatedAt,
	)
	require.NoError(t, err, "insert kiro sqlite session")
}

func (ks *kiroSQLiteTestDB) updateSession(
	t *testing.T, id, payload string, updatedAt int64,
) {
	t.Helper()
	_, err := ks.db.ExecContext(t.Context(),
		`UPDATE conversations_v2
		    SET value = ?, updated_at = ?
		  WHERE conversation_id = ?`,
		payload, updatedAt, id,
	)
	require.NoError(t, err, "update kiro sqlite session")
}

func writeLegacyKiroSession(
	t *testing.T, dir, id, prompt string,
) {
	t.Helper()
	jsonlPath := filepath.Join(dir, id+".jsonl")
	metaPath := filepath.Join(dir, id+".json")
	require.NoError(t, os.WriteFile(
		jsonlPath,
		[]byte(`{"kind":"Prompt","data":{"content":[{"kind":"text","data":"`+
			prompt+`"}]}}`+"\n"+
			`{"kind":"AssistantMessage","data":{"content":[{"kind":"text","data":"legacy assistant"}]}}`+
			"\n"),
		0o644,
	), "write legacy kiro jsonl")
	require.NoError(t, os.WriteFile(
		metaPath,
		[]byte(`{"session_id":"`+id+`","cwd":"/home/user/code/legacy-kiro","created_at":"2026-05-17T09:00:00Z","updated_at":"2026-05-17T09:01:00Z"}`),
		0o644,
	), "write legacy kiro metadata")
}

func (oc *openCodeTestDB) mustExec(t *testing.T, msg, query string, args ...any) {
	t.Helper()
	executor := oc.exec
	if executor == nil {
		executor = oc.db
	}
	_, err := executor.Exec(query, args...)
	require.NoError(t, err, msg)
}

func (oc *openCodeTestDB) inTransaction(
	t *testing.T,
	seed func(*openCodeTestDB),
) {
	t.Helper()
	tx, err := oc.db.BeginTx(t.Context(), nil)
	require.NoError(t, err, "begin OpenCode seed transaction")
	defer func() { _ = tx.Rollback() }()

	seed(&openCodeTestDB{path: oc.path, db: oc.db, exec: tx})
	require.NoError(t, tx.Commit(), "commit OpenCode seed transaction")
}

func (oc *openCodeTestDB) addProject(
	t *testing.T, id, worktree string,
) {
	t.Helper()
	oc.mustExec(t, "insert project",
		"INSERT INTO project (id, worktree, time_updated) VALUES (?, ?, ?)",
		id, worktree, 0,
	)
}

// updateProjectWorktree renames a project's worktree and bumps its
// time_updated, matching production OpenCode. The bump is what lets every
// session in that project re-resolve its cwd/project without the container
// stat acting as a blunt whole-archive invalidator.
func (oc *openCodeTestDB) updateProjectWorktree(
	t *testing.T, id, worktree string, timeUpdated int64,
) {
	t.Helper()
	oc.mustExec(t, "update project worktree",
		"UPDATE project SET worktree = ?, time_updated = ? WHERE id = ?",
		worktree, timeUpdated, id,
	)
}

func (oc *openCodeTestDB) addSession(
	t *testing.T,
	id, projectID string,
	timeCreated, timeUpdated int64,
) {
	t.Helper()
	oc.mustExec(t, "insert session",
		`INSERT INTO session
			(id, project_id, time_created, time_updated)
		 VALUES (?, ?, ?, ?)`,
		id, projectID, timeCreated, timeUpdated,
	)
}

func (oc *openCodeTestDB) updateSessionTime(
	t *testing.T, id string, timeUpdated int64,
) {
	t.Helper()
	oc.mustExec(t, "update session time",
		"UPDATE session SET time_updated = ? WHERE id = ?",
		timeUpdated, id,
	)
}

func (oc *openCodeTestDB) addMessage(
	t *testing.T,
	id, sessionID, role string,
	timeCreated int64,
) {
	t.Helper()
	data, err := json.Marshal(map[string]string{
		"role": role,
	})
	require.NoError(t, err, "marshal message")
	oc.mustExec(t, "insert message",
		`INSERT INTO message
			(id, session_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?)`,
		id, sessionID, string(data), timeCreated, timeCreated,
	)
}

func (oc *openCodeTestDB) updateMessageData(
	t *testing.T, id string, data map[string]any,
) {
	t.Helper()
	raw, err := json.Marshal(data)
	require.NoError(t, err, "marshal message update")
	// Production OpenCode bumps time_updated on an in-place row edit; the
	// per-session composite freshness signal depends on it.
	oc.mustExec(t, "update message data",
		`UPDATE message SET data = ?, time_updated = time_updated + 1
		 WHERE id = ?`,
		string(raw), id,
	)
}

func (oc *openCodeTestDB) addTextPart(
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
	oc.mustExec(t, "insert part",
		`INSERT INTO part
			(id, session_id, message_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, sessionID, messageID, string(data), timeCreated, timeCreated,
	)
}

func (oc *openCodeTestDB) addToolPart(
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
	oc.mustExec(t, "insert tool part",
		`INSERT INTO part
			(id, session_id, message_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, sessionID, messageID, string(data), timeCreated, timeCreated,
	)
}

func (oc *openCodeTestDB) deleteMessages(
	t *testing.T, sessionID string,
) {
	t.Helper()
	oc.mustExec(t, "delete messages",
		"DELETE FROM message WHERE session_id = ?",
		sessionID,
	)
}

func (oc *openCodeTestDB) deleteParts(
	t *testing.T, sessionID string,
) {
	t.Helper()
	oc.mustExec(t, "delete parts",
		"DELETE FROM part WHERE session_id = ?",
		sessionID,
	)
}

// replaceTextContent deletes all messages and parts for a
// session, then re-inserts them with new content but the same
// ordinal structure (user msg + assistant msg).
func (oc *openCodeTestDB) replaceTextContent(
	t *testing.T,
	sessionID string,
	userContent, assistantContent string,
	timeCreated int64,
) {
	t.Helper()
	oc.deleteMessages(t, sessionID)
	oc.deleteParts(t, sessionID)

	umID := sessionID + "-msg-user-v2"
	amID := sessionID + "-msg-asst-v2"
	oc.addMessage(t, umID, sessionID, "user", timeCreated)
	oc.addMessage(
		t, amID, sessionID, "assistant", timeCreated+1,
	)
	oc.addTextPart(
		t, umID+"-p", sessionID, umID,
		userContent, timeCreated,
	)
	oc.addTextPart(
		t, amID+"-p", sessionID, amID,
		assistantContent, timeCreated+1,
	)
}

type openCodeStorageFixture struct {
	root          string
	sessionSubdir string
}

func createOpenCodeStorageFixture(
	t *testing.T, root string,
) *openCodeStorageFixture {
	t.Helper()
	return &openCodeStorageFixture{root: root, sessionSubdir: "session"}
}

// createMiMoCodeStorageFixture builds a fixture for MiMoCode, which
// stores session JSON under storage/session_diff instead of
// storage/session while sharing the message/part layout.
func createMiMoCodeStorageFixture(
	t *testing.T, root string,
) *openCodeStorageFixture {
	t.Helper()
	return &openCodeStorageFixture{root: root, sessionSubdir: "session_diff"}
}

func (oc *openCodeStorageFixture) writeJSON(
	t *testing.T, path string, data any,
) string {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755), "mkdir %s", filepath.Dir(path))
	raw, err := json.Marshal(data)
	require.NoError(t, err, "marshal %s", path)
	require.NoError(t, os.WriteFile(path, raw, 0o644), "write %s", path)
	return path
}

func (oc *openCodeStorageFixture) addSession(
	t *testing.T,
	projectID, sessionID, directory, title string,
	timeCreated, timeUpdated int64,
) string {
	t.Helper()
	return oc.writeJSON(t, filepath.Join(
		oc.root, "storage", oc.sessionSubdir, projectID,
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

func (oc *openCodeStorageFixture) addMessage(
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
	return oc.writeJSON(t, filepath.Join(
		oc.root, "storage", "message", sessionID,
		messageID+".json",
	), data)
}

func (oc *openCodeStorageFixture) addTextPart(
	t *testing.T,
	sessionID, messageID, partID, text string,
	timeCreated int64,
) string {
	t.Helper()
	return oc.writeJSON(t, filepath.Join(
		oc.root, "storage", "part", messageID,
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

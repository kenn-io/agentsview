package sync_test

import (
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

type piebaldTestDB struct {
	path string
	db   *sql.DB
}

const piebaldTestSchema = `
	CREATE TABLE projects (
		id INTEGER PRIMARY KEY,
		directory TEXT NOT NULL,
		name TEXT NOT NULL
	);
	CREATE TABLE chats (
		id INTEGER PRIMARY KEY,
		title TEXT NOT NULL,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		is_deleted BOOLEAN NOT NULL DEFAULT 0,
		message_count INTEGER NOT NULL DEFAULT 0,
		current_directory TEXT,
		worktree_path TEXT,
		branch_name TEXT,
		project_id INTEGER
	);
	CREATE TABLE messages (
		id INTEGER PRIMARY KEY,
		parent_chat_id INTEGER NOT NULL,
		parent_message_id INTEGER,
		role TEXT NOT NULL,
		model TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		input_tokens BIGINT,
		output_tokens BIGINT,
		reasoning_tokens BIGINT,
		cache_read_tokens BIGINT,
		cache_write_tokens BIGINT,
		status TEXT NOT NULL,
		finish_reason TEXT,
		error TEXT,
		enabled INTEGER NOT NULL DEFAULT 1
	);
	CREATE TABLE message_parts (
		id INTEGER PRIMARY KEY,
		parent_chat_message_id INTEGER NOT NULL,
		part_index INTEGER NOT NULL,
		part_type TEXT NOT NULL
	);
	CREATE TABLE message_part_text (
		message_part_id INTEGER PRIMARY KEY,
		is_thinking BOOLEAN NOT NULL DEFAULT FALSE
	);
	CREATE TABLE message_content_nodes (
		id INTEGER PRIMARY KEY,
		parent_text_part_id INTEGER NOT NULL,
		node_index INTEGER NOT NULL,
		node_type TEXT NOT NULL
	);
	CREATE TABLE message_node_text (
		node_id INTEGER PRIMARY KEY,
		content TEXT NOT NULL
	);
	CREATE TABLE message_part_tool_call (
		message_part_id INTEGER PRIMARY KEY,
		provider_tool_use_id TEXT NOT NULL,
		tool_name TEXT NOT NULL,
		tool_input TEXT NOT NULL,
		tool_result TEXT,
		tool_error TEXT,
		tool_state TEXT NOT NULL DEFAULT 'pending',
		sub_agent_chat_id INTEGER
	);
`

func createPiebaldDB(t *testing.T, dir string) *piebaldTestDB {
	t.Helper()
	path := filepath.Join(dir, "app.db")
	copySQLiteSchemaTemplate(
		t, path, "piebald", &piebaldSchemaOnce,
		&piebaldSchemaBytes, &errPiebaldSchema,
		piebaldTestSchema,
	)
	d, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "opening piebald test db")
	t.Cleanup(func() { d.Close() })
	return &piebaldTestDB{path: path, db: d}
}

func createLegacyPiebaldDB(t *testing.T, dir string) *piebaldTestDB {
	t.Helper()
	database := createPiebaldDB(t, dir)
	database.mustExec(t, "remove legacy optional column",
		`ALTER TABLE chats DROP COLUMN current_directory`,
	)
	return database
}

func (p *piebaldTestDB) mustExec(t *testing.T, msg, query string, args ...any) {
	t.Helper()
	_, err := p.db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err, msg)
}

func (p *piebaldTestDB) addChat(t *testing.T, id int64, title, prompt, answer, updatedAt string) {
	t.Helper()
	p.mustExec(t, "insert project",
		`INSERT OR IGNORE INTO projects (id, directory, name) VALUES (1, '/repo/app', 'app')`,
	)
	p.mustExec(t, "insert chat",
		`INSERT INTO chats
			(id, title, created_at, updated_at, is_deleted, message_count, current_directory, branch_name, project_id)
		 VALUES (?, ?, '2026-05-01T10:00:00Z', ?, 0, 2, '/repo/app', 'main', 1)`,
		id, title, updatedAt,
	)
	userID := id*100 + 1
	assistantID := id*100 + 2
	p.mustExec(t, "insert user message",
		`INSERT INTO messages (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (?, ?, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`,
		userID, id,
	)
	p.addTextPart(t, userID*10, userID, 0, prompt, false)
	p.mustExec(t, "insert assistant message",
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at,
			 input_tokens, output_tokens, cache_read_tokens, status, finish_reason)
		 VALUES (?, ?, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z',
			 10, 20, 5, 'completed', 'end_turn')`,
		assistantID, id,
	)
	p.addTextPart(t, assistantID*10, assistantID, 0, answer, false)
	p.addToolPart(t, assistantID*10+1, assistantID, 1)
}

func (p *piebaldTestDB) addLegacyChat(
	t *testing.T, id int64, title, prompt, answer, updatedAt string,
) {
	t.Helper()
	p.mustExec(t, "insert project",
		`INSERT OR IGNORE INTO projects (id, directory, name) VALUES (1, '/repo/project', 'project')`,
	)
	p.mustExec(t, "insert legacy chat",
		`INSERT INTO chats
			(id, title, created_at, updated_at, is_deleted, message_count, worktree_path, branch_name, project_id)
		 VALUES (?, ?, '2026-05-01T10:00:00Z', ?, 0, 2, '/repo/worktree', 'feature', 1)`,
		id, title, updatedAt,
	)
	userID := id*100 + 1
	assistantID := id*100 + 2
	p.mustExec(t, "insert legacy user message",
		`INSERT INTO messages (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (?, ?, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`,
		userID, id,
	)
	p.addTextPart(t, userID*10, userID, 0, prompt, false)
	p.mustExec(t, "insert legacy assistant message",
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at,
			 input_tokens, output_tokens, status)
		 VALUES (?, ?, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z',
			 10, 20, 'completed')`,
		assistantID, id,
	)
	p.addTextPart(t, assistantID*10, assistantID, 0, answer, false)
}

func (p *piebaldTestDB) addTextPart(t *testing.T, partID, msgID int64, idx int, text string, thinking bool) {
	t.Helper()
	p.mustExec(t, "insert text part",
		`INSERT INTO message_parts (id, parent_chat_message_id, part_index, part_type)
		 VALUES (?, ?, ?, 'text')`, partID, msgID, idx)
	p.mustExec(t, "insert text part metadata",
		`INSERT INTO message_part_text (message_part_id, is_thinking) VALUES (?, ?)`, partID, thinking)
	p.mustExec(t, "insert text node",
		`INSERT INTO message_content_nodes (id, parent_text_part_id, node_index, node_type)
		 VALUES (?, ?, 0, 'text')`, partID+100000, partID)
	p.mustExec(t, "insert text node content",
		`INSERT INTO message_node_text (node_id, content) VALUES (?, ?)`, partID+100000, text)
}

func (p *piebaldTestDB) addToolPart(t *testing.T, partID, msgID int64, idx int) {
	t.Helper()
	p.mustExec(t, "insert tool part",
		`INSERT INTO message_parts (id, parent_chat_message_id, part_index, part_type)
		 VALUES (?, ?, ?, 'tool_call')`, partID, msgID, idx)
	p.mustExec(t, "insert tool call",
		`INSERT INTO message_part_tool_call
			(message_part_id, provider_tool_use_id, tool_name, tool_input, tool_result, tool_state)
		 VALUES (?, 'toolu_1', 'ReadFile', '{"path":"README.md"}', 'file contents', 'completed')`,
		partID,
	)
}

func (p *piebaldTestDB) addChatWithFork(t *testing.T, chatID int64) {
	t.Helper()
	p.mustExec(t, "insert project",
		`INSERT OR IGNORE INTO projects (id, directory, name) VALUES (1, '/repo/app', 'app')`)
	p.mustExec(t, "insert chat",
		`INSERT INTO chats
			(id, title, created_at, updated_at, is_deleted, message_count, current_directory, branch_name, project_id)
		 VALUES (?, 'Forked chat', '2026-05-01T10:00:00Z', '2026-05-01T10:05:00Z', 0, 6, '/repo/app', 'main', 1)`,
		chatID)
	p.mustExec(t, "insert messages",
		`INSERT INTO messages (id, parent_chat_id, parent_message_id, role, model, created_at, updated_at, status, enabled)
		 VALUES (100, ?, NULL, 'user',      '',             '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed', 1),
		        (101, ?, 100,  'assistant', 'claude-test',  '2026-05-01T10:00:02Z', '2026-05-01T10:00:02Z', 'completed', 1),
		        (102, ?, 101,  'user',      '',             '2026-05-01T10:00:03Z', '2026-05-01T10:00:03Z', 'completed', 1),
		        (103, ?, 102,  'assistant', 'claude-test',  '2026-05-01T10:00:04Z', '2026-05-01T10:00:04Z', 'completed', 1),
		        (200, ?, 101,  'user',      '',             '2026-05-01T10:01:00Z', '2026-05-01T10:01:00Z', 'completed', 0),
		        (201, ?, 200,  'assistant', 'claude-test',  '2026-05-01T10:01:01Z', '2026-05-01T10:01:01Z', 'completed', 1)`,
		chatID, chatID, chatID, chatID, chatID, chatID)
	p.addTextPart(t, 1100, 100, 0, "Main start", false)
	p.addTextPart(t, 1101, 101, 0, "Main answer", false)
	p.addTextPart(t, 1102, 102, 0, "Main followup", false)
	p.addTextPart(t, 1103, 103, 0, "Main final", false)
	p.addTextPart(t, 1200, 200, 0, "Fork question", false)
	p.addTextPart(t, 1201, 201, 0, "Fork answer", false)
}

func TestPiebaldDisconnectedCycleUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	source := createPiebaldDB(t, root)
	source.addLegacyChat(t, 42, "Cycle", "Prompt", "Answer", "2026-05-01T10:05:00Z")
	source.mustExec(t, "add disconnected cycle", `
		UPDATE chats SET message_count = 4;
		UPDATE messages SET parent_message_id = 4201 WHERE id = 4202;
		INSERT INTO messages (id, parent_chat_id, parent_message_id, role, created_at, updated_at, status)
		VALUES (4203, 42, 4204, 'user', '2026-05-01T10:00:04Z', '2026-05-01T10:00:04Z', 'completed'),
		       (4204, 42, 4203, 'assistant', '2026-05-01T10:00:05Z', '2026-05-01T10:00:05Z', 'completed')`)
	source.addTextPart(t, 42030, 4203, 0, "Follow-up", false)
	source.addTextPart(t, 42040, 4204, 0, "Reply", false)

	path := filepath.Join(t.TempDir(), "archive.db")
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPiebald: {root}}, Machine: "local"}
	archive, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	engine := sync.NewEngine(ctx, archive, cfg)
	stats := engine.SyncAll(ctx, nil)
	engine.Close()
	require.Equal(t, 1, stats.Synced)
	// Recreate the truncated archive while keeping the source fingerprint.
	require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE ordinal >= 2;
			UPDATE sessions SET message_count = 2, user_message_count = 1, data_version = 284;
			PRAGMA user_version = 284`)
		return err
	}))
	const id = "piebald:42"
	assertMessageContent(t, archive, id, "Prompt", "Answer")
	require.NoError(t, archive.Close())

	reopened, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	upgraded := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Zero(t, upgraded.SyncAll(ctx, nil).Failed)
	assertMessageContent(t, reopened, id, "Prompt", "Answer", "Follow-up", "Reply")
	assert.Equal(t, source.path+"#42", upgraded.FindSourceFile(ctx, id))
	assert.ElementsMatch(t, []parser.AgentType{parser.AgentPiebald, parser.AgentClaude, parser.AgentCowork, parser.AgentQoder, parser.AgentIcodemate}, db.ScopedDataVersionProviders(284, 285))
}

func TestSyncPiebaldSingleBulkAndIncremental(t *testing.T) {
	env := setupSingleAgentTestEnv(t, parser.AgentPiebald)
	piebald := createPiebaldDB(t, env.piebaldDir)
	piebald.addChatWithFork(t, 42)
	piebald.addChat(t, 7, "Single Piebald", "One chat.", "One answer.", "2026-05-01T10:05:00Z")
	piebald.addChat(t, 100, "Piebald Bulk Sync", "Please add Piebald support.", "Added Piebald support.", "2026-05-01T10:06:00Z")
	piebald.addChat(t, 301, "Chat A", "Prompt A.", "Answer A.", "2026-05-01T10:01:00Z")
	piebald.addChat(t, 302, "Chat B", "Prompt B.", "Answer B.", "2026-05-01T10:02:00Z")

	t.Run("fork", func(t *testing.T) {
		require.NoError(t, env.engine.SyncSingleSession("piebald:42-200"), "SyncSingleSession(fork)")
		assertSessionMessageCount(t, env.db, "piebald:42-200", 2)
		assertSessionMessageCount(t, env.db, "piebald:42", 4)

		src := env.engine.FindSourceFile(t.Context(), "piebald:42-200")
		// Piebald is a provider-authoritative DB-backed provider. A fork session
		// resolves to its base chat virtual <db>#<chatID> path, matching the
		// stored session file_path the provider re-parses.
		wantSrc := filepath.Join(env.piebaldDir, "app.db") + "#42"
		assert.Equal(t, wantSrc, src)

		mtime := env.engine.SourceMtime(t.Context(), "piebald:42-200")
		assert.NotZero(t, mtime, "SourceMtime(fork) returned zero")
	})

	t.Run("unknown fork", func(t *testing.T) {
		err := env.engine.SyncSingleSession("piebald:42-999")
		require.Error(t, err, "SyncSingleSession(piebald:42-999) returned nil; want not-found error")
		src := env.engine.FindSourceFile(t.Context(), "piebald:42-999")
		assert.Empty(t, src, "FindSourceFile(piebald:42-999)")
		mtime := env.engine.SourceMtime(t.Context(), "piebald:42-999")
		assert.Zero(t, mtime, "SourceMtime(piebald:42-999)")
	})

	t.Run("chat", func(t *testing.T) {
		require.NoError(t, env.engine.SyncSingleSession("piebald:7"), "SyncSingleSession")
		assertSessionProject(t, env.db, "piebald:7", "app")
		assertSessionMessageCount(t, env.db, "piebald:7", 2)

		src := env.engine.FindSourceFile(t.Context(), "piebald:7")
		// Piebald resolves the per-session virtual <db>#<chatID> path the provider
		// parses, matching the stored session file_path.
		wantSrc := filepath.Join(env.piebaldDir, "app.db") + "#7"
		assert.Equal(t, wantSrc, src)

		mtime := env.engine.SourceMtime(t.Context(), "piebald:7")
		require.NotZero(t, mtime, "SourceMtime returned zero")

		_, storedMtime, ok := env.db.GetSessionFileInfo(t.Context(), "piebald:7")
		require.True(t, ok, "session file info not found")
		assert.Equal(t, mtime, storedMtime)
	})

	runSyncAndAssert(t, env.engine, sync.SyncStats{TotalSessions: 3, Synced: 3, Skipped: 0})
	assertSessionProject(t, env.db, "piebald:100", "app")
	assertSessionMessageCount(t, env.db, "piebald:100", 2)
	assertMessageRoles(t, env.db, "piebald:100", "user", "assistant")
	assertToolCallCount(t, env.db, "piebald:100", 1)
	assertMessageContent(t, env.db, "piebald:100", "Please add Piebald support.", "Added Piebald support.")

	_, storedMtimeA, okA := env.db.GetSessionFileInfo(t.Context(), "piebald:301")
	require.True(t, okA, "session A file info not found after initial sync")

	runSyncAndAssert(t, env.engine, sync.SyncStats{TotalSessions: 0, Synced: 0, Skipped: 0})

	piebald.mustExec(t, "update B updated_at",
		`UPDATE chats SET updated_at = '2026-05-01T10:03:00Z' WHERE id = 302`,
	)

	runSyncAndAssert(t, env.engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})
	_, storedMtimeA2, okA2 := env.db.GetSessionFileInfo(t.Context(), "piebald:301")
	require.True(t, okA2, "session A file info not found after partial sync")
	assert.Equal(t, storedMtimeA, storedMtimeA2, "A's stored mtime changed")
}

func TestSyncPiebaldLegacySchema(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentPiebald)
	piebald := createLegacyPiebaldDB(t, env.piebaldDir)
	piebald.addLegacyChat(
		t, 42, "Legacy Piebald", "Read this old chat.",
		"It imported.", "2026-05-01T10:05:00Z",
	)

	runSyncAndAssert(t, env.engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertSessionProjectAndCwd(
		t, env.db, "piebald:42", "project", "/repo/worktree",
	)
	assertSessionMessageCount(t, env.db, "piebald:42", 2)
	assertMessageContent(
		t, env.db, "piebald:42", "Read this old chat.", "It imported.",
	)
}

func TestSyncPiebaldFullSyncSuppressesStableParseFailure(t *testing.T) {
	env := setupSingleAgentTestEnv(t, parser.AgentPiebald)
	piebald := createPiebaldDB(t, env.piebaldDir)
	piebald.addChat(
		t, 42, "Broken Piebald", "A prompt.", "An answer.",
		"2026-05-01T10:05:00Z",
	)
	runSyncAndAssert(t, env.engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	beforeMessages, err := env.db.GetAllMessages(t.Context(), "piebald:42")
	require.NoError(t, err)
	require.Len(t, beforeMessages, 2)
	beforeBaseline, err := env.db.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(parser.AgentPiebald),
		[]db.StoredSourcePathHintScope{
			{Path: env.piebaldDir, IncludeVirtualMembers: true},
		}, db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, beforeBaseline, 1)
	_, storedMtime, ok := env.db.GetSessionFileInfo(t.Context(), "piebald:42")
	require.True(t, ok, "session file info not found")
	require.NoError(t, env.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = file_mtime + 1 WHERE id = ?",
			"piebald:42",
		)
		return err
	}))
	piebald.mustExec(t, "drop messages table", `DROP TABLE messages`)

	// The engine logs parse failures from background goroutines (signal
	// recompute retries), so the capture buffer must be safe for
	// concurrent writes and resets.
	var logs lockedLogBuffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	first := env.engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Failed)
	require.Contains(t, logs.String(), "sync piebald parse")

	logs.Reset()
	second := env.engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	require.True(t, second.ProcessingComplete())
	assert.NotContains(t, logs.String(), "sync piebald parse")
	afterMessages, err := env.db.GetAllMessages(t.Context(), "piebald:42")
	require.NoError(t, err)
	assert.Equal(t, beforeMessages, afterMessages)
	afterBaseline, err := env.db.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(parser.AgentPiebald),
		[]db.StoredSourcePathHintScope{
			{Path: env.piebaldDir, IncludeVirtualMembers: true},
		}, db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	assert.Equal(t, beforeBaseline, afterBaseline)

	piebald.mustExec(t, "restore messages table", `
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY,
			parent_chat_id INTEGER NOT NULL,
			parent_message_id INTEGER,
			role TEXT NOT NULL,
			model TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			input_tokens BIGINT,
			output_tokens BIGINT,
			reasoning_tokens BIGINT,
			cache_read_tokens BIGINT,
			cache_write_tokens BIGINT,
			status TEXT NOT NULL,
			finish_reason TEXT,
			error TEXT,
			enabled INTEGER NOT NULL DEFAULT 1
		)`,
	)
	piebald.mustExec(t, "restore messages",
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES
			(4201, 42, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed'),
			(4202, 42, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z', 'completed')`,
	)
	require.NoError(t, env.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = ? WHERE id = ?",
			storedMtime, "piebald:42",
		)
		return err
	}))

	logs.Reset()
	recovered := env.engine.SyncAll(t.Context(), nil)
	require.Zero(t, recovered.Failed)
	require.Equal(t, 1, recovered.Synced)
	assert.Contains(t, logs.String(), "piebald write")
	assertSessionMessageCount(t, env.db, "piebald:42", 2)
}

func TestPiebaldFailureRepairAfterRestart(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"full-sync", "changed-path"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			env := setupSingleAgentTestEnv(t, parser.AgentPiebald)
			piebald := createPiebaldDB(t, env.piebaldDir)
			piebald.addChat(t, 42, "Repair", "A prompt.", "An answer.", "2026-05-01T10:05:00Z")
			require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
			_, mtime, ok := env.db.GetSessionFileInfo(t.Context(), "piebald:42")
			require.True(t, ok)
			require.NoError(t, env.db.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET file_mtime = file_mtime + 1 WHERE id = 'piebald:42'")
				return err
			}))
			piebald.mustExec(t, "break schema", `ALTER TABLE messages RENAME TO unavailable_messages`)
			require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Failed)
			failures, err := env.db.LoadSourceFailures(t.Context())
			require.NoError(t, err)
			require.Len(t, failures, 1)

			restarted := sync.NewEngine(t.Context(), env.db, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentPiebald: {env.piebaldDir}},
				Machine:   "local",
			})
			t.Cleanup(restarted.Close)
			piebald.mustExec(t, "repair schema", `ALTER TABLE unavailable_messages RENAME TO messages`)
			piebald.mustExec(t, "repair content", `UPDATE message_node_text SET content = 'Recovered answer.' WHERE content = 'An answer.'`)
			require.NoError(t, env.db.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET file_mtime = ? WHERE id = 'piebald:42'", mtime)
				return err
			}))
			if mode == "full-sync" {
				stats := restarted.SyncAll(t.Context(), nil)
				require.True(t, stats.ProcessingComplete())
				require.Equal(t, 1, stats.Synced)
			} else {
				require.NoError(t, restarted.SyncPathsContext(t.Context(), []string{piebald.path}))
			}
			assertMessageContent(t, env.db, "piebald:42", "A prompt.", "Recovered answer.")
		})
	}
}

func TestResyncBuildPiebaldFailureBypassesMemo(t *testing.T) {
	env := setupSingleAgentTestEnv(t, parser.AgentPiebald)
	piebald := createPiebaldDB(t, env.piebaldDir)
	piebald.addChat(
		t, 42, "Broken Piebald", "A prompt.", "An answer.",
		"2026-05-01T10:05:00Z",
	)
	piebald.mustExec(t, "drop messages table", `DROP TABLE messages`)

	// Background goroutines (signal recompute retries) log while this
	// test resets and reads the capture buffer.
	var logs lockedLogBuffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	first := env.engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Failed)
	logs.Reset()
	second := env.engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	require.True(t, second.ProcessingComplete())
	assert.NotContains(t, logs.String(), "sync piebald parse")

	logs.Reset()
	tempPath, rebuild, rebuildErr := env.engine.ResyncBuild(t.Context(), nil)
	defer os.Remove(tempPath)
	require.NoError(t, rebuildErr)
	assert.Equal(t, 1, rebuild.Failed)
	assert.Contains(t, logs.String(), "sync piebald parse")
}

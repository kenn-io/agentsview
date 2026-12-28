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
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func createLegacyPiebaldDB(t *testing.T, dir string) *syncenv.PiebaldTestDB {
	t.Helper()
	database := syncenv.CreatePiebaldDB(t, dir)
	database.MustExec(t, "remove legacy optional column",
		`ALTER TABLE chats DROP COLUMN current_directory`,
	)
	return database
}

func TestPiebaldDisconnectedCycleUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	source := syncenv.CreatePiebaldDB(t, root)
	source.AddLegacyChat(t, 42, "Cycle", "Prompt", "Answer", "2026-05-01T10:05:00Z")
	source.MustExec(t, "add disconnected cycle", `
		UPDATE chats SET message_count = 4;
		UPDATE messages SET parent_message_id = 4201 WHERE id = 4202;
		INSERT INTO messages (id, parent_chat_id, parent_message_id, role, created_at, updated_at, status)
		VALUES (4203, 42, 4204, 'user', '2026-05-01T10:00:04Z', '2026-05-01T10:00:04Z', 'completed'),
		       (4204, 42, 4203, 'assistant', '2026-05-01T10:00:05Z', '2026-05-01T10:00:05Z', 'completed')`)
	source.AddTextPart(t, 42030, 4203, 0, "Follow-up", false)
	source.AddTextPart(t, 42040, 4204, 0, "Reply", false)

	path := filepath.Join(t.TempDir(), "archive.db")
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPiebald: {root}}, Machine: "local"}
	archive, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	engine := sync.NewEngine(ctx, archive, cfg)
	stats := engine.SyncAll(ctx, nil)
	engine.Close()
	require.Equal(t, 1, stats.Synced)
	// Recreate the truncated archive while keeping the source fingerprint.
	require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE ordinal >= 2;
			UPDATE sessions SET message_count = 2, user_message_count = 1, data_version = 285;
			PRAGMA user_version = 285`)
		return err
	}))
	const id = "piebald:42"
	assertMessageContent(t, archive, id, "Prompt", "Answer")
	require.NoError(t, archive.Close())

	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	upgraded := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Zero(t, upgraded.SyncAll(ctx, nil).Failed)
	assertMessageContent(t, reopened, id, "Prompt", "Answer", "Follow-up", "Reply")
	assert.Equal(t, source.Path+"#42", upgraded.FindSourceFile(ctx, id))
	assert.Equal(t, []parser.AgentType{parser.AgentPiebald}, db.ScopedDataVersionProviders(285, 286))
}

func TestSyncPiebaldSingleBulkAndIncremental(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentPiebald)
	piebald := syncenv.CreatePiebaldDB(t, env.PiebaldDir)
	piebald.AddChatWithFork(t, 42)
	piebald.AddChat(t, 7, "Single Piebald", "One chat.", "One answer.", "2026-05-01T10:05:00Z")
	piebald.AddChat(t, 100, "Piebald Bulk Sync", "Please add Piebald support.", "Added Piebald support.", "2026-05-01T10:06:00Z")
	piebald.AddChat(t, 301, "Chat A", "Prompt A.", "Answer A.", "2026-05-01T10:01:00Z")
	piebald.AddChat(t, 302, "Chat B", "Prompt B.", "Answer B.", "2026-05-01T10:02:00Z")

	t.Run("fork", func(t *testing.T) {
		require.NoError(t, env.Engine.SyncSingleSession("piebald:42-200"), "SyncSingleSession(fork)")
		syncenv.AssertSessionMessageCount(t, env.DB, "piebald:42-200", 2)
		syncenv.AssertSessionMessageCount(t, env.DB, "piebald:42", 4)

		src := env.Engine.FindSourceFile(t.Context(), "piebald:42-200")
		// Piebald is a provider-authoritative DB-backed provider. A fork session
		// resolves to its base chat virtual <db>#<chatID> path, matching the
		// stored session file_path the provider re-parses.
		wantSrc := filepath.Join(env.PiebaldDir, "app.db") + "#42"
		assert.Equal(t, wantSrc, src)

		mtime := env.Engine.SourceMtime(t.Context(), "piebald:42-200")
		assert.NotZero(t, mtime, "SourceMtime(fork) returned zero")
	})

	t.Run("unknown fork", func(t *testing.T) {
		err := env.Engine.SyncSingleSession("piebald:42-999")
		require.Error(t, err, "SyncSingleSession(piebald:42-999) returned nil; want not-found error")
		src := env.Engine.FindSourceFile(t.Context(), "piebald:42-999")
		assert.Empty(t, src, "FindSourceFile(piebald:42-999)")
		mtime := env.Engine.SourceMtime(t.Context(), "piebald:42-999")
		assert.Zero(t, mtime, "SourceMtime(piebald:42-999)")
	})

	t.Run("chat", func(t *testing.T) {
		require.NoError(t, env.Engine.SyncSingleSession("piebald:7"), "SyncSingleSession")
		assertSessionProject(t, env.DB, "piebald:7", "app")
		syncenv.AssertSessionMessageCount(t, env.DB, "piebald:7", 2)

		src := env.Engine.FindSourceFile(t.Context(), "piebald:7")
		// Piebald resolves the per-session virtual <db>#<chatID> path the provider
		// parses, matching the stored session file_path.
		wantSrc := filepath.Join(env.PiebaldDir, "app.db") + "#7"
		assert.Equal(t, wantSrc, src)

		mtime := env.Engine.SourceMtime(t.Context(), "piebald:7")
		require.NotZero(t, mtime, "SourceMtime returned zero")

		_, storedMtime, ok := env.DB.GetSessionFileInfo(t.Context(), "piebald:7")
		require.True(t, ok, "session file info not found")
		assert.Equal(t, mtime, storedMtime)
	})

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 3, Synced: 3, Skipped: 0})
	assertSessionProject(t, env.DB, "piebald:100", "app")
	syncenv.AssertSessionMessageCount(t, env.DB, "piebald:100", 2)
	assertMessageRoles(t, env.DB, "piebald:100", "user", "assistant")
	assertToolCallCount(t, env.DB, "piebald:100", 1)
	assertMessageContent(t, env.DB, "piebald:100", "Please add Piebald support.", "Added Piebald support.")

	_, storedMtimeA, okA := env.DB.GetSessionFileInfo(t.Context(), "piebald:301")
	require.True(t, okA, "session A file info not found after initial sync")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 0, Synced: 0, Skipped: 0})

	piebald.MustExec(t, "update B updated_at",
		`UPDATE chats SET updated_at = '2026-05-01T10:03:00Z' WHERE id = 302`,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})
	_, storedMtimeA2, okA2 := env.DB.GetSessionFileInfo(t.Context(), "piebald:301")
	require.True(t, okA2, "session A file info not found after partial sync")
	assert.Equal(t, storedMtimeA, storedMtimeA2, "A's stored mtime changed")
}

func TestSyncPiebaldLegacySchema(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentPiebald)
	piebald := createLegacyPiebaldDB(t, env.PiebaldDir)
	piebald.AddLegacyChat(
		t, 42, "Legacy Piebald", "Read this old chat.",
		"It imported.", "2026-05-01T10:05:00Z",
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertSessionProjectAndCwd(
		t, env.DB, "piebald:42", "project", "/repo/worktree",
	)
	syncenv.AssertSessionMessageCount(t, env.DB, "piebald:42", 2)
	assertMessageContent(
		t, env.DB, "piebald:42", "Read this old chat.", "It imported.",
	)
}

func TestSyncPiebaldFullSyncSuppressesStableParseFailure(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentPiebald)
	piebald := syncenv.CreatePiebaldDB(t, env.PiebaldDir)
	piebald.AddChat(
		t, 42, "Broken Piebald", "A prompt.", "An answer.",
		"2026-05-01T10:05:00Z",
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	beforeMessages, err := env.DB.GetAllMessages(t.Context(), "piebald:42")
	require.NoError(t, err)
	require.Len(t, beforeMessages, 2)
	beforeBaseline, err := env.DB.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(parser.AgentPiebald),
		[]db.StoredSourcePathHintScope{
			{Path: env.PiebaldDir, IncludeVirtualMembers: true},
		}, db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, beforeBaseline, 1)
	_, storedMtime, ok := env.DB.GetSessionFileInfo(t.Context(), "piebald:42")
	require.True(t, ok, "session file info not found")
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = file_mtime + 1 WHERE id = ?",
			"piebald:42",
		)
		return err
	}))
	piebald.MustExec(t, "drop messages table", `DROP TABLE messages`)

	// The engine logs parse failures from background goroutines (signal
	// recompute retries), so the capture buffer must be safe for
	// concurrent writes and resets.
	var logs lockedLogBuffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	first := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Failed)
	require.Contains(t, logs.String(), "sync piebald parse")

	logs.Reset()
	second := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	require.True(t, second.ProcessingComplete())
	assert.NotContains(t, logs.String(), "sync piebald parse")
	afterMessages, err := env.DB.GetAllMessages(t.Context(), "piebald:42")
	require.NoError(t, err)
	assert.Equal(t, beforeMessages, afterMessages)
	afterBaseline, err := env.DB.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(parser.AgentPiebald),
		[]db.StoredSourcePathHintScope{
			{Path: env.PiebaldDir, IncludeVirtualMembers: true},
		}, db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	assert.Equal(t, beforeBaseline, afterBaseline)

	piebald.MustExec(t, "restore messages table", `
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
	piebald.MustExec(t, "restore messages",
		`INSERT INTO messages
			(id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES
			(4201, 42, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed'),
			(4202, 42, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z', 'completed')`,
	)
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = ? WHERE id = ?",
			storedMtime, "piebald:42",
		)
		return err
	}))

	logs.Reset()
	recovered := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, recovered.Failed)
	require.Equal(t, 1, recovered.Synced)
	assert.Contains(t, logs.String(), "piebald write")
	syncenv.AssertSessionMessageCount(t, env.DB, "piebald:42", 2)
}

func TestPiebaldFailureRepairAfterRestart(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"full-sync", "changed-path"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			env := syncenv.SetupAgent(t, parser.AgentPiebald)
			piebald := syncenv.CreatePiebaldDB(t, env.PiebaldDir)
			piebald.AddChat(t, 42, "Repair", "A prompt.", "An answer.", "2026-05-01T10:05:00Z")
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
			_, mtime, ok := env.DB.GetSessionFileInfo(t.Context(), "piebald:42")
			require.True(t, ok)
			require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET file_mtime = file_mtime + 1 WHERE id = 'piebald:42'")
				return err
			}))
			piebald.MustExec(t, "break schema", `ALTER TABLE messages RENAME TO unavailable_messages`)
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Failed)
			failures, err := env.DB.LoadSourceFailures(t.Context())
			require.NoError(t, err)
			require.Len(t, failures, 1)

			restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentPiebald: {env.PiebaldDir}},
				Machine:   "local",
			})
			t.Cleanup(restarted.Close)
			piebald.MustExec(t, "repair schema", `ALTER TABLE unavailable_messages RENAME TO messages`)
			piebald.MustExec(t, "repair content", `UPDATE message_node_text SET content = 'Recovered answer.' WHERE content = 'An answer.'`)
			require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET file_mtime = ? WHERE id = 'piebald:42'", mtime)
				return err
			}))
			if mode == "full-sync" {
				stats := restarted.SyncAll(t.Context(), nil)
				require.True(t, stats.ProcessingComplete())
				require.Equal(t, 1, stats.Synced)
			} else {
				require.NoError(t, restarted.SyncPathsContext(t.Context(), []string{piebald.Path}))
			}
			assertMessageContent(t, env.DB, "piebald:42", "A prompt.", "Recovered answer.")
		})
	}
}

func TestResyncBuildPiebaldFailureBypassesMemo(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentPiebald)
	piebald := syncenv.CreatePiebaldDB(t, env.PiebaldDir)
	piebald.AddChat(
		t, 42, "Broken Piebald", "A prompt.", "An answer.",
		"2026-05-01T10:05:00Z",
	)
	piebald.MustExec(t, "drop messages table", `DROP TABLE messages`)

	// Background goroutines (signal recompute retries) log while this
	// test resets and reads the capture buffer.
	var logs lockedLogBuffer
	previousWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	first := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Failed)
	logs.Reset()
	second := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	require.True(t, second.ProcessingComplete())
	assert.NotContains(t, logs.String(), "sync piebald parse")

	logs.Reset()
	tempPath, rebuild, rebuildErr := env.Engine.ResyncBuild(t.Context(), nil)
	defer os.Remove(tempPath)
	require.NoError(t, rebuildErr)
	assert.Equal(t, 1, rebuild.Failed)
	assert.Contains(t, logs.String(), "sync piebald parse")
}

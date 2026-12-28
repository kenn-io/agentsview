package exportcmd

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestExportConversationsMaintenanceAdvice(t *testing.T) {
	database := clitest.SeedExportSessionsArchive(t)
	dir := filepath.Dir(database.Path())
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "alpha-new", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	path := database.Path()
	require.NoError(t, database.Close())
	clitest.MarkArchiveStale(t, path)
	database = dbtest.OpenTestDBAt(t, path)
	// Let the CLI read the archive while the daemon still reports a rebuild.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", db.CurrentDataVersion()))
		return err
	}))
	runtime := runtimetest.DaemonRuntimeFromTestURL(t, clitest.StartPlanUsageTestDaemon(t, dir, database))
	runtimetest.WriteDaemonRuntime(t, dir, runtime.Host, runtime.Port, "test", false)
	require.NoError(t, database.CloseWriter())

	_, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.ErrorContains(t, err, "initializing conversation export: archive is read-only while it rebuilds; retry after it finishes")

	database.MarkDataCurrent()
	_, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.ErrorContains(t, err, "initializing conversation export: archive is read-only for a maintenance pass; retry after it finishes")

	require.NoError(t, database.ReopenWriter())
	stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.NoError(t, err)
	var page struct {
		Changes []struct {
			SessionID string `json:"session_id"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	require.Len(t, page.Changes, 1)
	assert.Equal(t, "alpha-new", page.Changes[0].SessionID)
}

func TestExportConversationSchemaIsRequiredOnlyForConversations(t *testing.T) {
	for name, setup := range map[string]string{
		"missing tables":            `DROP TABLE conversation_messages; DROP TABLE conversation_session_changes`,
		"incomplete initialization": `DELETE FROM archive_metadata WHERE key = 'conversation_export_initialized'`,
	} {
		t.Run(name, func(t *testing.T) {
			database := clitest.SeedExportSessionsArchive(t)
			path := database.Path()
			require.NoError(t, database.Close())
			raw, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), setup)
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			stdout, stderr, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "sessions", "--format", "json")
			require.NoError(t, err)
			assert.Empty(t, stderr)
			document := clitest.DecodeExportSessionsDocument(t, stdout)
			require.Len(t, document.Sessions, 2)
			assert.Equal(t, "alpha-new", document.Sessions[0].ID)
			assert.Equal(t, "alpha-old", document.Sessions[1].ID)
			if name == "incomplete initialization" {
				// The message command prepares a cold archive before looking up the message.
				stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "message", "alpha-new", "message-a", "--revision", "1", "--database-id", "export-sessions-test-db")
				require.ErrorIs(t, err, sql.ErrNoRows)
				assert.Empty(t, stdout)
				raw, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				var initialized string
				require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key = 'conversation_export_initialized'`).Scan(&initialized))
				assert.Equal(t, "1", initialized)
				require.NoError(t, raw.Close())
				return
			}
			for _, args := range [][]string{
				{"export", "conversations", "changes"},
				{"export", "conversations", "message", "alpha-new", "message-a", "--revision", "1", "--database-id", "export-sessions-test-db"},
			} {
				stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), args...)
				require.Error(t, err)
				assert.True(t, db.IsSchemaUpgradeRequired(err))
				assert.Contains(t, err.Error(), "agentsview daemon restart")
				assert.Empty(t, stdout)
			}
			// While another process starts the daemon, the advice is to wait.
			runtimetest.HoldExternalDaemonStartLock(t, filepath.Dir(path))
			for _, args := range [][]string{
				{"export", "conversations", "changes"},
				{"export", "conversations", "message", "alpha-new", "message-a", "--revision", "1", "--database-id", "export-sessions-test-db"},
			} {
				_, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), args...)
				require.Error(t, err)
				assert.True(t, db.IsSchemaUpgradeRequired(err))
				assert.Contains(t, err.Error(), "AgentsView is starting and upgrading this archive")
				assert.NotContains(t, err.Error(), "daemon restart")
			}
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after, "read-only export must not run archive migrations")
		})
	}
}

func TestConversationExportOpenSchemaUpgradeAdvice(t *testing.T) {
	dataDir := clitest.DataDir(t)
	path := filepath.Join(dataDir, "sessions.db")
	require.NoError(t, clitest.SeedExportSessionsArchiveAt(t, path).Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "DROP INDEX idx_messages_usage_timestamp")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	for _, starting := range []bool{false, true} {
		if starting {
			runtimetest.HoldExternalDaemonStartLock(t, dataDir)
		}
		_, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
		require.Error(t, err)
		assert.True(t, db.IsSchemaUpgradeRequired(err))
		if starting {
			assert.Equal(t, 1, strings.Count(err.Error(), "AgentsView is starting and upgrading this archive"))
			assert.NotContains(t, err.Error(), "daemon restart")
		} else {
			assert.Equal(t, 1, strings.Count(err.Error(), "agentsview daemon restart"))
		}
	}
}

func TestConversationUpgradeHintPreservesOtherErrors(t *testing.T) {
	t.Parallel()
	cause := errors.New("conversation read failed")
	assert.Same(t, cause, conversationUpgradeHint(newRootCommand(), cause))
}

func TestConversationInitializationAdviceMatchesTextMode(t *testing.T) {
	for _, mode := range []string{"stored", "visible"} {
		t.Run(mode, func(t *testing.T) {
			command := newConversationMessageCommand()
			require.NoError(t, command.Flags().Set("text-mode", mode))
			err := writeConversationExportError(command, conversationdb.ErrConversationInitializationRequired)
			require.ErrorIs(t, err, conversationdb.ErrConversationInitializationRequired)
			assert.Contains(t, err.Error(), "changes --text-mode "+mode)
		})
	}
}

func TestExportConversationsFirstExportBuildsProjection(t *testing.T) {
	for name, replicaServing := range map[string]bool{
		"no daemon": false,
		// A replica serve does not own the SQLite archive, so the export
		// builds the index directly instead of asking it.
		"read-only replica serving": true,
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := clitest.DataDir(t)
			if replicaServing {
				host, port := runtimetest.PingServer(t)
				runtimetest.WriteRuntimeRecordFixture(t, dataDir, runtimetest.DaemonRuntimeRecord(host, port, runtimetest.WithRuntimeReadOnly(true)))
			}
			assertFirstConversationExportBuildsProjection(t, filepath.Join(dataDir, "sessions.db"))
		})
	}
	t.Run("pending visible backfill", func(t *testing.T) {
		path := filepath.Join(clitest.DataDir(t), "sessions.db")
		database := dbtest.OpenTestDBAt(t, path)
		clitest.InsertExportSessionsTestSession(t, database, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "sample-agent"})
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "assistant", SourceUUID: "reply", Content: "Saved reply", DialogueText: new("Saved reply")}}))
		page, err := database.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
		require.NoError(t, err)
		require.Len(t, page.Changes, 1)
		require.NoError(t, database.Close())
		raw, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, raw.Close()) })
		_, err = raw.ExecContext(t.Context(), `DROP TRIGGER conversation_visible_revise;
ALTER TABLE conversation_messages DROP COLUMN visible_digest;
ALTER TABLE conversation_messages DROP COLUMN visible_text_bytes;
ALTER TABLE conversation_messages DROP COLUMN visible_gap;`)
		require.NoError(t, err)
		require.NoError(t, raw.Close())
		daemon, err := archivedb.Wrap(db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil))
		require.NoError(t, err)
		require.True(t, daemon.DeferredMaintenancePending())
		require.NoError(t, daemon.Close())
		change := page.Changes[0]
		stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "message", "chat", change.MessageID, "--database-id", page.DatabaseID, "--revision", change.Revision, "--text-mode", "visible")
		require.ErrorIs(t, err, conversationdb.ErrConversationRevisionChanged)
		assert.Empty(t, stdout)
		stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--text-mode", "visible")
		require.NoError(t, err)
		var visible conversationdb.ConversationExportResult
		require.NoError(t, json.Unmarshal([]byte(stdout), &visible))
		var revision string
		for _, item := range visible.Changes {
			if item.MessageID == change.MessageID {
				revision = item.Revision
			}
		}
		require.NotEmpty(t, revision)
		stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "message", "chat", change.MessageID, "--database-id", visible.DatabaseID, "--revision", revision, "--text-mode", "visible")
		require.NoError(t, err)
		var body conversationdb.ConversationMessage
		require.NoError(t, json.Unmarshal([]byte(stdout), &body))
		require.NotNil(t, body.Text)
		assert.Equal(t, "Saved reply", *body.Text)
	})
}

func assertFirstConversationExportBuildsProjection(t *testing.T, path string) {
	t.Helper()
	database := dbtest.OpenTestDBAt(t, path)
	clitest.InsertExportSessionsTestSession(t, database, db.Session{
		ID: "chat", Project: "sample", Machine: "local", Agent: "gemini",
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	require.NoError(t, database.Close())

	stdout, stderr, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	var page struct {
		DatabaseID string `json:"database_id"`
		Checkpoint string `json:"checkpoint"`
		Changes    []struct {
			SessionID string `json:"session_id"`
			MessageID string `json:"message_id"`
			Revision  string `json:"revision"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	require.Len(t, page.Changes, 1, "the first export builds the projection and serves it")
	change := page.Changes[0]
	stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", change.SessionID, change.MessageID,
		"--revision", change.Revision, "--database-id", page.DatabaseID)
	require.NoError(t, err)
	assert.Contains(t, stdout, "Saved reply")
	stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--checkpoint", page.Checkpoint)
	require.NoError(t, err)
	assert.Contains(t, stdout, `"changes":[]`)
}

func TestExportConversationsEmptyCheckpoint(t *testing.T) {
	clitest.SeedExportReportingArchive(t)
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	stdout, stderr, err := clitest.ExecuteExportSessionsCommand(
		newExportReportingTestRoot(now), "export", "conversations", "changes",
	)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	var first struct {
		SchemaVersion int              `json:"schema_version"`
		Checkpoint    string           `json:"checkpoint"`
		Changes       []jsontext.Value `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &first))
	assert.Equal(t, 1, first.SchemaVersion)
	require.NotEmpty(t, first.Checkpoint)
	assert.Empty(t, first.Changes)
	stdout, stderr, err = clitest.ExecuteExportSessionsCommand(
		newExportReportingTestRoot(now), "export", "conversations", "changes",
		"--checkpoint", first.Checkpoint,
	)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	var next struct {
		Checkpoint string           `json:"checkpoint"`
		Changes    []jsontext.Value `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &next))
	assert.Equal(t, first.Checkpoint, next.Checkpoint)
	assert.Empty(t, next.Changes)
}

func TestExportConversationUsagePolicyRejectsStoredBodyBeforeRestart(t *testing.T) {
	path := filepath.Join(clitest.DataDir(t), "sessions.db")
	t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", "full")
	database := dbtest.OpenTestDBAt(t, path)
	clitest.InsertExportSessionsTestSession(t, database, db.Session{
		ID: "chat", Project: "sample", Machine: "local", Agent: "gemini",
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	page, err := database.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
	change := page.Changes[0]
	require.NoError(t, database.Close())
	args := []string{
		"export", "conversations", "message", change.SessionID, change.MessageID,
		"--revision", change.Revision, "--database-id", page.DatabaseID,
	}
	stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), args...)
	require.NoError(t, err)
	assert.Contains(t, stdout, "Saved reply")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", "usage")
	stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), args...)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
	assert.Empty(t, stdout)
	stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.NoError(t, err, "text-free change listings remain available")
	assert.NotContains(t, stdout, "Saved reply")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after, "read-only exports must not rewrite the archive")
}

func TestExportConversationsPagesBodiesAndCorrections(t *testing.T) {
	path := filepath.Join(clitest.DataDir(t), "sessions.db")
	database := dbtest.OpenTestDBAt(t, path)
	clitest.InsertExportSessionsTestSession(t, database, db.Session{
		ID: "conversation-a", Project: "project-a", Machine: "local", Agent: "claude",
		MessageCount: 2, UserMessageCount: 2,
	})
	rows := []db.Message{
		{SessionID: "conversation-a", Ordinal: 0, Role: "user", Content: "αβγ", SourceUUID: "native-a"},
		{SessionID: "conversation-a", Ordinal: 1, Role: "user", Content: "αβγ", SourceUUID: "native-b"},
	}
	require.NoError(t, database.InsertMessages(t.Context(), rows))

	stdout, stderr, err := clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "changes", "--limit", "1")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.NotContains(t, stdout, "αβγ", "the change listing must not contain message text")
	var page conversationdb.ConversationExportResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	require.Len(t, page.Changes, 1)
	require.NotEmpty(t, page.NextCursor)
	assert.Empty(t, page.Checkpoint)
	var messages []db.ConversationChange
	for {
		for _, change := range page.Changes {
			if change.Type == "message" {
				messages = append(messages, change)
			}
		}
		if page.NextCursor == "" {
			break
		}
		stdout, stderr, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
			"export", "conversations", "changes", "--cursor", page.NextCursor, "--limit", "1")
		require.NoError(t, err)
		assert.Empty(t, stderr)
		require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	}
	require.Len(t, messages, 2)
	first := messages[0]
	assert.NotEqual(t, first.MessageID, messages[1].MessageID, "identical utterances remain distinct")
	require.NotEmpty(t, page.Checkpoint)
	checkpoint := page.Checkpoint

	stdout, stderr, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", first.Revision, "--database-id", page.DatabaseID, "--max-bytes", "4")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	var body conversationdb.ConversationMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &body))
	require.NotNil(t, body.Text)
	assert.Equal(t, "αβ", *body.Text)
	assert.EqualValues(t, 4, body.NextOffset)
	assert.EqualValues(t, 6, body.TextBytes)
	stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", first.Revision, "--database-id", page.DatabaseID, "--offset", "4", "--max-bytes", "4")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(stdout), &body))
	require.NotNil(t, body.Text)
	assert.Equal(t, "γ", *body.Text)
	assert.EqualValues(t, 6, body.NextOffset)

	rows[0].Content = "corrected"
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "conversation-a", rows))
	stdout, stderr, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", first.Revision, "--database-id", page.DatabaseID)
	require.ErrorIs(t, err, conversationdb.ErrConversationRevisionChanged)
	assert.Equal(t, 5, cli.ExitCode(err))
	assert.Contains(t, stderr, `"error":"revision_changed"`)
	assert.Empty(t, stdout, "stale reads must not return newer text under an old revision")
	stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "changes", "--checkpoint", checkpoint)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	require.Len(t, page.Changes, 1)
	assert.Equal(t, first.MessageID, page.Changes[0].MessageID)
	assert.NotEqual(t, first.Revision, page.Changes[0].Revision)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "conversation-a", rows[1:]))
	stdout, stderr, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", page.Changes[0].Revision, "--database-id", page.DatabaseID)
	require.ErrorIs(t, err, conversationdb.ErrConversationRevisionChanged)
	assert.Equal(t, 5, cli.ExitCode(err))
	assert.Contains(t, stderr, `"error":"revision_changed"`)
	assert.Empty(t, stdout)

	// A rebuilt generation must not accept the saved checkpoint or a
	// revision-pinned body request from the previous database.
	previousDatabaseID := page.DatabaseID
	require.NoError(t, database.SetDatabaseIDForTest(t.Context(), "replacement-generation"))
	stdout, stderr, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "changes", "--checkpoint", page.Checkpoint)
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"error":"reconciliation_required"`)
	stdout, stderr, err = clitest.ExecuteExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", page.Changes[0].Revision, "--database-id", previousDatabaseID)
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"error":"reconciliation_required"`)
	require.NoError(t, database.Close())
	clitest.PromoteScopedUpgrade(t, path)
	whole, wholeErr, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "conversation-a")
	require.NoError(t, err)
	assert.Empty(t, wholeErr)
	assert.Contains(t, whole, "αβγ")
}

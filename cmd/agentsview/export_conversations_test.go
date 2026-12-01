package main

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestConversationExportRetriesPendingProjection(t *testing.T) {
	for _, first := range []string{"changes", "session"} {
		t.Run(first, func(t *testing.T) {
			dataDir := testDataDir(t)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			for i := 0; i < 257; i++ {
				id := fmt.Sprintf("session-%03d", i)
				insertExportSessionsTestSession(t, database, db.Session{ID: id, Project: "sample", Machine: "local", Agent: "claude", StartedAt: new(string("2024-01-01T00:00:00Z"))})
				require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: id, Role: "user", Content: id}}))
			}
			if first == "changes" {
				require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER fail_pending_projection BEFORE INSERT ON conversation_messages WHEN NEW.session_id='session-000' BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
					return err
				}))
				_, err := database.EnsureConversationExportInitialized(t.Context())
				require.ErrorContains(t, err, "interrupted")
			}
			require.NoError(t, database.Close())
			if first == "session" {
				stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "session-000")
				require.ErrorContains(t, err, "retry shortly")
				assert.Empty(t, stdout)
			}
			raw, err := sql.Open("sqlite3", filepath.Join(dataDir, "sessions.db"))
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER IF NOT EXISTS fail_pending_projection BEFORE INSERT ON conversation_messages WHEN NEW.session_id='session-000' BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
			require.NoError(t, err)
			stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "session-256")
			require.NoError(t, err, "a published session remains readable when the next batch fails")
			assert.Contains(t, stdout, "session-256")
			if first == "changes" {
				stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
				require.NoError(t, err)
				var page db.ConversationExportResult
				require.NoError(t, json.Unmarshal([]byte(stdout), &page))
				require.Len(t, page.Changes, 256)
				require.NotEmpty(t, page.Checkpoint)
			} else {
				stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "session-000")
				require.ErrorContains(t, err, "interrupted")
				assert.Empty(t, stdout)
			}
			_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_pending_projection`)
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			if first == "session" {
				stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "session", "session-000")
				require.NoError(t, err)
				var record db.ConversationSessionHeader
				require.NoError(t, json.Unmarshal([]byte(strings.Split(stdout, "\n")[0]), &record))
				assert.Equal(t, "session-000", record.SessionID)
			}
			var prior map[string]string
			for range 2 {
				seen := make(map[string]string)
				checkpoint, cursor := "", ""
				for len(seen) < 257 {
					args := []string{"export", "conversations", "changes"}
					if cursor != "" {
						args = append(args, "--cursor", cursor)
					} else if checkpoint != "" {
						args = append(args, "--checkpoint", checkpoint)
					}
					stdout, _, err := executeExportSessionsCommand(newRootCommand(), args...)
					require.NoError(t, err)
					var page db.ConversationExportResult
					require.NoError(t, json.Unmarshal([]byte(stdout), &page))
					require.NotEmpty(t, page.Changes)
					for _, change := range page.Changes {
						if change.Type == "message" {
							seen[change.SessionID] = change.MessageID
						}
					}
					cursor = page.NextCursor
					if page.Checkpoint != "" {
						checkpoint = page.Checkpoint
					}
				}
				if prior != nil {
					assert.Equal(t, prior, seen)
				}
				prior = seen
			}
		})
	}
}

func TestExportConversationSchemaIsRequiredOnlyForConversations(t *testing.T) {
	for name, setup := range map[string]string{
		"missing tables":            `DROP TABLE conversation_messages; DROP TABLE conversation_session_changes`,
		"incomplete initialization": `DELETE FROM archive_metadata WHERE key = 'conversation_export_initialized'`,
	} {
		t.Run(name, func(t *testing.T) {
			database := seedExportSessionsArchive(t)
			path := database.Path()
			require.NoError(t, database.Close())
			raw, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), setup)
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			stdout, stderr, err := executeExportSessionsCommand(newRootCommand(), "export", "sessions", "--format", "json")
			require.NoError(t, err)
			assert.Empty(t, stderr)
			document := decodeExportSessionsDocument(t, stdout)
			require.Len(t, document.Sessions, 2)
			assert.Equal(t, "alpha-new", document.Sessions[0].ID)
			assert.Equal(t, "alpha-old", document.Sessions[1].ID)
			if name == "incomplete initialization" {
				// A cold archive only lacks its projection; the message
				// command cannot build it, and says which command can.
				stdout, _, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "message", "alpha-new", "message-a", "--revision", "1", "--database-id", "export-sessions-test-db")
				require.ErrorIs(t, err, db.ErrConversationInitializationRequired)
				assert.Contains(t, err.Error(), "export conversations changes")
				assert.Empty(t, stdout)
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, before, after, "read-only export must not run archive migrations")
				return
			}
			for _, args := range [][]string{
				{"export", "conversations", "changes"},
				{"export", "conversations", "message", "alpha-new", "message-a", "--revision", "1", "--database-id", "export-sessions-test-db"},
			} {
				stdout, _, err := executeExportSessionsCommand(newRootCommand(), args...)
				require.Error(t, err)
				assert.True(t, db.IsSchemaUpgradeRequired(err))
				assert.Contains(t, err.Error(), "agentsview daemon restart")
				assert.Empty(t, stdout)
			}
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after, "read-only export must not run archive migrations")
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
			dataDir := testDataDir(t)
			if replicaServing {
				host, port := testPingServer(t)
				writeRuntimeRecordFixture(t, dataDir, daemonRuntimeRecord(host, port, withRuntimeReadOnly(true)))
			}
			assertFirstConversationExportBuildsProjection(t, filepath.Join(dataDir, "sessions.db"))
		})
	}
}

func assertFirstConversationExportBuildsProjection(t *testing.T, path string) {
	t.Helper()
	database := dbtest.OpenTestDBAt(t, path)
	insertExportSessionsTestSession(t, database, db.Session{
		ID: "chat", Project: "sample", Machine: "local", Agent: "gemini",
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	require.NoError(t, database.Close())

	stdout, stderr, err := executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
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
	stdout, _, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", change.SessionID, change.MessageID,
		"--revision", change.Revision, "--database-id", page.DatabaseID)
	require.NoError(t, err)
	assert.Contains(t, stdout, "Saved reply")
	stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--checkpoint", page.Checkpoint)
	require.NoError(t, err)
	assert.Contains(t, stdout, `"changes":[]`)
}

func TestExportConversationsEmptyCheckpoint(t *testing.T) {
	seedExportReportingArchive(t)
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	stdout, stderr, err := executeExportSessionsCommand(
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
	stdout, stderr, err = executeExportSessionsCommand(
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
	path := filepath.Join(testDataDir(t), "sessions.db")
	t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", "full")
	database := dbtest.OpenTestDBAt(t, path)
	insertExportSessionsTestSession(t, database, db.Session{
		ID: "chat", Project: "sample", Machine: "local", Agent: "gemini",
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
	change := page.Changes[0]
	require.NoError(t, database.Close())
	args := []string{
		"export", "conversations", "message", change.SessionID, change.MessageID,
		"--revision", change.Revision, "--database-id", page.DatabaseID,
	}
	stdout, _, err := executeExportSessionsCommand(newRootCommand(), args...)
	require.NoError(t, err)
	assert.Contains(t, stdout, "Saved reply")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", "usage")
	stdout, _, err = executeExportSessionsCommand(newRootCommand(), args...)
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
	assert.Empty(t, stdout)
	stdout, _, err = executeExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.NoError(t, err, "text-free change listings remain available")
	assert.NotContains(t, stdout, "Saved reply")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after, "read-only exports must not rewrite the archive")
}

func TestExportConversationsPagesBodiesAndCorrections(t *testing.T) {
	path := filepath.Join(testDataDir(t), "sessions.db")
	database := dbtest.OpenTestDBAt(t, path)
	insertExportSessionsTestSession(t, database, db.Session{
		ID: "conversation-a", Project: "project-a", Machine: "local", Agent: "claude",
		MessageCount: 2, UserMessageCount: 2,
	})
	rows := []db.Message{
		{SessionID: "conversation-a", Ordinal: 0, Role: "user", Content: "αβγ", SourceUUID: "native-a"},
		{SessionID: "conversation-a", Ordinal: 1, Role: "user", Content: "αβγ", SourceUUID: "native-b"},
	}
	require.NoError(t, database.InsertMessages(t.Context(), rows))

	stdout, stderr, err := executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "changes", "--limit", "1")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.NotContains(t, stdout, "αβγ", "the change listing must not contain message text")
	var page db.ConversationExportResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	require.Len(t, page.Changes, 1)
	require.NotEmpty(t, page.NextCursor)
	assert.Empty(t, page.Checkpoint)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	whole, wholeErr, err := executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "session", "conversation-a")
	require.NoError(t, err)
	assert.Empty(t, wholeErr)
	assert.Contains(t, whole, "αβγ")
	for line := range strings.SplitSeq(strings.TrimSpace(whole), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
	}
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
		stdout, stderr, err = executeExportSessionsCommand(newRootCommand(),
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

	stdout, stderr, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", first.Revision, "--database-id", page.DatabaseID, "--max-bytes", "4")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	var body db.ConversationMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &body))
	require.NotNil(t, body.Text)
	assert.Equal(t, "αβ", *body.Text)
	assert.EqualValues(t, 4, body.NextOffset)
	assert.EqualValues(t, 6, body.TextBytes)
	stdout, _, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", first.Revision, "--database-id", page.DatabaseID, "--offset", "4", "--max-bytes", "4")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(stdout), &body))
	require.NotNil(t, body.Text)
	assert.Equal(t, "γ", *body.Text)
	assert.EqualValues(t, 6, body.NextOffset)

	rows[0].Content = "corrected"
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "conversation-a", rows))
	stdout, stderr, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", first.Revision, "--database-id", page.DatabaseID)
	require.ErrorIs(t, err, db.ErrConversationRevisionChanged)
	assert.Equal(t, 5, exitCodeFromError(err))
	assert.Contains(t, stderr, `"error":"revision_changed"`)
	assert.Empty(t, stdout, "stale reads must not return newer text under an old revision")
	stdout, _, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "changes", "--checkpoint", checkpoint)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	require.Len(t, page.Changes, 1)
	assert.Equal(t, first.MessageID, page.Changes[0].MessageID)
	assert.NotEqual(t, first.Revision, page.Changes[0].Revision)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "conversation-a", rows[1:]))
	stdout, stderr, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", page.Changes[0].Revision, "--database-id", page.DatabaseID)
	require.ErrorIs(t, err, db.ErrConversationRevisionChanged)
	assert.Equal(t, 5, exitCodeFromError(err))
	assert.Contains(t, stderr, `"error":"revision_changed"`)
	assert.Empty(t, stdout)

	// A rebuilt generation must not accept the saved checkpoint or a
	// revision-pinned body request from the previous database.
	previousDatabaseID := page.DatabaseID
	require.NoError(t, database.SetDatabaseIDForTest(t.Context(), "replacement-generation"))
	stdout, stderr, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "changes", "--checkpoint", page.Checkpoint)
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"error":"reconciliation_required"`)
	stdout, stderr, err = executeExportSessionsCommand(newRootCommand(),
		"export", "conversations", "message", first.SessionID, first.MessageID,
		"--revision", page.Changes[0].Revision, "--database-id", previousDatabaseID)
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, `"error":"reconciliation_required"`)
}

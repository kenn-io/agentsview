package rebuilddb

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestConversationExportResyncKeepsIdentityAndOrphans(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	for _, id := range []string{"chat", "orphan", "legacy"} {
		require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: id, Project: "sample", Machine: "local", Agent: "codex"}))
	}
	msgs := []db.Message{{SessionID: "chat", Role: "user", Content: "Question"}}
	require.NoError(t, source.InsertMessages(t.Context(), msgs))
	require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{SessionID: "orphan", Role: "assistant", Content: "Retained", SourceUUID: "one"}}))
	require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{SessionID: "legacy", Role: "assistant", Content: "Unproven"}}))
	initial, err := conversationdb.New(source.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 3)
	destinationCore, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "rebuilt.db"))
	require.NoError(t, err)
	destination := New(destinationCore)
	t.Cleanup(func() { require.NoError(t, destination.Close()) })
	require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
	require.NoError(t, destination.UpsertSession(t.Context(), db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, destination.InsertMessages(t.Context(), msgs))
	_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	rebuilt, err := conversationdb.New(destination.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, initial.ArchiveID, rebuilt.ArchiveID)
	assert.NotEqual(t, initial.DatabaseID, rebuilt.DatabaseID)
	bySession := map[string]db.ConversationChange{}
	for _, change := range rebuilt.Changes {
		if change.Type == "message" {
			bySession[change.SessionID] = change
		}
	}
	for _, change := range initial.Changes {
		assert.Equal(t, change.MessageID, bySession[change.SessionID].MessageID)
	}
	assert.Equal(t, "identity_unavailable", bySession["legacy"].Gap)
	for session, text := range map[string]string{"chat": "Question", "orphan": "Retained"} {
		change := bySession[session]
		body, err := conversationdb.New(destination.DB).GetConversationMessage(ctx, conversationdb.ConversationMessageOptions{DatabaseID: rebuilt.DatabaseID, SessionID: session, MessageID: change.MessageID, Revision: change.Revision})
		require.NoError(t, err)
		require.NotNil(t, body.Text)
		assert.Equal(t, text, *body.Text)
	}
	_, err = conversationdb.New(destination.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.ErrorIs(t, err, conversationdb.ErrConversationReconciliationRequired)
}

func TestConversationExportCopiedUsagePolicyDropsBody(t *testing.T) {
	// A rebuild takes its source's cold or active state before copying.
	for _, sourceExported := range []bool{false, true} {
		t.Run(fmt.Sprintf("sourceExported=%t", sourceExported), func(t *testing.T) {
			ctx := t.Context()
			source := testDB(t)
			require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: "orphan", Project: "sample", Machine: "local", Agent: "claude"}))
			require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{SessionID: "orphan", Role: "assistant", Content: "Do not retain", SourceUUID: "one"}}))
			if sourceExported {
				_, err := conversationdb.New(source.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
				require.NoError(t, err)
			}
			destination := testDB(t)
			require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
			destination.SetArchiveContent(config.ArchiveContentUsage)
			_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			result, err := conversationdb.New(destination.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			messages := map[string]db.ConversationChange{}
			for _, change := range result.Changes {
				assert.Equal(t, "archive_content_excluded", change.Gap, "%s %s", change.Type, change.SessionID)
				if change.Type == "message" {
					messages[change.SessionID] = change
				}
			}
			require.Len(t, messages, 1)
			change := messages["orphan"]
			reader, err := db.OpenReadOnly(ctx, destination.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			body, err := conversationdb.New(reader).GetConversationMessage(ctx, conversationdb.ConversationMessageOptions{DatabaseID: result.DatabaseID, SessionID: "orphan", MessageID: change.MessageID, Revision: change.Revision})
			require.NoError(t, err)
			assert.Nil(t, body.Text)
			assert.Equal(t, "archive_content_excluded", body.Gap)
		})
	}
}

func TestConversationExportUsesFinalCopiedContent(t *testing.T) {
	for _, trashed := range []bool{false, true} {
		t.Run(fmt.Sprintf("trashed=%t", trashed), func(t *testing.T) {
			source := testDB(t)
			require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "opencode"}))
			require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{
				SessionID: "chat", Role: "assistant", HasToolUse: true, Content: "Checking.\n[Bash]\n$ echo payload",
				ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"echo payload"}`}},
			}}))
			initial, err := conversationdb.New(source.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 1)
			if trashed {
				require.NoError(t, source.SoftDeleteSession(t.Context(), "chat"))
			}
			destination := testDB(t)
			require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
			destination.SetArchiveContent(config.ArchiveContentTranscripts)
			_, err = destination.CopyTrashedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			if trashed {
				_, err = destination.RestoreSession(t.Context(), "chat")
				require.NoError(t, err)
			}
			changes, err := conversationdb.New(destination.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			messageCount := 0
			for _, change := range changes.Changes {
				if change.Type != "message" {
					continue
				}
				messageCount++
				assert.Equal(t, initial.Changes[0].MessageID, change.MessageID)
				body, err := conversationdb.New(destination.DB).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{DatabaseID: changes.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision})
				require.NoError(t, err)
				require.NotNil(t, body.Text)
				assert.Equal(t, "Checking.\n[Bash]", *body.Text)
			}
			assert.Equal(t, 1, messageCount)
		})
	}
}

func TestConversationExportCopyRefreshesSanitizedMessages(t *testing.T) {
	for _, trashed := range []bool{false, true} {
		t.Run(fmt.Sprintf("trashed=%t", trashed), func(t *testing.T) {
			source := testDB(t)
			coretest.InsertSession(t, source.DB, "chat", "sample")
			coretest.InsertMessages(t, source.DB, db.Message{SessionID: "chat", Role: "assistant", Content: "Before", SourceUUID: "reply"})
			initial, err := conversationdb.New(source.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 1)
			// A pre-sanitization archive can contain bytes that its copied
			// projection must no longer describe after resync cleans them.
			_, err = source.Writer().Exec(t.Context(), `UPDATE messages SET content=?`, "After\x00cleanup")
			require.NoError(t, err)
			_, err = source.Writer().Exec(t.Context(), fmt.Sprintf("PRAGMA user_version=%d", db.SanitizedSourceDataVersion-1))
			require.NoError(t, err)
			if trashed {
				require.NoError(t, source.SoftDeleteSession(t.Context(), "chat"))
			}
			path := source.Path()
			require.NoError(t, source.Close())
			destination := testDB(t)
			require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), path))
			if trashed {
				_, err = destination.CopyTrashedDataFrom(t.Context(), path)
			} else {
				_, err = destination.CopyOrphanedDataFrom(t.Context(), path)
			}
			require.NoError(t, err)
			if trashed {
				_, err = destination.RestoreSession(t.Context(), "chat")
				require.NoError(t, err)
			}
			changes, err := conversationdb.New(destination.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			messageCount := 0
			for _, change := range changes.Changes {
				if change.Type != "message" {
					continue
				}
				messageCount++
				assert.Equal(t, initial.Changes[0].MessageID, change.MessageID)
				body, err := conversationdb.New(destination.DB).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{
					DatabaseID: changes.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision,
				})
				require.NoError(t, err)
				require.NotNil(t, body.Text)
				assert.Equal(t, "Aftercleanup", *body.Text)
			}
			assert.Equal(t, 1, messageCount)
		})
	}
}

func TestConversationExportResyncPreservesCopiedPolicyGap(t *testing.T) {
	for _, trashed := range []bool{false, true} {
		t.Run(fmt.Sprintf("trashed=%t", trashed), func(t *testing.T) {
			source := testDB(t)
			source.SetArchiveContent(config.ArchiveContentUsage)
			require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
			require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "assistant", Content: "Unclassified transcript"}}))
			if trashed {
				require.NoError(t, source.SoftDeleteSession(t.Context(), "chat"))
			}
			destination := testDB(t)
			_, err := destination.CopyTrashedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			if trashed {
				_, err = destination.RestoreSession(t.Context(), "chat")
				require.NoError(t, err)
			}
			copied, err := conversationdb.New(destination.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, copied.Changes, 2)
			for _, change := range copied.Changes {
				assert.Equal(t, "archive_content_excluded", change.Gap, change.Type)
			}
		})
	}
}

func TestConversationExportUsageRewritePreservesPolicyGaps(t *testing.T) {
	for _, writer := range []string{"messages", "content", "batch", "atomic", "rebuild"} {
		t.Run(writer, func(t *testing.T) {
			d := testDB(t)
			session := db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}
			msgs := []db.Message{
				{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Keep this prompt", SourceUUID: "prompt-one"},
				{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Reply without source identity"},
				{SessionID: "chat", Ordinal: 2, Role: "user", Content: "Remove this prompt later", SourceUUID: "prompt-two"},
			}
			require.NoError(t, d.UpsertSession(t.Context(), session))
			require.NoError(t, d.InsertMessages(t.Context(), msgs))
			initial, err := conversationdb.New(d.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 3)
			ids := map[int]string{}
			for _, change := range initial.Changes {
				ids[change.Ordinal] = change.MessageID
			}
			if writer == "rebuild" {
				source := d
				d = testDB(t)
				d.SetArchiveContent(config.ArchiveContentUsage)
				require.NoError(t, projectdb.New(d.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
				require.NoError(t, d.UpsertSession(t.Context(), session))
				require.NoError(t, d.InsertMessages(t.Context(), msgs))
				_, err = d.CopyOrphanedDataFrom(t.Context(), source.Path())
				require.NoError(t, err)
			} else {
				d.SetArchiveContent(config.ArchiveContentUsage)
				switch writer {
				case "messages":
					require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
				case "content":
					require.NoError(t, d.ReplaceSessionContent(t.Context(), "chat", msgs, db.SessionSignalUpdate{}, nil))
				case "batch", "atomic":
					writes := []db.SessionBatchWrite{{Session: session, Messages: msgs, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}}
					var result db.SessionBatchResult
					if writer == "batch" {
						result, err = d.WriteSessionBatch(writes)
					} else {
						result, err = d.WriteSessionBatchAtomic(t.Context(), writes)
					}
					require.NoError(t, err)
					require.Equal(t, 1, result.WrittenSessions)
				}
			}
			page, err := conversationdb.New(d.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, page.Changes, 4, "three retained messages and the session coverage gap")
			reader, err := db.OpenReadOnly(t.Context(), d.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			for _, change := range page.Changes {
				assert.False(t, change.Deleted)
				assert.Equal(t, "archive_content_excluded", change.Gap)
				assert.Empty(t, change.Digest)
				assert.Zero(t, change.TextBytes)
				if change.Type == "message" {
					assert.Equal(t, ids[change.Ordinal], change.MessageID)
					body, err := conversationdb.New(reader).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision})
					require.NoError(t, err)
					assert.Nil(t, body.Text, "excluded text must be removed from storage")
				}
			}
			require.NoError(t, reader.Close())
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
			quiet, err := conversationdb.New(d.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{Checkpoint: page.Checkpoint})
			require.NoError(t, err)
			assert.Empty(t, quiet.Changes, "repeated usage writes preserve IDs even without source identity")
			require.NoError(t, d.Close())
			full, err := db.Open(t.Context(), d.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, full.Close()) })
			require.NoError(t, full.ReplaceSessionMessages(t.Context(), "chat", msgs[:1]))
			restored, err := conversationdb.New(full).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, restored.Changes, 4)
			for _, change := range restored.Changes {
				if change.Type == "message" {
					assert.Equal(t, ids[change.Ordinal], change.MessageID)
					assert.Equal(t, change.Ordinal != 0, change.Deleted, "a complete replacement distinguishes real removals")
				}
			}
		})
	}
}

func TestConversationExportResyncRetainsHardDeletion(t *testing.T) {
	// A message deleted before its archive ever exported was never published,
	// so only an active archive carries its tombstone into the rebuild.
	for _, exported := range []bool{false, true} {
		t.Run(fmt.Sprintf("exported=%t", exported), func(t *testing.T) {
			source := testDB(t)
			for _, id := range []string{"chat", "empty"} {
				require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: id, Project: "sample", Machine: "local", Agent: "claude"}))
			}
			require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "assistant", Content: "Reply", SourceUUID: "one"}}))
			if exported {
				_, err := conversationdb.New(source.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
				require.NoError(t, err)
			}
			require.NoError(t, source.DeleteSession(t.Context(), "chat"))
			require.NoError(t, source.DeleteSession(t.Context(), "empty"))
			destination := testDB(t)
			require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
			_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			changes, err := conversationdb.New(destination.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			deletedSessions := map[string]bool{}
			deletedMessages := 0
			for _, change := range changes.Changes {
				assert.True(t, change.Deleted)
				if change.Type == "session" {
					deletedSessions[change.SessionID] = true
				} else {
					deletedMessages++
				}
			}
			assert.Equal(t, map[string]bool{"chat": true, "empty": true}, deletedSessions)
			expected := 0
			if exported {
				expected = 1
			}
			assert.Equal(t, expected, deletedMessages)
		})
	}
}

func TestConversationExportInitializesFromStoredArchive(t *testing.T) {
	for _, mode := range []string{"upgrade", "interrupted-upgrade", "orphan-copy", "usage-upgrade"} {
		t.Run(mode, func(t *testing.T) {
			d := testDB(t)
			if mode == "usage-upgrade" {
				d.SetArchiveContent(config.ArchiveContentUsage)
				require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "empty", Project: "sample", Machine: "local", Agent: "gemini"}))
			}
			require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "archived", Project: "sample", Machine: "local", Agent: "gemini"}))
			require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: "archived", Role: "assistant", Content: "A conversation retained in the database.", SourceUUID: "reply-one"}}))
			// Model an archive created before conversation-export tables existed.
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				rows, err := tx.QueryContext(t.Context(), `SELECT name FROM sqlite_master WHERE type='trigger' AND name LIKE 'conversation_%'`)
				if err != nil {
					return err
				}
				names, err := db.ScanStrings(rows)
				if err != nil {
					return err
				}
				for _, name := range names {
					if _, err := tx.ExecContext(t.Context(), `DROP TRIGGER "`+name+`"`); err != nil {
						return err
					}
				}
				_, err = tx.ExecContext(t.Context(), `DROP TABLE conversation_messages; DROP TABLE conversation_session_changes;
				 DELETE FROM archive_metadata WHERE key IN ('conversation_export_initialized','conversation_publication_revision')`)
				return err
			}))
			path := d.Path()
			require.NoError(t, d.Close())
			if mode == "interrupted-upgrade" {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				_, err := db.OpenWithProgress(ctx, path, config.ArchiveContentFull, func(progress db.OpenProgress) {
					// The schema transaction has committed, but conversation
					// initialization has not started.
					if progress.Detail == "Initializing full-text search" {
						cancel()
					}
				})
				require.ErrorIs(t, err, context.Canceled)
				reader, err := db.OpenReadOnly(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				page, err := conversationdb.New(reader).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
				require.ErrorIs(t, err, conversationdb.ErrConversationInitializationRequired, "an interrupted upgrade must not export an empty conversation index")
				assert.Empty(t, page.Checkpoint)
				_, err = conversationdb.New(reader).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{
					DatabaseID: "archive", SessionID: "archived", MessageID: "message", Revision: "1",
				})
				require.ErrorIs(t, err, conversationdb.ErrConversationInitializationRequired)
				require.NoError(t, reader.Close())
			}
			if mode != "orphan-copy" {
				var reopened *db.DB
				var err error
				if mode == "usage-upgrade" {
					reopened, err = db.OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
				} else {
					reopened, err = db.OpenIsolated(t.Context(), path)
				}
				require.NoError(t, err)
				d = New(reopened)
				t.Cleanup(func() { require.NoError(t, d.Close()) })
			} else {
				d = testDB(t)
				_, err := d.CopyOrphanedDataFrom(t.Context(), path)
				require.NoError(t, err)
			}
			page, err := conversationdb.New(d.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			if mode == "usage-upgrade" {
				require.Len(t, page.Changes, 3)
				for _, change := range page.Changes {
					assert.Equal(t, "archive_content_excluded", change.Gap, change.Type)
				}
				return
			}
			require.Len(t, page.Changes, 1)
			ref := page.Changes[0]
			assert.False(t, ref.Deleted)
			assert.Empty(t, ref.Gap)
			body, err := conversationdb.New(d.DB).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: ref.SessionID, MessageID: ref.MessageID, Revision: ref.Revision})
			require.NoError(t, err)
			require.NotNil(t, body.Text)
			assert.Equal(t, "A conversation retained in the database.", *body.Text)
		})
	}
}

func TestConversationExportColdCopyKeepsSessionEvidence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	source.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "usage", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, source.InsertMessages(ctx, []db.Message{{SessionID: "usage", Role: "assistant", Content: "Not retained"}}))
	require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "gone", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, source.DeleteSession(ctx, "gone"))
	destination := testDB(t)
	require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
	_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	// Neither archive has projected messages, yet the first export of the
	// rebuild carries the source's policy gap and hard deletion.
	rows, active := coretest.ConversationProjectionState(t, destination.DB)
	assert.Zero(t, rows)
	assert.False(t, active)
	copied, err := conversationdb.New(destination.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	bySession := map[string]db.ConversationChange{}
	for _, change := range copied.Changes {
		if change.Type == "session" {
			bySession[change.SessionID] = change
		}
	}
	assert.Equal(t, "archive_content_excluded", bySession["usage"].Gap)
	assert.True(t, bySession["gone"].Deleted)
}

func TestConversationExportCopyRejectsMismatchedState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "orphan", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, source.InsertMessages(ctx, []db.Message{{SessionID: "orphan", Role: "assistant", Content: "Reply", SourceUUID: "one"}}))
	_, err := conversationdb.New(source.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	// Without the source's identity the destination stays cold, and copying
	// active rows into it would publish them without their stored messages.
	destination := testDB(t)
	_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.ErrorContains(t, err, "conversation export state differs")
	session, err := destination.GetSession(ctx, "orphan")
	require.NoError(t, err)
	assert.Nil(t, session, "a rejected copy leaves the destination unchanged")
}

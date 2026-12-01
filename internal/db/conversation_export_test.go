package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
)

func TestConversationExportUsesStoredMessagesForEveryAgent(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "gemini", "opencode", "other-agent"} {
		t.Run(agent, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: agent}))
			require.NoError(t, d.InsertMessages(t.Context(), []Message{
				{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Check the saved conversation.", SourceUUID: "user-one"},
				{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "The saved reply.", ThinkingText: "Separate reasoning", SourceUUID: "reply-one"},
				{SessionID: "chat", Ordinal: 2, Role: "user", Content: "Internal instructions", IsSystem: true},
				{SessionID: "chat", Ordinal: 3, Role: "tool", Content: "Tool output"},
			}))
			changes, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, changes.Changes, 2)
			var text []string
			for _, change := range changes.Changes {
				body, err := d.GetConversationMessage(t.Context(), ConversationMessageOptions{
					DatabaseID: changes.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision,
				})
				require.NoError(t, err)
				require.NotNil(t, body.Text)
				text = append(text, *body.Text)
			}
			assert.Equal(t, []string{"Check the saved conversation.", "The saved reply."}, text)
		})
	}
}

func TestConversationExportFreshArchiveSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	d, err := OpenFreshIsolatedContext(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{
		SessionID: "chat", Role: "user", Content: "Check this code",
		SourceUUID: "user-one",
	}}))
	initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 1)
	change := initial.Changes[0]
	assert.Empty(t, change.Gap)
	body, err := d.GetConversationMessage(t.Context(), ConversationMessageOptions{
		DatabaseID: initial.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision,
	})
	require.NoError(t, err)
	require.NotNil(t, body.Text)
	assert.Equal(t, "Check this code", *body.Text)

	require.NoError(t, d.Close())
	reopened, err := OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	current, err := reopened.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, initial.Changes, current.Changes, "reopening must preserve identities without adding placeholder gaps")
	delta, err := reopened.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, delta.Changes)
}

func TestConversationExportUsageReopenRejectsStoredBodies(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts} {
		t.Run(string(policy), func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(policy)
			require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "gemini"}))
			require.NoError(t, d.InsertMessages(t.Context(), []Message{{
				SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
			}}))
			initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 1)
			original := initial.Changes[0]
			opts := ConversationMessageOptions{
				DatabaseID: initial.DatabaseID, SessionID: "chat", MessageID: original.MessageID, Revision: original.Revision,
			}
			body, err := d.GetConversationMessage(t.Context(), opts)
			require.NoError(t, err)
			require.NotNil(t, body.Text)
			assert.Equal(t, "Saved reply", *body.Text)
			require.NoError(t, d.Close())

			usage, err := OpenWithArchiveContent(t.Context(), d.Path(), config.ArchiveContentUsage)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, usage.Close()) })
			body, err = usage.GetConversationMessage(t.Context(), opts)
			require.ErrorIs(t, err, ErrArchiveContentExcluded)
			assert.Nil(t, body.Text)
			require.NoError(t, usage.Close())

			// Reopening does not rewrite normalized messages. If their text is
			// still stored, returning to the original policy makes it available.
			reopened, err := OpenWithArchiveContent(t.Context(), d.Path(), policy)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			body, err = reopened.GetConversationMessage(t.Context(), opts)
			require.NoError(t, err)
			require.NotNil(t, body.Text)
			assert.Equal(t, "Saved reply", *body.Text)
		})
	}
}

// A token-only rewrite must not resend prose, while a streamed text change
// must retain the source message's identity and publish the new body.
func TestConversationExportNativeMessageChanges(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question", SourceUUID: "user-one"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Partial", SourceUUID: "reply-one"},
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 2)
	answerID := initial.Changes[1].MessageID
	answer, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: initial.DatabaseID, SessionID: "chat", MessageID: answerID, Revision: initial.Changes[1].Revision})
	require.NoError(t, err)
	require.NotNil(t, answer.Text)
	assert.Equal(t, "Partial", *answer.Text)

	msgs[1].OutputTokens = 10
	msgs[1].HasOutputTokens = true
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
	quiet, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, quiet.Changes)

	msgs[1].Content = "Complete answer"
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
	delta, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: quiet.Checkpoint})
	require.NoError(t, err)
	require.Len(t, delta.Changes, 1)
	assert.Equal(t, answerID, delta.Changes[0].MessageID)
	answer, err = d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: delta.DatabaseID, SessionID: "chat", MessageID: answerID, Revision: delta.Changes[0].Revision})
	require.NoError(t, err)
	assert.Equal(t, "Complete answer", *answer.Text)
}

func TestConversationExportChunksPinBodyAndDatabase(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	msgs := []Message{{SessionID: "chat", Role: "assistant", Content: "a😀bcédef", SourceUUID: "reply"}}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 1)
	change := initial.Changes[0]
	opts := ConversationMessageOptions{DatabaseID: initial.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision, MaxBytes: 4}
	var joined string
	var joinedSb104 strings.Builder
	for {
		chunk, err := d.GetConversationMessage(ctx, opts)
		require.NoError(t, err)
		require.NotNil(t, chunk.Text)
		assert.LessOrEqual(t, len(*chunk.Text), 4)
		assert.Equal(t, change.Digest, chunk.Digest)
		assert.Equal(t, change.Project, chunk.Project)
		joinedSb104.WriteString(*chunk.Text)
		if chunk.NextOffset == chunk.TextBytes {
			break
		}
		require.Greater(t, chunk.NextOffset, opts.Offset)
		opts.Offset = chunk.NextOffset
	}
	joined += joinedSb104.String()
	assert.Equal(t, "a😀bcédef", joined)
	opts.Offset = 2
	_, err = d.GetConversationMessage(ctx, opts)
	require.Error(t, err)
	opts.Offset = 0
	opts.DatabaseID = "different-generation"
	_, err = d.GetConversationMessage(ctx, opts)
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	opts.DatabaseID = initial.DatabaseID
	msgs[0].Content = "new text"
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
	chunk, err := d.GetConversationMessage(ctx, opts)
	require.ErrorIs(t, err, ErrConversationRevisionChanged)
	assert.Nil(t, chunk.Text)
}

func TestConversationExportPaginationDefersConcurrentChanges(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	// More rows than one batched insert statement holds.
	msgs := make([]Message, 2*conversationRowsPerStmt+5)
	for i := range msgs {
		text := fmt.Sprintf("Message %d", i)
		msgs[i] = Message{SessionID: "chat", Ordinal: i, Role: "assistant", Content: text, SourceUUID: fmt.Sprintf("reply-%d", i)}
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 3})
	require.NoError(t, err)
	require.Len(t, page.Changes, 3)
	assert.Equal(t, []int{0, 1, 2}, []int{page.Changes[0].Ordinal, page.Changes[1].Ordinal, page.Changes[2].Ordinal})
	msgs[5].Content = "Revised"
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
	seen := []int{0, 1, 2}
	var previous int64 = 3
	for page.NextCursor != "" {
		page, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Cursor: page.NextCursor, Limit: 3})
		require.NoError(t, err)
		for _, change := range page.Changes {
			rev, err := strconv.ParseInt(change.Revision, 10, 64)
			require.NoError(t, err)
			assert.Greater(t, rev, previous)
			previous = rev
			seen = append(seen, change.Ordinal)
		}
	}
	var expected []int
	for i := range msgs {
		if i != 5 {
			expected = append(expected, i)
		}
	}
	assert.Equal(t, expected, seen)
	next, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: page.Checkpoint})
	require.NoError(t, err)
	require.Len(t, next.Changes, 1)
	assert.Equal(t, 5, next.Changes[0].Ordinal)
}

func TestConversationExportProjectChangeDoesNotReviseBodies(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 1)
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "new-project", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(ctx, export.ProjectIdentityObservation{SessionID: "chat", Project: "new-project", Machine: "local"}, "new-project"))
	changed, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	require.Len(t, changed.Changes, 1)
	assert.Equal(t, "session", changed.Changes[0].Type)
	assert.Empty(t, changed.Changes[0].MessageID)
	ref := initial.Changes[0]
	body, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: initial.DatabaseID, SessionID: "chat", MessageID: ref.MessageID, Revision: ref.Revision})
	require.NoError(t, err)
	assert.Equal(t, "new-project", body.Project.DisplayLabel)
	assert.Equal(t, ref.Digest, body.Digest)
	assert.Equal(t, ref.Revision, body.Revision)
}

func TestConversationExportResyncKeepsIdentityAndOrphans(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	for _, id := range []string{"chat", "orphan", "legacy"} {
		require.NoError(t, source.UpsertSession(t.Context(), Session{ID: id, Project: "sample", Machine: "local", Agent: "codex"}))
	}
	msgs := []Message{{SessionID: "chat", Role: "user", Content: "Question"}}
	require.NoError(t, source.InsertMessages(t.Context(), msgs))
	require.NoError(t, source.InsertMessages(t.Context(), []Message{{SessionID: "orphan", Role: "assistant", Content: "Retained", SourceUUID: "one"}}))
	require.NoError(t, source.InsertMessages(t.Context(), []Message{{SessionID: "legacy", Role: "assistant", Content: "Unproven"}}))
	initial, err := source.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 3)
	destination, err := Open(t.Context(), filepath.Join(t.TempDir(), "rebuilt.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, destination.Close()) })
	require.NoError(t, destination.CopyArchiveIdentityFrom(t.Context(), source.Path()))
	require.NoError(t, destination.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, destination.InsertMessages(t.Context(), msgs))
	_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	rebuilt, err := destination.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, initial.ArchiveID, rebuilt.ArchiveID)
	assert.NotEqual(t, initial.DatabaseID, rebuilt.DatabaseID)
	bySession := map[string]ConversationChange{}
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
		body, err := destination.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: rebuilt.DatabaseID, SessionID: session, MessageID: change.MessageID, Revision: change.Revision})
		require.NoError(t, err)
		require.NotNil(t, body.Text)
		assert.Equal(t, text, *body.Text)
	}
	_, err = destination.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
}

func TestConversationExportReadsTextFromArchivedMessage(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	// The database API stores content as given; export text is the sanitized form.
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Role: "assistant", Content: "Reply\x00 with\x01 noise", SourceUUID: "one"}}))
	page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
	ref := page.Changes[0]
	assert.Equal(t, int64(len("Reply with noise")), ref.TextBytes)
	body, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: "chat", MessageID: ref.MessageID, Revision: ref.Revision})
	require.NoError(t, err)
	require.NotNil(t, body.Text)
	assert.Equal(t, "Reply with noise", *body.Text)
	// Reading at the end with the largest budget returns an empty, non-nil chunk.
	end, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: "chat", MessageID: ref.MessageID, Revision: ref.Revision, Offset: ref.TextBytes, MaxBytes: math.MaxInt})
	require.NoError(t, err)
	require.NotNil(t, end.Text)
	assert.Empty(t, *end.Text)
	assert.Equal(t, ref.TextBytes, end.NextOffset)
	var stored sql.NullString
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT body FROM conversation_messages WHERE session_id='chat'`).Scan(&stored)
	}))
	assert.False(t, stored.Valid, "the projection must not keep a second copy of the text")
	// Text that no longer matches the published digest is not served under that revision.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET content='edited behind the projection' WHERE session_id='chat'`)
		return err
	}))
	_, err = d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: "chat", MessageID: ref.MessageID, Revision: ref.Revision})
	require.ErrorIs(t, err, ErrConversationRevisionChanged)
}

func TestConversationExportUpgradeRetiresStoredBodies(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question", SourceUUID: "one"}, {SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Reply", SourceUUID: "two"}}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 2)
	// Model an archive written before bodies left the projection.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE conversation_messages SET body=(SELECT content FROM messages m WHERE m.session_id=conversation_messages.session_id AND m.ordinal=conversation_messages.ordinal);
		 DROP TRIGGER conversation_messages_revise;
		 CREATE TRIGGER conversation_messages_update
		 AFTER UPDATE OF ordinal,role,timestamp,source_id,body,digest,text_bytes,gap,deleted,removed ON conversation_messages
		 WHEN OLD.body IS NOT NEW.body OR OLD.digest IS NOT NEW.digest
		 BEGIN
		  INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1')
		  ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(value AS INTEGER)+1 AS TEXT);
		  UPDATE conversation_messages SET revision=(SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision')
		  WHERE session_id=NEW.session_id AND message_id=NEW.message_id;
		 END`)
		return err
	}))
	path := d.Path()
	require.NoError(t, d.Close())
	d, err = OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	// An unchanged rewrite publishes nothing even though the stored bodies differ from NULL.
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	same, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, same.Changes)
	assert.Equal(t, initial.Checkpoint, same.Checkpoint)
	body, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: initial.DatabaseID, SessionID: "chat", MessageID: initial.Changes[1].MessageID, Revision: initial.Changes[1].Revision})
	require.NoError(t, err)
	require.NotNil(t, body.Text)
	assert.Equal(t, "Reply", *body.Text)
	// A real change publishes that one message and drops its stored copy.
	msgs[1].Content = "Revised"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	changed, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: same.Checkpoint})
	require.NoError(t, err)
	require.Len(t, changed.Changes, 1)
	assert.Equal(t, initial.Changes[1].MessageID, changed.Changes[0].MessageID)
	var stored int
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM conversation_messages WHERE session_id='chat' AND body IS NOT NULL`).Scan(&stored)
	}))
	assert.Equal(t, 1, stored, "only the untouched row keeps its legacy copy")
}

func TestConversationExportCopiedUsagePolicyDropsBody(t *testing.T) {
	// A rebuild takes its source's cold or active state before copying.
	for _, sourceExported := range []bool{false, true} {
		t.Run(fmt.Sprintf("sourceExported=%t", sourceExported), func(t *testing.T) {
			ctx := t.Context()
			source := testDB(t)
			require.NoError(t, source.UpsertSession(t.Context(), Session{ID: "orphan", Project: "sample", Machine: "local", Agent: "claude"}))
			require.NoError(t, source.InsertMessages(t.Context(), []Message{{SessionID: "orphan", Role: "assistant", Content: "Do not retain", SourceUUID: "one"}}))
			if sourceExported {
				_, err := source.ExportConversationChanges(ctx, ConversationExportOptions{})
				require.NoError(t, err)
			}
			destination := testDB(t)
			require.NoError(t, destination.CopyArchiveIdentityFrom(t.Context(), source.Path()))
			destination.SetArchiveContent(config.ArchiveContentUsage)
			_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			result, err := destination.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			messages := map[string]ConversationChange{}
			for _, change := range result.Changes {
				assert.Equal(t, "archive_content_excluded", change.Gap, "%s %s", change.Type, change.SessionID)
				if change.Type == "message" {
					messages[change.SessionID] = change
				}
			}
			require.Len(t, messages, 1)
			change := messages["orphan"]
			reader, err := OpenReadOnly(ctx, destination.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			body, err := reader.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: result.DatabaseID, SessionID: "orphan", MessageID: change.MessageID, Revision: change.Revision})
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
			require.NoError(t, source.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "opencode"}))
			require.NoError(t, source.InsertMessages(t.Context(), []Message{{
				SessionID: "chat", Role: "assistant", HasToolUse: true, Content: "Checking.\n[Bash]\n$ echo payload",
				ToolCalls: []ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"echo payload"}`}},
			}}))
			initial, err := source.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 1)
			if trashed {
				require.NoError(t, source.SoftDeleteSession(t.Context(), "chat"))
			}
			destination := testDB(t)
			require.NoError(t, destination.CopyArchiveIdentityFrom(t.Context(), source.Path()))
			destination.SetArchiveContent(config.ArchiveContentTranscripts)
			_, err = destination.CopyTrashedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			_, err = destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			if trashed {
				_, err = destination.RestoreSession(t.Context(), "chat")
				require.NoError(t, err)
			}
			changes, err := destination.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			messageCount := 0
			for _, change := range changes.Changes {
				if change.Type != "message" {
					continue
				}
				messageCount++
				assert.Equal(t, initial.Changes[0].MessageID, change.MessageID)
				body, err := destination.GetConversationMessage(t.Context(), ConversationMessageOptions{DatabaseID: changes.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision})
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
			insertSession(t, source, "chat", "sample")
			insertMessages(t, source, Message{SessionID: "chat", Role: "assistant", Content: "Before", SourceUUID: "reply"})
			initial, err := source.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 1)
			// A pre-sanitization archive can contain bytes that its copied
			// projection must no longer describe after resync cleans them.
			_, err = source.getWriter().Exec(t.Context(), `UPDATE messages SET content=?`, "After\x00cleanup")
			require.NoError(t, err)
			_, err = source.getWriter().Exec(t.Context(), fmt.Sprintf("PRAGMA user_version=%d", sanitizedSourceDataVersion-1))
			require.NoError(t, err)
			if trashed {
				require.NoError(t, source.SoftDeleteSession(t.Context(), "chat"))
			}
			path := source.Path()
			require.NoError(t, source.Close())
			destination := testDB(t)
			require.NoError(t, destination.CopyArchiveIdentityFrom(t.Context(), path))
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
			changes, err := destination.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			messageCount := 0
			for _, change := range changes.Changes {
				if change.Type != "message" {
					continue
				}
				messageCount++
				assert.Equal(t, initial.Changes[0].MessageID, change.MessageID)
				body, err := destination.GetConversationMessage(t.Context(), ConversationMessageOptions{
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
			require.NoError(t, source.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
			require.NoError(t, source.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "assistant", Content: "Unclassified transcript"}}))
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
			copied, err := destination.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, copied.Changes, 2)
			for _, change := range copied.Changes {
				assert.Equal(t, "archive_content_excluded", change.Gap, change.Type)
			}
		})
	}
}

func TestConversationExportFullRewriteClearsPolicyGap(t *testing.T) {
	for _, sourceID := range []string{"", "source-one"} {
		t.Run("source="+sourceID, func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(config.ArchiveContentUsage)
			require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
			msgs := []Message{{SessionID: "chat", Role: "assistant", Content: "", SourceUUID: sourceID}}
			require.NoError(t, d.InsertMessages(t.Context(), msgs))
			initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 2)
			message := initial.Changes[1]
			assert.Equal(t, "message", message.Type)
			assert.Equal(t, "archive_content_excluded", message.Gap)
			assert.Equal(t, "archive_content_excluded", initial.Changes[0].Gap)

			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
			quiet, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: initial.Checkpoint})
			require.NoError(t, err)
			assert.Empty(t, quiet.Changes, "an unchanged usage-only rewrite must not republish gaps")

			path := d.Path()
			require.NoError(t, d.Close())
			full, err := OpenIsolated(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, full.Close()) })
			require.NoError(t, full.ReplaceSessionMessages(t.Context(), "chat", msgs))
			updated, err := full.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: quiet.Checkpoint})
			require.NoError(t, err)
			require.Len(t, updated.Changes, 2)
			assert.Equal(t, message.MessageID, updated.Changes[0].MessageID)
			assert.Equal(t, "visible_text_unavailable", updated.Changes[0].Gap)
			assert.Equal(t, "session", updated.Changes[1].Type)
			assert.Empty(t, updated.Changes[1].Gap)
			body, err := full.GetConversationMessage(t.Context(), ConversationMessageOptions{
				DatabaseID: updated.DatabaseID, SessionID: "chat", MessageID: message.MessageID, Revision: updated.Changes[0].Revision,
			})
			require.NoError(t, err)
			assert.Nil(t, body.Text)
			assert.Equal(t, "visible_text_unavailable", body.Gap)

			require.NoError(t, full.ReplaceSessionMessages(t.Context(), "chat", msgs))
			quiet, err = full.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: updated.Checkpoint})
			require.NoError(t, err)
			assert.Empty(t, quiet.Changes)
		})
	}
}

func TestConversationExportUsageRewritePreservesPolicyGaps(t *testing.T) {
	for _, writer := range []string{"messages", "content", "batch", "atomic", "rebuild"} {
		t.Run(writer, func(t *testing.T) {
			d := testDB(t)
			session := Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}
			msgs := []Message{
				{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Keep this prompt", SourceUUID: "prompt-one"},
				{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Reply without source identity"},
				{SessionID: "chat", Ordinal: 2, Role: "user", Content: "Remove this prompt later", SourceUUID: "prompt-two"},
			}
			require.NoError(t, d.UpsertSession(t.Context(), session))
			require.NoError(t, d.InsertMessages(t.Context(), msgs))
			initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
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
				require.NoError(t, d.CopyArchiveIdentityFrom(t.Context(), source.Path()))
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
					require.NoError(t, d.ReplaceSessionContent(t.Context(), "chat", msgs, SessionSignalUpdate{}, nil))
				case "batch", "atomic":
					writes := []SessionBatchWrite{{Session: session, Messages: msgs, ReplaceMessages: true, DataVersion: CurrentDataVersion()}}
					var result SessionBatchResult
					if writer == "batch" {
						result, err = d.WriteSessionBatch(writes)
					} else {
						result, err = d.WriteSessionBatchAtomic(t.Context(), writes)
					}
					require.NoError(t, err)
					require.Equal(t, 1, result.WrittenSessions)
				}
			}
			page, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, page.Changes, 4, "three retained messages and the session coverage gap")
			reader, err := OpenReadOnly(t.Context(), d.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			for _, change := range page.Changes {
				assert.False(t, change.Deleted)
				assert.Equal(t, "archive_content_excluded", change.Gap)
				assert.Empty(t, change.Digest)
				assert.Zero(t, change.TextBytes)
				if change.Type == "message" {
					assert.Equal(t, ids[change.Ordinal], change.MessageID)
					body, err := reader.GetConversationMessage(t.Context(), ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision})
					require.NoError(t, err)
					assert.Nil(t, body.Text, "excluded text must be removed from storage")
				}
			}
			require.NoError(t, reader.Close())
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
			quiet, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: page.Checkpoint})
			require.NoError(t, err)
			assert.Empty(t, quiet.Changes, "repeated usage writes preserve IDs even without source identity")
			require.NoError(t, d.Close())
			full, err := Open(t.Context(), d.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, full.Close()) })
			require.NoError(t, full.ReplaceSessionMessages(t.Context(), "chat", msgs[:1]))
			restored, err := full.ExportConversationChanges(t.Context(), ConversationExportOptions{})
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

func TestConversationExportNoSourceIdentityIsExplicit(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question"}}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 1)
	assert.Equal(t, "identity_unavailable", initial.Changes[0].Gap)

	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
	quiet, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, quiet.Changes)

	msgs[0].Content = "Different question"
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
	delta, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: quiet.Checkpoint})
	require.NoError(t, err)
	require.Len(t, delta.Changes, 2)
	assert.True(t, delta.Changes[0].Deleted)
	assert.Equal(t, initial.Changes[0].MessageID, delta.Changes[0].MessageID)
	assert.Equal(t, "identity_ambiguous", delta.Changes[1].Gap)
	assert.NotEqual(t, initial.Changes[0].MessageID, delta.Changes[1].MessageID)
}

func TestConversationExportDeletionAndRestore(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 1)
	id := initial.Changes[0].MessageID
	require.NoError(t, d.SoftDeleteSession(t.Context(), "chat"))
	deleted, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	require.Len(t, deleted.Changes, 2)
	assert.True(t, deleted.Changes[0].Deleted)
	_, err = d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: deleted.DatabaseID, SessionID: "chat", MessageID: id, Revision: deleted.Changes[0].Revision})
	require.ErrorIs(t, err, ErrConversationRevisionChanged)
	_, err = d.RestoreSession(t.Context(), "chat")
	require.NoError(t, err)
	restored, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: deleted.Checkpoint})
	require.NoError(t, err)
	require.Len(t, restored.Changes, 2)
	assert.False(t, restored.Changes[0].Deleted)
	assert.Equal(t, id, restored.Changes[0].MessageID)
	body, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: restored.DatabaseID, SessionID: "chat", MessageID: id, Revision: restored.Changes[0].Revision})
	require.NoError(t, err)
	assert.Equal(t, "Question", *body.Text)
	require.NoError(t, d.DeleteSession(t.Context(), "chat"))
	purged, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: restored.Checkpoint})
	require.NoError(t, err)
	var removedMessage bool
	for _, change := range purged.Changes {
		if change.Type == "message" && change.MessageID == id {
			removedMessage = change.Deleted
		}
	}
	assert.True(t, removedMessage)
}

func TestConversationExportWriterLifecycle(t *testing.T) {
	for _, writer := range []string{"content", "batch", "atomic", "staged"} {
		t.Run(writer, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			session := Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude", MessageCount: 1}
			require.NoError(t, d.UpsertSession(t.Context(), session))
			write := func(msgs []Message) {
				t.Helper()
				switch writer {
				case "content":
					require.NoError(t, d.ReplaceSessionContent(t.Context(), "chat", msgs, SessionSignalUpdate{}, nil))
				case "batch", "atomic":
					writes := []SessionBatchWrite{{Session: session, Messages: msgs, ReplaceMessages: true, DataVersion: CurrentDataVersion()}}
					var result SessionBatchResult
					var err error
					if writer == "batch" {
						result, err = d.WriteSessionBatch(writes)
					} else {
						result, err = d.WriteSessionBatchAtomic(ctx, writes)
					}
					require.NoError(t, err)
					require.Equal(t, 1, result.WrittenSessions)
				case "staged":
					require.NoError(t, d.ReplaceSessionContentStaged(ctx, "chat", msgs, newScratchStagedResults(t), nil, nil))
				}
			}
			msgs := []Message{{SessionID: "chat", Role: "assistant", SourceUUID: "one"}}
			write(msgs)
			unknown, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, unknown.Changes, 1)
			assert.Equal(t, "visible_text_unavailable", unknown.Changes[0].Gap)
			// A rewrite supplies text that was absent from the stored message.
			msgs[0].Content = "Reply"
			write(msgs)
			proven, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: unknown.Checkpoint})
			require.NoError(t, err)
			require.Len(t, proven.Changes, 1)
			assert.Equal(t, unknown.Changes[0].MessageID, proven.Changes[0].MessageID)
			body, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: proven.DatabaseID, SessionID: "chat", MessageID: proven.Changes[0].MessageID, Revision: proven.Changes[0].Revision})
			require.NoError(t, err)
			require.NotNil(t, body.Text)
			assert.Equal(t, "Reply", *body.Text)
			write(msgs)
			quiet, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: proven.Checkpoint})
			require.NoError(t, err)
			assert.Empty(t, quiet.Changes)
			assert.Equal(t, proven.Checkpoint, quiet.Checkpoint)
		})
	}
}

func TestConversationExportArchivedRewritePreservesText(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "assistant", Content: "Reply", SourceUUID: "one"}}))
	initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	loaded, err := d.GetAllMessages(t.Context(), "chat")
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.Equal(t, "Reply", loaded[0].Content)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", loaded))
	quiet, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, quiet.Changes)
}

func TestConversationExportUsageOnlySessionGap(t *testing.T) {
	d := testDB(t)
	d.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, d.RenameSession(t.Context(), "missing", new("Name")))
	require.NoError(t, d.RefreshSessionName(t.Context(), "missing", new("Name")))
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude", MessageCount: 1, UserMessageCount: 1}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	page, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 1)
	assert.Equal(t, "session", page.Changes[0].Type)
	assert.Equal(t, "archive_content_excluded", page.Changes[0].Gap)
	assert.Empty(t, page.Changes[0].Digest)
	assert.Zero(t, page.Changes[0].TextBytes)
	rows, err := d.GetAllMessages(t.Context(), "chat")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, isUsageReplyBoundary(rows[0]))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	quiet, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: page.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, quiet.Changes)
	assert.Equal(t, page.Checkpoint, quiet.Checkpoint)
	require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(t.Context(), export.ProjectIdentityObservation{SessionID: "chat", Project: "remapped", Machine: "local"}, "remapped"))
	remapped, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: quiet.Checkpoint})
	require.NoError(t, err)
	require.Len(t, remapped.Changes, 1)
	assert.Equal(t, "session", remapped.Changes[0].Type)
	assert.Equal(t, "archive_content_excluded", remapped.Changes[0].Gap)
	assert.Equal(t, "remapped", remapped.Changes[0].Project.DisplayLabel)
	// A new full-content handle can reparse the source; the old handle cannot
	// loosen its own policy. Newly proven content clears the old coverage gap.
	path := d.Path()
	require.NoError(t, d.Close())
	full, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, full.Close()) })
	require.NoError(t, full.ReplaceSessionMessages(t.Context(), "chat", []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	reparsed, err := full.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: remapped.Checkpoint})
	require.NoError(t, err)
	require.Len(t, reparsed.Changes, 2)
	for _, change := range reparsed.Changes {
		assert.Empty(t, change.Gap)
	}
}

func TestConversationExportNativeRemovalAndReturn(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question", SourceUUID: "one"}, {SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Reply", SourceUUID: "two"}}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 2)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs[:1]))
	deleted, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	require.Len(t, deleted.Changes, 1)
	assert.Equal(t, initial.Changes[1].MessageID, deleted.Changes[0].MessageID)
	assert.True(t, deleted.Changes[0].Deleted)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs))
	restored, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: deleted.Checkpoint})
	require.NoError(t, err)
	require.Len(t, restored.Changes, 1)
	assert.Equal(t, initial.Changes[1].MessageID, restored.Changes[0].MessageID)
	assert.False(t, restored.Changes[0].Deleted)
	assert.Empty(t, restored.Changes[0].Gap)
	// A session left with only tombstones still restores its native IDs on append.
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", nil))
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	returned, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: restored.Checkpoint})
	require.NoError(t, err)
	require.Len(t, returned.Changes, 2)
	for i, change := range returned.Changes {
		assert.Equal(t, initial.Changes[i].MessageID, change.MessageID)
		assert.False(t, change.Deleted)
		assert.Empty(t, change.Gap)
	}
}

func TestConversationExportReplacesUnconditionalInsertTrigger(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	// Model a database whose insert trigger predates reserved revisions.
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DROP TRIGGER conversation_messages_revision;
		 CREATE TRIGGER conversation_messages_insert AFTER INSERT ON conversation_messages
		 BEGIN
		  INSERT INTO archive_metadata(key,value) VALUES ('conversation_publication_revision','1')
		  ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(value AS INTEGER)+1 AS TEXT);
		  UPDATE conversation_messages SET revision=(SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision')
		  WHERE session_id=NEW.session_id AND message_id=NEW.message_id;
		 END`)
		return err
	}))
	path := d.Path()
	require.NoError(t, d.Close())
	d, err = OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	var triggers []string
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(t.Context(), `SELECT name FROM sqlite_master WHERE type='trigger' AND name LIKE 'conversation_messages_%' ORDER BY name`)
		if err != nil {
			return err
		}
		triggers, err = scanStrings(rows)
		return err
	}))
	assert.Equal(t, []string{"conversation_messages_revise", "conversation_messages_revision"}, triggers)
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "later", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{
		{SessionID: "later", Ordinal: 0, Role: "user", Content: "First", SourceUUID: "a"},
		{SessionID: "later", Ordinal: 1, Role: "assistant", Content: "Second", SourceUUID: "b"},
	}))
	page, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	require.Len(t, page.Changes, 2)
	first, err := strconv.ParseInt(initial.Changes[0].Revision, 10, 64)
	require.NoError(t, err)
	for i, change := range page.Changes {
		assert.Equal(t, strconv.FormatInt(first+int64(i)+1, 10), change.Revision)
	}
	// An append to an existing session still takes its revision from the trigger.
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Answer", SourceUUID: "two"}}))
	appended, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: page.Checkpoint})
	require.NoError(t, err)
	require.Len(t, appended.Changes, 1)
	assert.Equal(t, strconv.FormatInt(first+3, 10), appended.Changes[0].Revision)
}

func TestConversationExportInitializationBatchesAcrossSessions(t *testing.T) {
	d := testDB(t)
	var msgs []Message
	for _, session := range []string{"long", "short"} {
		require.NoError(t, d.UpsertSession(t.Context(), Session{ID: session, Project: "sample", Machine: "local", Agent: "claude"}))
		count := 2
		if session == "long" {
			count = conversationRowsPerStmt + 3
		}
		for i := range count {
			msgs = append(msgs, Message{SessionID: session, Ordinal: i, Role: "assistant", Content: fmt.Sprintf("%s %d", session, i), SourceUUID: fmt.Sprintf("%s-%d", session, i)})
		}
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM conversation_messages; DELETE FROM archive_metadata WHERE key IN ('conversation_export_initialized','conversation_publication_revision')`)
		return err
	}))
	path := d.Path()
	require.NoError(t, d.Close())
	d, err := OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	seen := map[string]bool{}
	var last int64
	page, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Limit: 7})
	require.NoError(t, err)
	for {
		for _, change := range page.Changes {
			rev, err := strconv.ParseInt(change.Revision, 10, 64)
			require.NoError(t, err)
			assert.Greater(t, rev, last)
			last = rev
			seen[change.SessionID+"/"+change.MessageID] = true
		}
		if page.NextCursor == "" {
			break
		}
		page, err = d.ExportConversationChanges(t.Context(), ConversationExportOptions{Cursor: page.NextCursor, Limit: 7})
		require.NoError(t, err)
	}
	assert.Len(t, seen, len(msgs))
	var counter int64
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision'`).Scan(&counter)
	}))
	assert.Equal(t, last, counter)
}

func TestConversationExportResyncRetainsHardDeletion(t *testing.T) {
	// A message deleted before its archive ever exported was never published,
	// so only an active archive carries its tombstone into the rebuild.
	for _, exported := range []bool{false, true} {
		t.Run(fmt.Sprintf("exported=%t", exported), func(t *testing.T) {
			source := testDB(t)
			for _, id := range []string{"chat", "empty"} {
				require.NoError(t, source.UpsertSession(t.Context(), Session{ID: id, Project: "sample", Machine: "local", Agent: "claude"}))
			}
			require.NoError(t, source.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "assistant", Content: "Reply", SourceUUID: "one"}}))
			if exported {
				_, err := source.ExportConversationChanges(t.Context(), ConversationExportOptions{})
				require.NoError(t, err)
			}
			require.NoError(t, source.DeleteSession(t.Context(), "chat"))
			require.NoError(t, source.DeleteSession(t.Context(), "empty"))
			destination := testDB(t)
			require.NoError(t, destination.CopyArchiveIdentityFrom(t.Context(), source.Path()))
			_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
			require.NoError(t, err)
			changes, err := destination.ExportConversationChanges(t.Context(), ConversationExportOptions{})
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
				require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "empty", Project: "sample", Machine: "local", Agent: "gemini"}))
			}
			require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "archived", Project: "sample", Machine: "local", Agent: "gemini"}))
			require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "archived", Role: "assistant", Content: "A conversation retained in the database.", SourceUUID: "reply-one"}}))
			// Model an archive created before conversation-export tables existed.
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				rows, err := tx.QueryContext(t.Context(), `SELECT name FROM sqlite_master WHERE type='trigger' AND name LIKE 'conversation_%'`)
				if err != nil {
					return err
				}
				names, err := scanStrings(rows)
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
				_, err := OpenWithProgress(ctx, path, config.ArchiveContentFull, func(progress OpenProgress) {
					// The schema transaction has committed, but conversation
					// initialization has not started.
					if progress.Detail == "Initializing full-text search" {
						cancel()
					}
				})
				require.ErrorIs(t, err, context.Canceled)
				reader, err := OpenReadOnly(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				page, err := reader.ExportConversationChanges(t.Context(), ConversationExportOptions{})
				require.ErrorIs(t, err, ErrConversationInitializationRequired, "an interrupted upgrade must not export an empty conversation index")
				assert.Empty(t, page.Checkpoint)
				_, err = reader.GetConversationMessage(t.Context(), ConversationMessageOptions{
					DatabaseID: "archive", SessionID: "archived", MessageID: "message", Revision: "1",
				})
				require.ErrorIs(t, err, ErrConversationInitializationRequired)
				require.NoError(t, reader.Close())
			}
			if mode != "orphan-copy" {
				var err error
				if mode == "usage-upgrade" {
					d, err = OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
				} else {
					d, err = OpenIsolated(t.Context(), path)
				}
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, d.Close()) })
			} else {
				d = testDB(t)
				_, err := d.CopyOrphanedDataFrom(t.Context(), path)
				require.NoError(t, err)
			}
			page, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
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
			body, err := d.GetConversationMessage(t.Context(), ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: ref.SessionID, MessageID: ref.MessageID, Revision: ref.Revision})
			require.NoError(t, err)
			require.NotNil(t, body.Text)
			assert.Equal(t, "A conversation retained in the database.", *body.Text)
		})
	}
}

func conversationProjectionState(t *testing.T, d *DB) (rows int, active bool) {
	t.Helper()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_messages`).Scan(&rows); err != nil {
			return err
		}
		return tx.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key='conversation_export_initialized')`).Scan(&active)
	}))
	return rows, active
}

func TestConversationProjectionPublishesAndResumesBatches(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for i := 0; i <= conversationExportBatchSize; i++ {
		id := fmt.Sprintf("session-%03d", i)
		require.NoError(t, d.UpsertSession(ctx, Session{ID: id, Project: "sample", Machine: "local", Agent: "claude", StartedAt: new(string("2024-01-01T00:00:00Z"))}))
		require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: id, Role: "user", Content: id}}))
	}
	tx, err := d.getWriter().BeginTx(ctx, nil)
	require.NoError(t, err)
	done, _, err := initializeConversationExportBatchTx(ctx, tx, false)
	require.NoError(t, err)
	require.False(t, done)
	require.NoError(t, tx.Commit())
	rebuilt := testDB(t)
	require.NoError(t, rebuilt.CopyArchiveIdentityFrom(ctx, d.Path()))
	rebuildPending, err := rebuilt.ConversationExportPending(ctx)
	require.NoError(t, err)
	require.True(t, rebuildPending)

	reader, err := OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	first, err := reader.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, first.Changes, conversationExportBatchSize)
	err = reader.ExportConversationSession(ctx, ConversationSessionOptions{SessionID: "session-000"}, func(any) error { return nil })
	require.ErrorIs(t, err, ErrConversationInitializationRequired)
	_, err = d.getWriter().ExecContext(ctx, `CREATE TRIGGER projection_failure BEFORE INSERT ON conversation_messages BEGIN SELECT RAISE(ABORT, 'projection failure'); END`)
	require.NoError(t, err)
	_, err = d.EnsureConversationExportInitialized(ctx)
	require.ErrorContains(t, err, "projection failure")
	stillPending, err := d.ConversationExportPending(ctx)
	require.NoError(t, err)
	require.True(t, stillPending)
	d.conversationInitMu.Lock()
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET project=project WHERE id='session-000'`)
		return err
	}))
	changed, err := d.ContinueConversationExportInitialization(ctx)
	d.conversationInitMu.Unlock()
	require.NoError(t, err)
	require.False(t, changed, "a reader should not wait for an initializer holding the writer")
	_, err = d.getWriter().ExecContext(ctx, `DROP TRIGGER projection_failure`)
	require.NoError(t, err)
	_, err = d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	next, err := reader.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: first.Checkpoint})
	require.NoError(t, err)
	require.Len(t, next.Changes, 1)
	assert.Equal(t, "session-000", next.Changes[0].SessionID)
	again, err := reader.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, first.Changes[0].MessageID, again.Changes[0].MessageID)
}

func TestConversationExportStaysColdUntilFirstExport(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question", SourceUUID: "one"}}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	msgs = append(msgs, Message{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Reply", SourceUUID: "two"})
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	require.NoError(t, d.SoftDeleteSession(ctx, "chat"))
	_, err := d.RestoreSession(ctx, "chat")
	require.NoError(t, err)
	rows, active := conversationProjectionState(t, d)
	assert.Zero(t, rows, "writes before the first export project nothing")
	assert.False(t, active)

	// A read-only handle cannot build the projection and says so.
	reader, err := OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	_, err = reader.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.ErrorIs(t, err, ErrConversationInitializationRequired)
	require.NoError(t, reader.Close())

	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	rows, active = conversationProjectionState(t, d)
	assert.Equal(t, 2, rows)
	assert.True(t, active)
	// Session records stay transactional, so the restore is already published.
	var messages []ConversationChange
	for _, change := range initial.Changes {
		if change.Type != "message" {
			continue
		}
		messages = append(messages, change)
		body, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: initial.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision})
		require.NoError(t, err)
		require.NotNil(t, body.Text)
		assert.Equal(t, msgs[change.Ordinal].Content, *body.Text)
	}
	require.Len(t, messages, 2)

	// Once active, writes publish through the projection as before.
	msgs[1].Content = "Revised"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	delta, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	require.Len(t, delta.Changes, 1)
	assert.Equal(t, messages[1].MessageID, delta.Changes[0].MessageID)
	assert.NotEqual(t, messages[1].Revision, delta.Changes[0].Revision)
}

func TestConversationExportActiveArchiveExportsWhileWriterClosed(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	// A rebuild closes the writer; reads of the active projection continue.
	require.NoError(t, d.CloseWriter())
	current, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, d.ReopenWriter())
	require.NoError(t, err)
	assert.Empty(t, current.Changes)
}

func TestConversationExportColdCopyKeepsSessionEvidence(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	source.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "usage", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, source.InsertMessages(ctx, []Message{{SessionID: "usage", Role: "assistant", Content: "Not retained"}}))
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "gone", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, source.DeleteSession(ctx, "gone"))
	destination := testDB(t)
	require.NoError(t, destination.CopyArchiveIdentityFrom(t.Context(), source.Path()))
	_, err := destination.CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	// Neither archive has projected messages, yet the first export of the
	// rebuild carries the source's policy gap and hard deletion.
	rows, active := conversationProjectionState(t, destination)
	assert.Zero(t, rows)
	assert.False(t, active)
	copied, err := destination.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	bySession := map[string]ConversationChange{}
	for _, change := range copied.Changes {
		if change.Type == "session" {
			bySession[change.SessionID] = change
		}
	}
	assert.Equal(t, "archive_content_excluded", bySession["usage"].Gap)
	assert.True(t, bySession["gone"].Deleted)
}

func TestConversationExportCopyRejectsMismatchedState(t *testing.T) {
	ctx := t.Context()
	source := testDB(t)
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "orphan", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, source.InsertMessages(ctx, []Message{{SessionID: "orphan", Role: "assistant", Content: "Reply", SourceUUID: "one"}}))
	_, err := source.ExportConversationChanges(ctx, ConversationExportOptions{})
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

func TestConversationExportReopenKeepsColdArchiveCold(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	path := d.Path()
	require.NoError(t, d.Close())
	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	rows, active := conversationProjectionState(t, d)
	assert.Zero(t, rows, "opening an archive does not build the projection")
	assert.False(t, active)
}

func TestConversationExportFailedWritePublishesNothing(t *testing.T) {
	d := testDB(t)
	before, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	// Projection happens before the physical insert; the absent session makes
	// that insert fail its foreign key and must roll back the projection too.
	err = d.InsertMessages(t.Context(), []Message{{SessionID: "absent", Role: "user", Content: "Question", SourceUUID: "one"}})
	require.Error(t, err)
	after, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: before.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, after.Changes)
	assert.Equal(t, before.Checkpoint, after.Checkpoint)
}

func TestConversationExportProjectSnapshotDuringTrash(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{SessionID: "chat", Role: "assistant", Content: "Reply", SourceUUID: "one"}}))
	require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(ctx, export.ProjectIdentityObservation{SessionID: "chat", Project: "remapped", Machine: "local"}, "remapped"))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	// Project evidence recorded before the first export is part of that
	// export's current state rather than a separate session change.
	require.Len(t, initial.Changes, 1)
	messageID := initial.Changes[0].MessageID
	require.NoError(t, d.SoftDeleteSession(t.Context(), "chat"))
	require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(ctx, export.ProjectIdentityObservation{SessionID: "chat", Project: "backfilled", Machine: "local"}, "backfilled"))
	trashed, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, trashed.Changes, 2)
	for _, change := range trashed.Changes {
		assert.True(t, change.Deleted)
	}
	_, err = d.RestoreSession(t.Context(), "chat")
	require.NoError(t, err)
	restored, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: trashed.Checkpoint})
	require.NoError(t, err)
	require.Len(t, restored.Changes, 2)
	var message ConversationChange
	for _, change := range restored.Changes {
		assert.False(t, change.Deleted)
		assert.Equal(t, "backfilled", change.Project.DisplayLabel)
		if change.Type == "message" {
			message = change
		}
	}
	assert.Equal(t, messageID, message.MessageID)
	body, err := d.GetConversationMessage(ctx, ConversationMessageOptions{DatabaseID: restored.DatabaseID, SessionID: "chat", MessageID: message.MessageID, Revision: message.Revision})
	require.NoError(t, err)
	require.NotNil(t, body.Text)
	assert.Equal(t, "Reply", *body.Text)
}

func TestConversationExportDuplicateSourceIdentityRemainsAmbiguous(t *testing.T) {
	d := testDB(t)
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "assistant", Content: "First", SourceUUID: "duplicate"}, {SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Second", SourceUUID: "duplicate"}}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	initial, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, initial.Changes, 2)
	for _, change := range initial.Changes {
		assert.Equal(t, "identity_ambiguous", change.Gap)
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "chat", msgs[1:]))
	removed, err := d.ExportConversationChanges(t.Context(), ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	require.Len(t, removed.Changes, 3)
	assert.True(t, removed.Changes[0].Deleted)
	assert.True(t, removed.Changes[1].Deleted)
	assert.Equal(t, "identity_ambiguous", removed.Changes[2].Gap)
	assert.NotEqual(t, initial.Changes[0].MessageID, removed.Changes[2].MessageID)
	assert.NotEqual(t, initial.Changes[1].MessageID, removed.Changes[2].MessageID)
}

func BenchmarkConversationExport(b *testing.B) {
	for _, count := range []int{100, 10000} {
		b.Run(fmt.Sprintf("messages_%d", count), func(b *testing.B) {
			d := testDB(b)
			require.NoError(b, d.UpsertSession(b.Context(), Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
			text := strings.Repeat("sample prose ", 6000)
			msgs := make([]Message, count)
			for i := range msgs {
				msgs[i] = Message{SessionID: "chat", Ordinal: i, Role: "assistant", Content: "sample", SourceUUID: fmt.Sprintf("one-%d", i)}
			}
			msgs[0].Content = text
			require.NoError(b, d.InsertMessages(b.Context(), msgs))
			page, err := d.ExportConversationChanges(b.Context(), ConversationExportOptions{})
			require.NoError(b, err)
			target := page.Changes[0]
			for page.NextCursor != "" {
				page, err = d.ExportConversationChanges(b.Context(), ConversationExportOptions{Cursor: page.NextCursor})
				require.NoError(b, err)
			}
			b.Run("empty_poll", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					got, err := d.ExportConversationChanges(b.Context(), ConversationExportOptions{Checkpoint: page.Checkpoint})
					require.NoError(b, err)
					assert.Empty(b, got.Changes)
					assert.Equal(b, page.Checkpoint, got.Checkpoint)
				}
			})
			b.Run("body_64KiB", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					got, err := d.GetConversationMessage(b.Context(), ConversationMessageOptions{DatabaseID: page.DatabaseID, SessionID: "chat", MessageID: target.MessageID, Revision: target.Revision})
					require.NoError(b, err)
					require.NotNil(b, got.Text)
					assert.Len(b, *got.Text, 64<<10)
				}
			})
			msgs[count-1].Content = "changed"
			require.NoError(b, d.ReplaceSessionMessages(b.Context(), "chat", msgs))
			b.Run("one_changed_message", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					got, err := d.ExportConversationChanges(b.Context(), ConversationExportOptions{Checkpoint: page.Checkpoint})
					require.NoError(b, err)
					require.Len(b, got.Changes, 1)
					assert.Equal(b, count-1, got.Changes[0].Ordinal)
				}
			})
		})
	}
}

// replacingConversationWrites are the writers that replace a whole session.
var replacingConversationWrites = map[string]func(*testing.T, *DB, []Message) error{
	"ReplaceSessionMessages": func(t *testing.T, d *DB, msgs []Message) error {
		t.Helper()
		return d.ReplaceSessionMessages(t.Context(), "chat", msgs)
	},
	"ReplaceSessionContent": func(t *testing.T, d *DB, msgs []Message) error {
		t.Helper()
		return d.ReplaceSessionContent(t.Context(), "chat", msgs, SessionSignalUpdate{}, nil)
	},
	"WriteSessionBatch": func(t *testing.T, d *DB, msgs []Message) error {
		t.Helper()
		session := Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}
		result, err := d.WriteSessionBatch([]SessionBatchWrite{{Session: session, Messages: msgs, ReplaceMessages: true, DataVersion: CurrentDataVersion()}})
		if err != nil {
			return err
		}
		return errors.Join(result.Errors...)
	},
	"WriteSessionIncremental": func(t *testing.T, d *DB, msgs []Message) error {
		t.Helper()
		from := 0
		_, err := d.WriteSessionIncremental(t.Context(), "chat", msgs, IncrementalSessionUpdate{ReplaceFromOrdinal: &from})
		return err
	},
	"ReplaceSessionContentStaged": func(t *testing.T, d *DB, msgs []Message) error {
		t.Helper()
		// Staged writers keep tool results outside the messages.
		staged := newScratchStagedResults(t)
		for _, m := range msgs {
			for _, call := range m.ToolCalls {
				staged.AddEvent(t, call.ToolUseID, "listing")
			}
		}
		return d.ReplaceSessionContentStaged(t.Context(), "chat", msgs, staged, nil, nil)
	},
}

func TestConversationExportGainedSourceIDWithOtherChanges(t *testing.T) {
	for name, write := range replacingConversationWrites {
		for _, scenario := range []string{"append", "earlier edit"} {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				d := testDB(t)
				ctx := t.Context()
				require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
				msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question"}, {SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Answer"}}
				require.NoError(t, d.InsertMessages(ctx, msgs))
				initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
				require.NoError(t, err)
				var answer ConversationChange
				for _, change := range initial.Changes {
					if change.Ordinal == 1 && !change.Deleted {
						answer = change
					}
				}
				require.NotEmpty(t, answer.MessageID)
				msgs[1].SourceUUID = "source-1"
				if scenario == "earlier edit" {
					msgs[0].Content = "Edited question"
				} else {
					msgs = append(msgs, Message{SessionID: "chat", Ordinal: 2, Role: "user", Content: "Next"})
				}
				require.NoError(t, write(t, d, msgs))
				next, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
				require.NoError(t, err)
				var updated ConversationChange
				for _, change := range next.Changes {
					if change.Ordinal == 1 && !change.Deleted {
						updated = change
					}
				}
				require.NotEmpty(t, updated.MessageID)
				assert.Equal(t, answer.MessageID, updated.MessageID)
				assert.Empty(t, updated.Gap)
			})
		}
	}
}

func BenchmarkScopedConversationProjection(b *testing.B) {
	b.ReportAllocs()
	d := testDB(b)
	require.NoError(b, d.Update(b.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(b.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<90000)
			INSERT INTO sessions(id,project,machine,agent) SELECT printf('session-%06d',i),'project-a','local',CASE WHEN i%2=0 THEN 'claude' ELSE 'codex' END FROM n`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(b.Context(), `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<19)
			INSERT INTO messages(session_id,ordinal,role,content,source_uuid)
			SELECT id,i,CASE WHEN i%2=0 THEN 'user' ELSE 'assistant' END,
			CASE WHEN i%5=0 THEN printf('%0500d',i) ELSE 'sample message' END,printf('message-%d',i)
			FROM sessions CROSS JOIN n WHERE i < 2 + (CAST(substr(id,9) AS INTEGER) % 19)`)
		return err
	}))
	b.ResetTimer()
	for b.Loop() {
		start := time.Now()
		initialized, err := d.ContinueConversationExportInitialization(b.Context())
		require.NoError(b, err)
		require.True(b, initialized)
		reader, err := OpenReadOnly(b.Context(), d.Path())
		require.NoError(b, err)
		_, err = reader.ExportConversationChanges(b.Context(), ConversationExportOptions{Limit: 1})
		require.NoError(b, err)
		b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "cold-export-ms")
		_, err = d.EnsureConversationExportInitialized(b.Context())
		require.NoError(b, err)
		b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "full-projection-ms")
		start = time.Now()
		_, err = reader.ExportConversationChanges(b.Context(), ConversationExportOptions{Limit: 1})
		require.NoError(b, err)
		b.ReportMetric(float64(time.Since(start).Microseconds())/1000, "warm-export-ms")
		require.NoError(b, reader.Close())
	}
}

// A full-session write keeps the IDs of rows below the first ordinal its diff
// writes, so growing a session without native source IDs leaves no tombstones
// for messages before the first one that changed.
func TestConversationExportDiffedReplaceKeepsUnchangedIDs(t *testing.T) {
	for name, write := range replacingConversationWrites {
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
			msgs := []Message{
				{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First question"},
				{
					SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "First answer", HasToolUse: true,
					ToolCalls: []ToolCall{{ToolName: "Bash", Category: "Bash", ToolUseID: "call-1", InputJSON: `{"command":"ls"}`}},
				},
				{SessionID: "chat", Ordinal: 2, Role: "user", Content: "Second question"},
				{SessionID: "chat", Ordinal: 3, Role: "assistant", Content: "Second ans"},
			}
			require.NoError(t, d.InsertMessages(ctx, msgs))
			initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			require.Len(t, initial.Changes, 4)
			ids := map[int]string{}
			for _, change := range initial.Changes {
				ids[change.Ordinal] = change.MessageID
			}

			// A pure append keeps every stored row.
			msgs = append(msgs, Message{SessionID: "chat", Ordinal: 4, Role: "user", Content: "Third question"})
			require.NoError(t, write(t, d, msgs))
			appended, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
			require.NoError(t, err)
			require.Len(t, appended.Changes, 1)
			assert.Equal(t, 4, appended.Changes[0].Ordinal)
			assert.False(t, appended.Changes[0].Deleted)
			assert.Equal(t, "identity_unavailable", appended.Changes[0].Gap)
			ids[4] = appended.Changes[0].MessageID

			// Completing a reply and appending replaces only the completed row.
			msgs[3].Content = "Second answer, completed"
			msgs = append(msgs, Message{SessionID: "chat", Ordinal: 5, Role: "assistant", Content: "Third answer"})
			require.NoError(t, write(t, d, msgs))
			grown, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: appended.Checkpoint})
			require.NoError(t, err)
			var removed, created []int
			for _, change := range grown.Changes {
				if change.Deleted {
					removed = append(removed, change.Ordinal)
					continue
				}
				created = append(created, change.Ordinal)
				assert.NotEqual(t, ids[change.Ordinal], change.MessageID)
			}
			assert.Equal(t, []int{3}, removed)
			assert.ElementsMatch(t, []int{3, 5}, created)
		})
	}
}

// Unchanged positions retain their IDs across replacements.
func TestConversationExportUnchangedPositionsAcrossWriters(t *testing.T) {
	cases := map[string]struct {
		stored, next  []string
		deleted, live []int
	}{
		"drops an identical message":    {stored: []string{"Retry", "Retry", "Retry", "Retry"}, next: []string{"Retry", "Retry", "Retry"}, deleted: []int{3}},
		"rewrites most stored messages": {stored: []string{"Retry", "Old", "Retry"}, next: []string{"Retry", "Retry", "New"}, deleted: []int{1, 2}, live: []int{1, 2}},
		"edits before repeated replies": {stored: []string{"Question", "Retry", "Retry"}, next: []string{"Changed question", "Retry", "Retry", "Retry"}, deleted: []int{0}, live: []int{0, 3}},
	}
	messages := func(texts []string) []Message {
		msgs := make([]Message, len(texts))
		for i, text := range texts {
			msgs[i] = Message{SessionID: "chat", Ordinal: i, Role: "user", Content: text}
		}
		return msgs
	}
	for caseName, tc := range cases {
		for name, write := range replacingConversationWrites {
			t.Run(caseName+"/"+name, func(t *testing.T) {
				d := testDB(t)
				ctx := t.Context()
				require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
				require.NoError(t, d.InsertMessages(ctx, messages(tc.stored)))
				initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
				require.NoError(t, err)
				require.Len(t, initial.Changes, len(tc.stored))
				oldIDs := map[string]bool{}
				for _, change := range initial.Changes {
					oldIDs[change.MessageID] = true
				}

				require.NoError(t, write(t, d, messages(tc.next)))
				next, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
				require.NoError(t, err)
				var deleted, live []int
				for _, change := range next.Changes {
					if change.Deleted {
						deleted = append(deleted, change.Ordinal)
						continue
					}
					live = append(live, change.Ordinal)
					assert.False(t, oldIDs[change.MessageID], "ordinal %d kept an old ID", change.Ordinal)
					assert.Equal(t, "identity_ambiguous", change.Gap, "ordinal %d", change.Ordinal)
				}
				assert.ElementsMatch(t, tc.deleted, deleted)
				assert.ElementsMatch(t, tc.live, live)
			})
		}
	}
}

// A native source ID reused by a new message marks the unchanged earlier
// occurrence below the diff ambiguous too.
func TestConversationExportReplaceReusingSourceID(t *testing.T) {
	for name, write := range replacingConversationWrites {
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
			msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question", SourceUUID: "u1"}}
			require.NoError(t, d.InsertMessages(ctx, msgs))
			_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			msgs = append(msgs, Message{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Answer", SourceUUID: "u1"})
			require.NoError(t, write(t, d, msgs))
			var gaps []string
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				r, err := tx.QueryContext(ctx, `SELECT gap FROM conversation_messages WHERE session_id = 'chat' AND removed = 0 ORDER BY ordinal`)
				if err != nil {
					return err
				}
				defer r.Close()
				for r.Next() {
					var gap string
					if err := r.Scan(&gap); err != nil {
						return err
					}
					gaps = append(gaps, gap)
				}
				return r.Err()
			}))
			assert.Equal(t, []string{"identity_ambiguous", "identity_ambiguous"}, gaps)
		})
	}
}

// Recovering from usage-only storage reconciles the whole session even when the
// message write is a diff: the policy-gap rows below the diff can project
// messages the table no longer holds.
func TestConversationExportDiffedReplaceAfterUsageOnlyStorage(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Answer", Model: "gpt-5", TokenUsage: []byte(`{"input_tokens":10,"output_tokens":5}`), HasOutputTokens: true, OutputTokens: 5},
	}))
	_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)

	d.SetArchiveContent(config.ArchiveContentUsage)
	all, err := d.GetAllMessages(ctx, "chat")
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", all))
	require.NoError(t, d.Close())
	d, err = Open(ctx, d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	stored, err := d.GetAllMessages(ctx, "chat")
	require.NoError(t, err)
	require.NotEmpty(t, stored)
	next := stored[len(stored)-1].Ordinal + 1
	grown := append(append([]Message(nil), stored...), Message{SessionID: "chat", Ordinal: next, Role: "user", Content: "Follow-up"})
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", grown))

	want := map[int]bool{}
	for _, m := range grown {
		want[m.Ordinal] = true
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT ordinal, gap FROM conversation_messages WHERE session_id = 'chat' AND removed = 0`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ordinal int
			var gap string
			if err := rows.Scan(&ordinal, &gap); err != nil {
				return err
			}
			assert.True(t, want[ordinal], "live projection at ordinal %d has no stored message", ordinal)
			assert.NotEqual(t, "archive_content_excluded", gap, "ordinal %d", ordinal)
		}
		return rows.Err()
	}))
}

// A session written only under usage-only storage has no projected messages,
// just a session coverage gap. Leaving usage-only storage projects every
// stored message even when the next write is a diffed append.
func TestConversationExportDiffedReplaceProjectsUsageOnlySession(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	d.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", []Message{
		{SessionID: "chat", Ordinal: 0, Role: "assistant", Content: "Answer", Model: "gpt-5", TokenUsage: []byte(`{"input_tokens":10,"output_tokens":5}`), HasOutputTokens: true, OutputTokens: 5},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Second", Model: "gpt-5", TokenUsage: []byte(`{"input_tokens":12,"output_tokens":6}`), HasOutputTokens: true, OutputTokens: 6},
	}))
	require.NoError(t, d.Close())
	d, err = Open(ctx, d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	stored, err := d.GetAllMessages(ctx, "chat")
	require.NoError(t, err)
	require.NotEmpty(t, stored)
	next := stored[len(stored)-1].Ordinal + 1
	grown := append(append([]Message(nil), stored...), Message{SessionID: "chat", Ordinal: next, Role: "user", Content: "Follow-up"})
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", grown))

	var projected []int
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT ordinal FROM conversation_messages WHERE session_id = 'chat' AND removed = 0 ORDER BY ordinal`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ordinal int
			if err := rows.Scan(&ordinal); err != nil {
				return err
			}
			projected = append(projected, ordinal)
		}
		return rows.Err()
	}))
	var want []int
	for _, m := range grown {
		want = append(want, m.Ordinal)
	}
	assert.Equal(t, want, projected)
}

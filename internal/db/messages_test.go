package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func poisonMessagesDeleteTrigger(tb testing.TB, d *DB) {
	tb.Helper()

	require.NoError(tb, d.Update(tb.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(tb.Context(), "DROP TRIGGER IF EXISTS messages_ad"); err != nil {
			return err
		}
		_, err := tx.ExecContext(tb.Context(), `
			CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
				SELECT RAISE(FAIL, 'poison messages_ad fired');
			END`)
		return err
	}), "poison messages_ad trigger")
}

func requireMessagesDeleteTriggerPoisoned(t *testing.T, d *DB) {
	t.Helper()

	var triggerSQL string
	err := d.Reader().QueryRow(t.Context(),
		`SELECT sql FROM sqlite_master
		 WHERE type = 'trigger' AND name = 'messages_ad'`,
	).Scan(&triggerSQL)
	require.NoError(t, err, "read messages_ad trigger")
	assert.Contains(t, triggerSQL, "poison messages_ad fired",
		"fresh batch write should not touch the delete trigger")
}

func TestInsertAndGetMessage_ThinkingText(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	sessionID := "thinking-test"
	insertSession(t, d, sessionID, "proj1")

	insertMessages(t, d, Message{
		SessionID:    sessionID,
		Ordinal:      0,
		Role:         "assistant",
		Content:      "the answer",
		ThinkingText: "I am pondering",
	})

	got, err := d.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, got, 1)
	assert.Equal(t, "I am pondering", got[0].ThinkingText, "ThinkingText")
}

func TestWriteSessionBatchCommitsGoodRowsAndSkipsBadRows(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"INSERT INTO excluded_sessions (id) VALUES (?)",
			"excluded",
		)
		return err
	}), "seed excluded session")
	require.NoError(t, d.UpsertSession(t.Context(), Session{
		ID:      "trashed",
		Project: "proj",
		Machine: defaultMachine,
		Agent:   defaultAgent,
	}), "seed trashed session")
	require.NoError(t, d.SoftDeleteSession(t.Context(), "trashed"), "soft delete session")

	health := 95
	grade := "A"
	writes := []SessionBatchWrite{
		{
			Session: Session{
				ID:               "good",
				Project:          "proj",
				Machine:          defaultMachine,
				Agent:            defaultAgent,
				FirstMessage:     new(string("hello")),
				MessageCount:     2,
				UserMessageCount: 1,
			},
			Messages: []Message{
				userMsg("good", 0, "hello"),
				{
					SessionID:     "good",
					Ordinal:       1,
					Role:          "assistant",
					Content:       "answer",
					ContentLength: 6,
					ToolCalls: []ToolCall{{
						ToolName:  "Read",
						Category:  "Read",
						ToolUseID: "toolu_1",
					}},
				},
			},
			Signals: SessionSignalUpdate{
				Outcome:           "success",
				OutcomeConfidence: "high",
				EndedWithRole:     "assistant",
				HealthScore:       &health,
				HealthGrade:       &grade,
				HasToolCalls:      true,
			},
			DataVersion: CurrentDataVersion(),
		},
		{
			Session: Session{
				ID:               "bad",
				Project:          "proj",
				Machine:          defaultMachine,
				Agent:            defaultAgent,
				MessageCount:     1,
				UserMessageCount: 1,
			},
			Messages: []Message{
				userMsg("missing-session", 0, "broken"),
			},
			DataVersion: CurrentDataVersion(),
		},
		{
			Session: Session{
				ID:               "excluded",
				Project:          "proj",
				Machine:          defaultMachine,
				Agent:            defaultAgent,
				MessageCount:     1,
				UserMessageCount: 1,
			},
			Messages: []Message{
				userMsg("excluded", 0, "deleted"),
			},
			DataVersion: CurrentDataVersion(),
		},
		{
			Session: Session{
				ID:               "trashed",
				Project:          "proj",
				Machine:          defaultMachine,
				Agent:            defaultAgent,
				MessageCount:     1,
				UserMessageCount: 1,
			},
			Messages: []Message{
				userMsg("trashed", 0, "trashed"),
			},
			DataVersion: CurrentDataVersion(),
		},
	}
	writes[0], writes[1] = writes[1], writes[0]
	result, err := d.WriteSessionBatch(writes)
	require.NoError(t, err, "WriteSessionBatch")
	require.Equal(t, 1, result.WrittenSessions, "WrittenSessions")
	require.Equal(t, 2, result.WrittenMessages, "WrittenMessages")
	require.Equal(t, 1, result.FailedSessions, "FailedSessions")
	require.Equal(t, 2, result.ExcludedSessions, "ExcludedSessions")
	assert.Equal(t, []int{1}, result.WrittenIndexes)

	sess, err := d.GetSessionFull(t.Context(), "good")
	require.NoError(t, err, "GetSessionFull good")
	require.NotNil(t, sess, "good session not found")
	assert.Equal(t, CurrentDataVersion(), sess.DataVersion, "DataVersion")
	assert.Equal(t, "success", sess.Outcome, "Outcome")
	assert.Equal(t, "high", sess.OutcomeConfidence, "OutcomeConfidence")
	assert.True(t, sess.HasToolCalls, "HasToolCalls")
	trashed, err := d.GetSessionFull(t.Context(), "trashed")
	require.NoError(t, err, "GetSessionFull trashed")
	require.NotNil(t, trashed, "trashed session was not preserved in trash")
	assert.NotNil(t, trashed.DeletedAt, "trashed session was not preserved in trash")

	msgs, err := d.GetAllMessages(t.Context(), "good")
	require.NoError(t, err, "GetAllMessages good")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1, "assistant tool calls")

	bad, err := d.GetSessionFull(t.Context(), "bad")
	require.NoError(t, err, "GetSessionFull bad")
	assert.Nil(t, bad, "bad session should have rolled back")
	excluded, err := d.GetSessionFull(t.Context(), "excluded")
	require.NoError(t, err, "GetSessionFull excluded")
	assert.Nil(t, excluded, "excluded session should not be written")
}

func TestWriteSessionBatchContextDoesNotWriteAfterCancellation(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	result, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID:      "cancelled-batch",
			Project: "proj",
			Machine: defaultMachine,
			Agent:   defaultAgent,
		},
		Messages: []Message{userMsg("cancelled-batch", 0, "prompt")},
		UsageEvents: []UsageEvent{{
			SessionID:   "cancelled-batch",
			Source:      "message",
			Model:       "model-a",
			InputTokens: 10,
		}},
		DataVersion: CurrentDataVersion(),
	}})

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, result.WrittenSessions)
	session, readErr := d.GetSessionFull(t.Context(), "cancelled-batch")
	require.NoError(t, readErr)
	assert.Nil(t, session)
}

func TestMigration_ThinkingTextColumn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	// Create a DB with the current schema then drop the
	// thinking_text column to simulate a pre-migration DB.
	d, err := Open(t.Context(), path)
	require.NoError(t, err, "initial open")
	insertSession(t, d, "s1", "proj")
	insertMessages(t, d,
		userMsg("s1", 0, "hello"),
		Message{
			SessionID:    "s1",
			Ordinal:      1,
			Role:         "assistant",
			Content:      "answer",
			ThinkingText: "pre-migration thought",
		},
	)
	d.Close()

	// Remove thinking_text via ALTER TABLE DROP COLUMN
	// (SQLite 3.35+) to simulate a legacy schema. Archives that old
	// predate the substring index, which reads the column.
	conn, err := sql.Open(SQLiteArchiveDriverName, path)
	require.NoError(t, err, "raw open")
	for _, stmt := range dropSubstringIndexSQL {
		_, err = conn.ExecContext(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}
	_, err = conn.ExecContext(t.Context(), `DROP INDEX idx_messages_velocity`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `DROP TRIGGER trg_dashboard_messages_update`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`ALTER TABLE messages DROP COLUMN thinking_text`,
	)
	require.NoError(t, err, "drop thinking_text column")

	// Verify column is gone.
	var count int
	err = conn.QueryRowContext(t.Context(),
		`SELECT count(*) FROM pragma_table_info('messages')`+
			` WHERE name = 'thinking_text'`,
	).Scan(&count)
	require.NoError(t, err, "verify column removed")
	require.Zero(t, count, "expected thinking_text column to be absent")

	// Insert a legacy row with an explicit column list that
	// cannot reference thinking_text (column doesn't exist yet).
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			has_thinking, has_tool_use, content_length,
			is_system, model, token_usage,
			context_tokens, output_tokens,
			has_context_tokens, has_output_tokens,
			claude_message_id, claude_request_id,
			source_type, source_subtype, source_uuid,
			source_parent_uuid, is_sidechain,
			is_compact_boundary
		) VALUES (
			's1', 2, 'user', 'legacy', '',
			0, 0, 6,
			0, '', '',
			0, 0,
			0, 0,
			'', '',
			'', '', '',
			'', 0,
			0
		)`)
	require.NoError(t, err, "insert legacy row")
	conn.Close()

	// Reopen with Open() — migration should add the column.
	d2, err := Open(t.Context(), path)
	require.NoError(t, err, "reopen after migration")
	defer d2.Close()

	// Verify column exists.
	err = d2.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM pragma_table_info('messages')`+
			` WHERE name = 'thinking_text'`,
	).Scan(&count)
	require.NoError(t, err, "verify column added")
	require.Equal(t, 1, count, "expected thinking_text column after migration")

	// Verify all rows survive and the legacy row defaults to "".
	msgs, err := d2.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err, "get messages")
	require.Len(t, msgs, 3)
	for _, m := range msgs {
		assert.Empty(t, m.ThinkingText, "ord=%d ThinkingText", m.Ordinal)
	}

	// Insert a new message with ThinkingText and verify round-trip.
	insertMessages(t, d2, Message{
		SessionID:    "s1",
		Ordinal:      3,
		Role:         "assistant",
		Content:      "post-migration answer",
		ThinkingText: "x",
	})
	msgs, err = d2.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err, "get messages after insert")
	require.Len(t, msgs, 4)
	assert.Equal(t, "x", msgs[3].ThinkingText, "ThinkingText")
}

func TestWriteSessionBatchFreshReplaceMessagesSkipsDeletePath(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	poisonMessagesDeleteTrigger(t, d)

	const sessionID = "batch-fresh"
	result, err := d.WriteSessionBatch([]SessionBatchWrite{{
		Session: Session{
			ID:               sessionID,
			Project:          "proj",
			Machine:          defaultMachine,
			Agent:            defaultAgent,
			MessageCount:     1,
			UserMessageCount: 1,
		},
		Messages: []Message{
			userMsg(sessionID, 0, "fresh"),
		},
		DataVersion:     CurrentDataVersion(),
		ReplaceMessages: true,
	}})
	require.NoError(t, err, "WriteSessionBatch")
	assert.Equal(t, 1, result.WrittenSessions, "WrittenSessions")
	assert.Equal(t, 1, result.WrittenMessages, "WrittenMessages")
	requireMessagesDeleteTriggerPoisoned(t, d)
}

func TestWriteSessionBatchReplaceMessagesOnlyBumpsChangedTranscript(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const sessionID = "batch-revision"
	insertSession(t, d, sessionID, "proj")
	original := Message{
		SessionID:     sessionID,
		Ordinal:       0,
		Role:          "assistant",
		Content:       "same answer",
		ContentLength: len("same answer"),
		ToolCalls: []ToolCall{{
			ToolName:      "Read",
			Category:      "file",
			ToolUseID:     "toolu_1",
			InputJSON:     `{"path":"same"}`,
			ResultContent: "same result",
			ResultEvents: []ToolResultEvent{{
				Status:  "completed",
				Content: "same result",
			}},
		}},
	}
	insertMessages(t, d, original)
	before, err := d.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	insertSession(t, d, "interleaved-session", "proj")
	insertMessages(t, d, Message{SessionID: "interleaved-session", Role: "user", Content: "another question"})
	_, err = d.Writer().Exec(t.Context(),
		`UPDATE sessions SET transcript_revision = '7' WHERE id = ?`,
		sessionID,
	)
	require.NoError(t, err)

	write := SessionBatchWrite{
		Session: Session{
			ID:           sessionID,
			Project:      "proj",
			Machine:      defaultMachine,
			Agent:        defaultAgent,
			MessageCount: 1,
		},
		Messages:        []Message{original},
		ReplaceMessages: true,
	}
	_, err = d.WriteSessionBatch([]SessionBatchWrite{write})
	require.NoError(t, err)
	unchanged, err := d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, unchanged)
	require.NotNil(t, unchanged.TranscriptRevision)
	assert.Equal(t, "7", *unchanged.TranscriptRevision)
	unchangedMessages, err := d.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, unchangedMessages, 1)
	assert.Equal(t, before[0].ID, unchangedMessages[0].ID)

	write.Messages[0].ContentLength = 999
	write.Messages[0].SourceType = "assistant"
	write.Messages[0].ToolCalls[0].ResultContentLength = 999
	write.Messages[0].ToolCalls[0].ResultEvents[0].ContentLength = 999
	_, err = d.WriteSessionBatch([]SessionBatchWrite{write})
	require.NoError(t, err)
	recalculated, err := d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, recalculated)
	require.NotNil(t, recalculated.TranscriptRevision)
	assert.Equal(t, "7", *recalculated.TranscriptRevision)
	updatedMessages, err := d.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, updatedMessages, 1)
	assert.Equal(t, before[0].ID, updatedMessages[0].ID)
	assert.Equal(t, 999, updatedMessages[0].ContentLength)
	assert.Equal(t, "assistant", updatedMessages[0].SourceType)

	write.Messages[0].ToolCalls[0].ResultContent = "changed result"
	_, err = d.WriteSessionBatch([]SessionBatchWrite{write})
	require.NoError(t, err)
	changed, err := d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, changed)
	require.NotNil(t, changed.TranscriptRevision)
	assert.Equal(t, "8", *changed.TranscriptRevision)

	write.ReplaceMessages = false
	_, err = d.WriteSessionBatch([]SessionBatchWrite{write})
	require.NoError(t, err)
	replayed, err := d.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, replayed)
	require.NotNil(t, replayed.TranscriptRevision)
	assert.Equal(t, "8", *replayed.TranscriptRevision)
}

func TestReplacementAPIsOnlyBumpVisibleTranscriptChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		replace func(*DB, string, []Message) error
	}{
		{
			name: "messages",
			replace: func(d *DB, id string, msgs []Message) error {
				return d.ReplaceSessionMessages(t.Context(), id, msgs)
			},
		},
		{
			name: "content",
			replace: func(d *DB, id string, msgs []Message) error {
				return d.ReplaceSessionContent(t.Context(),
					id, msgs, SessionSignalUpdate{}, nil,
				)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			messageSessionID := "replacement-" + tc.name
			insertSession(t, d, messageSessionID, "proj")
			original := Message{
				SessionID:     messageSessionID,
				Ordinal:       0,
				Role:          "assistant",
				Content:       "same answer",
				ContentLength: len("same answer"),
			}
			insertMessages(t, d, original)
			_, err := d.Writer().Exec(t.Context(),
				`UPDATE sessions SET transcript_revision = '7' WHERE id = ?`,
				messageSessionID,
			)
			require.NoError(t, err)

			derivedOnly := original
			derivedOnly.ContentLength = 999
			require.NoError(t, tc.replace(
				d, messageSessionID, []Message{derivedOnly},
			))
			unchanged, err := d.GetSession(
				t.Context(), messageSessionID,
			)
			require.NoError(t, err)
			require.NotNil(t, unchanged)
			require.NotNil(t, unchanged.TranscriptRevision)
			assert.Equal(t, "7", *unchanged.TranscriptRevision)

			visibleChange := derivedOnly
			visibleChange.Content = "changed answer"
			require.NoError(t, tc.replace(
				d, messageSessionID, []Message{visibleChange},
			))
			changed, err := d.GetSession(
				t.Context(), messageSessionID,
			)
			require.NoError(t, err)
			require.NotNil(t, changed)
			require.NotNil(t, changed.TranscriptRevision)
			assert.Equal(t, "8", *changed.TranscriptRevision)

			emptySessionID := "empty-replacement-" + tc.name
			insertSession(t, d, emptySessionID, "proj")
			_, err = d.Writer().Exec(t.Context(),
				`UPDATE sessions SET transcript_revision = '3' WHERE id = ?`,
				emptySessionID,
			)
			require.NoError(t, err)
			require.NoError(t, tc.replace(d, emptySessionID, nil))
			empty, err := d.GetSession(
				t.Context(), emptySessionID,
			)
			require.NoError(t, err)
			require.NotNil(t, empty)
			require.NotNil(t, empty.TranscriptRevision)
			assert.Equal(t, "3", *empty.TranscriptRevision)
		})
	}
}

// TestMessageReadsTolerateNullTimestamp pins NULL-timestamp robustness
// across the three message read paths. timestamp is the only nullable
// text column in the messages table; fresh inserts always bind a Go
// string (never NULL), so a NULL only reaches a row via an imported or
// migrated archive. Before the COALESCE guard such a row made rows.Scan
// fail with "converting NULL to string is unsupported", which aborted
// the parse-diff run (MessageRoleTimeFingerprint) and broke ordinary
// reads (GetAllMessages, GetMessageByOrdinal).
func TestMessageReadsTolerateNullTimestamp(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "null-ts", "proj1")
	insertMessages(t, d,
		userMsgAt("null-ts", 0, "hello", "2024-01-01T10:00:00Z"),
		asstMsgAt("null-ts", 1, "hi there", "2024-01-01T10:00:05Z"),
	)

	nullOrdinal1 := func() {
		require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(),
				"UPDATE messages SET timestamp = NULL"+
					" WHERE session_id = ? AND ordinal = ?", "null-ts", 1)
			return err
		}), "null the stored timestamp")
	}

	// Tier-1 fingerprint: must not error, and a NULL must fingerprint
	// identically to an empty string so the report cannot distinguish
	// the two. InsertMessages binds a Go string, so reach past it with
	// raw SQL to plant the NULL.
	nullOrdinal1()
	fpNull, err := d.MessageRoleTimeFingerprint(t.Context(), "null-ts")
	require.NoError(t, err, "fingerprint over NULL timestamp")
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE messages SET timestamp = ''"+
				" WHERE session_id = ? AND ordinal = ?", "null-ts", 1)
		return err
	}), "set the stored timestamp to empty string")
	fpEmpty, err := d.MessageRoleTimeFingerprint(t.Context(), "null-ts")
	require.NoError(t, err, "fingerprint over empty timestamp")
	assert.Equal(t, fpEmpty, fpNull,
		"NULL timestamp must fingerprint identically to empty string")

	// Tier-2 batch read path (scanMessages via selectMessageCols).
	nullOrdinal1()
	msgs, err := d.GetAllMessages(t.Context(), "null-ts")
	require.NoError(t, err, "GetAllMessages over NULL timestamp")
	require.Len(t, msgs, 2)
	assert.Equal(t, "2024-01-01T10:00:00Z", msgs[0].Timestamp)
	assert.Empty(t, msgs[1].Timestamp,
		"NULL timestamp reads as empty string")

	// Single-row read path (GetMessageByOrdinal via selectMessageCols).
	m, err := d.GetMessageByOrdinal(t.Context(), "null-ts", 1)
	require.NoError(t, err, "GetMessageByOrdinal over NULL timestamp")
	require.NotNil(t, m)
	assert.Empty(t, m.Timestamp,
		"NULL timestamp reads as empty string")
}

func TestToolCallFilePathCallIndexRoundTrip(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	insertSession(t, d, "sess-1", "proj")
	insertMessages(t, d, userMsg("sess-1", 0, "hello"))

	// Fetch the message id assigned by the DB.
	var msgID int64
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT id FROM messages WHERE session_id = 'sess-1' AND ordinal = 0`,
	).Scan(&msgID))

	tx, err := d.Writer().Begin(ctx)
	require.NoError(t, err, "begin tx")
	err = insertToolCallsChunkTx(tx, []ToolCall{
		{
			MessageID: msgID, SessionID: "sess-1",
			ToolName: "Edit", Category: "Edit",
			ToolUseID: "tu1", InputJSON: `{"file_path":"/a/b.go"}`,
			FilePath: "/a/b.go", CallIndex: 0,
		},
		{
			MessageID: msgID, SessionID: "sess-1",
			ToolName: "Write", Category: "Write",
			ToolUseID: "tu2", InputJSON: `{"file":"/c/d.go"}`,
			FilePath: "/c/d.go", CallIndex: 1,
		},
	})
	require.NoError(t, err, "insertToolCallsChunkTx")
	require.NoError(t, tx.Commit(), "commit")

	var fp string
	var ci int
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT file_path, call_index FROM tool_calls
		 WHERE tool_use_id = 'tu2'`).Scan(&fp, &ci))
	assert.Equal(t, "/c/d.go", fp)
	assert.Equal(t, 1, ci)
}

func TestToolCallJSONCommands(t *testing.T) {
	t.Parallel()
	encode := func(call ToolCall) []string {
		data, err := json.Marshal(call)
		require.NoError(t, err)
		var decoded ToolCall
		require.NoError(t, json.Unmarshal(data, &decoded))
		assert.Equal(t, call.InputJSON, decoded.InputJSON)
		return decoded.Commands
	}

	assert.Equal(t, []string{"go test ./..."}, encode(ToolCall{
		ToolName: "exec", InputJSON: `await tools.exec_command({cmd: "go test ./..."});`,
	}))
}

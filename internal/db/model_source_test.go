package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelSourceMessageRoundTripAndBatchBoundary(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "source-session", "proj")

	messages := make([]Message, 70)
	for i := range messages {
		messages[i] = Message{
			SessionID:     "source-session",
			Ordinal:       i,
			Role:          "assistant",
			Content:       "neutral fixture",
			ContentLength: 15,
			Model:         "model-test",
			ModelSource:   "",
		}
	}
	messages[69].ModelSource = "entry"
	require.NoError(t, d.InsertMessages(t.Context(), messages))

	got, err := d.GetAllMessages(t.Context(), "source-session")
	require.NoError(t, err)
	require.Len(t, got, 70)
	assert.Empty(t, got[0].ModelSource)
	assert.Equal(t, "entry", got[69].ModelSource)

	byOrdinal, err := d.GetMessageByOrdinal(t.Context(), "source-session", 69)
	require.NoError(t, err)
	require.NotNil(t, byOrdinal)
	assert.Equal(t, "entry", byOrdinal.ModelSource)
}

func TestModelSourceMigrationDefaultsLegacyRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	d, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	insertSession(t, d, "legacy-source", "proj")
	insertMessages(t, d, Message{
		SessionID:   "legacy-source",
		Ordinal:     0,
		Role:        "assistant",
		Content:     "legacy row",
		Model:       "model-test",
		ModelSource: "entry",
	})
	require.NoError(t, d.Close())

	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `ALTER TABLE messages DROP COLUMN model_source`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	migrated, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	t.Cleanup(func() { migrated.Close() })

	var columnCount int
	require.NoError(t, migrated.getReader().QueryRow(t.Context(),
		`SELECT count(*) FROM pragma_table_info('messages')
		 WHERE name = 'model_source'`,
	).Scan(&columnCount))
	assert.Equal(t, 1, columnCount)

	messages, err := migrated.GetAllMessages(
		t.Context(), "legacy-source",
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Empty(t, messages[0].ModelSource)

	require.NoError(t, migrated.Close())
	reopened, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	require.NoError(t, reopened.Close())
}

func TestModelSourceChangesMessageFingerprint(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "fingerprint-session", "proj")
	require.NoError(t, d.InsertMessages(t.Context(), []Message{{
		SessionID: "fingerprint-session",
		Ordinal:   0,
		Role:      "assistant",
		Content:   "neutral fixture",
		Model:     "model-test",
	}}))

	before, err := d.MessageTokenFingerprint(t.Context(), "fingerprint-session")
	require.NoError(t, err)
	_, err = d.getWriter().Exec(t.Context(), "UPDATE messages SET model_source = ? WHERE session_id = ?", "inherited", "fingerprint-session")
	require.NoError(t, err)
	after, err := d.MessageTokenFingerprint(t.Context(), "fingerprint-session")
	require.NoError(t, err)
	assert.NotEqual(t, before, after)
}

func TestStagedSessionContentDigestIgnoresModelSource(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "s-effort", "proj")
	insertMessages(t, d, Message{
		SessionID: "s-effort", Ordinal: 0, Role: "assistant", Content: "answer",
		Model: "model", ModelSource: "entry",
	})

	tx, err := d.getWriter().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()

	before, err := stagedSessionContentDigestTx(t.Context(), tx, "s-effort")
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `
		UPDATE messages SET model_source = 'inherited'
		WHERE session_id = 's-effort' AND ordinal = 0`)
	require.NoError(t, err)
	after, err := stagedSessionContentDigestTx(t.Context(), tx, "s-effort")
	require.NoError(t, err)
	require.Equal(t, before, after,
		"source-only staged changes must preserve transcript identity")
}

func TestModelSourceDiffReplaceAndCompletion(t *testing.T) {
	for _, tc := range []struct{ name, role, stored, source, incoming, wantModel, wantSource string }{
		{"fill", "assistant", "", "", "model-a", "model-a", "inherited"},
		{"conflict", "assistant", "model-a", "entry", "model-b", "model-a", "inherited"},
		{"equal", "assistant", "model-a", "entry", "model-a", "model-a", "entry"},
		{"empty parsed", "assistant", "model-a", "entry", "", "model-a", "entry"},
		{"user fill", "user", "", "", "model-a", "model-a", ""},
		{"orphan fill", "tool", "", "", "model-a", "model-a", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			write := messageCountWrite("model-source", 1)
			write.Messages[0].Role = tc.role
			write.Messages[0].Model = tc.stored
			write.Messages[0].ModelSource = tc.source
			_, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{write})
			require.NoError(t, err)
			write.ReplaceMessages = false
			write.CompleteStoredRows = true
			write.Messages[0].Model = tc.incoming
			var completedRevision *string
			for attempt := range 2 {
				_, err = d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{write})
				require.NoError(t, err)
				got, err := d.GetAllMessages(t.Context(), "model-source")
				require.NoError(t, err)
				require.Len(t, got, 1)
				assert.Equal(t, tc.wantModel, got[0].Model)
				assert.Equal(t, tc.wantSource, got[0].ModelSource)
				session, err := d.GetSession(t.Context(), "model-source")
				require.NoError(t, err)
				if attempt == 0 {
					completedRevision = session.TranscriptRevision
				} else {
					assert.Equal(t, completedRevision, session.TranscriptRevision)
				}
			}
			got, err := d.GetAllMessages(t.Context(), "model-source")
			require.NoError(t, err)
			got[0].ModelSource = "turn"
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "model-source", got))
			after, err := d.GetAllMessages(t.Context(), "model-source")
			require.NoError(t, err)
			assert.Equal(t, "turn", after[0].ModelSource)
			assert.Equal(t, got[0].ID, after[0].ID)
		})
	}
}

func TestModelSourceOrphanCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old := testDBAtPath(t, path, "old")
	insertSession(t, old, "orphan", "proj")
	insertMessages(t, old, Message{SessionID: "orphan", Ordinal: 0, Role: "assistant", Content: "answer", Model: "model-a", ModelSource: "entry"})
	require.NoError(t, old.Close())
	dst := testDB(t)
	count, err := dst.CopyOrphanedDataFrom(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	got, err := dst.GetAllMessages(t.Context(), "orphan")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "entry", got[0].ModelSource)
}

func TestModelSourceReparseKeepsTranscriptRevision(t *testing.T) {
	d := testDB(t)
	write := messageCountWrite("source-reparse", 1)
	write.Messages[0].Role = "assistant"
	write.Session.UserMessageCount = 0
	write.Messages[0].Model = "model-a"
	_, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{write})
	require.NoError(t, err)
	before, err := d.GetSession(t.Context(), write.Session.ID)
	require.NoError(t, err)
	_, err = d.getWriter().Exec(t.Context(), `CREATE TRIGGER reject_source_text_rewrite BEFORE UPDATE OF content, dialogue_text ON messages BEGIN SELECT RAISE(ABORT, 'text rewritten'); END`)
	require.NoError(t, err)
	write.Messages[0].ModelSource = "entry"
	_, err = d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{write})
	require.NoError(t, err)
	after, err := d.GetSession(t.Context(), write.Session.ID)
	require.NoError(t, err)
	assert.Equal(t, before.TranscriptRevision, after.TranscriptRevision)
	got, err := d.GetAllMessages(t.Context(), write.Session.ID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "entry", got[0].ModelSource)
}

func TestModelSourceEmptyKeepsLegacyFingerprint(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "legacy-fingerprint", "proj")
	insertMessages(t, d, Message{SessionID: "legacy-fingerprint", Ordinal: 0, Role: "assistant", Model: "model-test", Content: "answer"})
	got, err := d.MessageTokenFingerprint(t.Context(), "legacy-fingerprint")
	require.NoError(t, err)
	assert.Equal(t, "0|10:model-test|0:|0:|0:|0|0|false|false|||0:|0:|0:|0:|0:|false|false;", got)
}

func TestModelSourceStagedReparseKeepsTranscriptRevision(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "staged-source", "proj")
	msgs := []Message{{SessionID: "staged-source", Ordinal: 0, Role: "assistant", Content: "answer", ContentLength: 6, Model: "model-a", ModelSource: "entry"}}
	staged := newScratchStagedResults(t)
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "staged-source", msgs, staged, nil, nil))
	before, err := d.GetSession(t.Context(), "staged-source")
	require.NoError(t, err)
	msgs[0].ModelSource = "turn"
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "staged-source", msgs, staged, nil, nil))
	after, err := d.GetSession(t.Context(), "staged-source")
	require.NoError(t, err)
	assert.Equal(t, before.TranscriptRevision, after.TranscriptRevision)
	got, err := d.GetAllMessages(t.Context(), "staged-source")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "turn", got[0].ModelSource)
}

func TestModelSourceCompletionKeepsTranscriptRevision(t *testing.T) {
	d := testDB(t)
	write := messageCountWrite("completion-source", 1)
	write.Messages[0].Role = "assistant"
	write.Messages[0].Model = "model-a"
	write.Messages[0].ModelSource = "entry"
	_, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{write})
	require.NoError(t, err)
	before, err := d.GetSession(t.Context(), write.Session.ID)
	require.NoError(t, err)
	write.ReplaceMessages = false
	write.CompleteStoredRows = true
	write.Messages[0].Model = "model-b"
	_, err = d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{write})
	require.NoError(t, err)
	after, err := d.GetSession(t.Context(), write.Session.ID)
	require.NoError(t, err)
	assert.Equal(t, before.TranscriptRevision, after.TranscriptRevision)
	got, err := d.GetAllMessages(t.Context(), write.Session.ID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "model-a", got[0].Model)
	assert.Equal(t, "inherited", got[0].ModelSource)
}

func TestModelSourceStagedPublishesOncePerSession(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "staged-many", "proj")
	msgs := make([]Message, 70)
	for i := range msgs {
		msgs[i] = Message{SessionID: "staged-many", Ordinal: i, Role: "assistant", Content: "answer", Model: "m", ModelSource: "entry"}
	}
	staged := newScratchStagedResults(t)
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "staged-many", msgs, staged, nil, nil))
	_, err := d.getWriter().Exec(t.Context(), `CREATE TABLE source_touches (id INTEGER); CREATE TRIGGER count_source_touches AFTER UPDATE OF local_modified_at ON sessions BEGIN INSERT INTO source_touches VALUES (1); END`)
	require.NoError(t, err)
	for i := range msgs {
		msgs[i].ModelSource = "turn"
	}
	require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "staged-many", msgs, staged, nil, nil))
	var count int
	require.NoError(t, d.getWriter().QueryRow(t.Context(), `SELECT count(*) FROM source_touches`).Scan(&count))
	assert.Equal(t, 1, count)
	got, err := d.GetAllMessages(t.Context(), "staged-many")
	require.NoError(t, err)
	require.Len(t, got, 70)
	for _, m := range got {
		assert.Equal(t, "turn", m.ModelSource)
	}
}

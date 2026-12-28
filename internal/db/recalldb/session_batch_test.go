package recalldb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/searchdb"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func extendTestRevision(t *testing.T, d *Recall, id string) string {
	t.Helper()
	session, err := d.GetSession(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.TranscriptRevision)
	return *session.TranscriptRevision
}

func TestWriteSessionBatchAtomicExtendsTruncatedText(t *testing.T) {
	const messagesQuery = `SELECT * FROM messages WHERE session_id = ? ORDER BY ordinal`
	const untouchedQuery = `SELECT * FROM messages WHERE session_id = ? AND ordinal IN (1, 3) ORDER BY ordinal`
	stored := []string{"cut short", "kept text", "", "same text"}
	candidates := []string{"cut short and finished with quillword", "other text", "filled in", "same text"}
	seed := func(t *testing.T, d *Recall, id string) {
		t.Helper()
		msgs := make([]db.Message, len(stored))
		for i, c := range stored {
			msgs[i] = coretest.ExtendTestMsg(id, i, c)
		}
		_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: coretest.ExtendTestSession(id, len(msgs)), Messages: msgs, ReplaceMessages: true,
		}})
		require.NoError(t, err)
		_, err = d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{coretest.MessageCountWrite("other-session", 1)})
		require.NoError(t, err)
	}
	candidateWrite := func(id string, complete bool) db.SessionBatchWrite {
		msgs := make([]db.Message, 0, len(candidates)+1)
		for i, c := range candidates {
			msgs = append(msgs, coretest.ExtendTestMsg(id, i, c))
		}
		msgs = append(msgs, coretest.ExtendTestMsg(id, len(candidates), "appended reply"))
		return db.SessionBatchWrite{
			Session:            coretest.ExtendTestSession(id, len(msgs)),
			Messages:           msgs,
			CompleteStoredRows: complete,
		}
	}

	t.Run("extends strict prefixes and fills blanks", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		const id = "extend"
		seed(t, d, id)
		before, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		_, err = annotationdb.New(d.DB).PinMessage(ctx, id, before[0].ID, nil)
		require.NoError(t, err)
		untouched := coretest.FillTestSnapshot(t, d.DB, untouchedQuery, id)
		revBefore := extendTestRevision(t, d, id)

		_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{candidateWrite(id, true)})
		require.NoError(t, err)

		after, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, after, 5)
		for i := range before {
			require.Equal(t, before[i].ID, after[i].ID)
		}
		require.Equal(t, candidates[0], after[0].Content)
		require.Equal(t, len(candidates[0]), after[0].ContentLength)
		require.Equal(t, "appended reply", after[4].Content)
		require.Equal(t, candidates[2], after[2].Content)
		require.Equal(t, untouched, coretest.FillTestSnapshot(t, d.DB, untouchedQuery, id),
			"non-prefix and equal rows must stay byte-identical")
		require.NotEqual(t, revBefore, extendTestRevision(t, d, id))

		pins, err := annotationdb.New(d.DB).ListPinnedMessages(ctx, id, "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		require.Equal(t, before[0].ID, pins[0].MessageID)

		results, err := searchdb.New(d.DB).SearchContent(ctx, db.ContentSearchFilter{
			Pattern: "quillword", Sources: []string{"messages"},
			IncludeOneShot: true, IncludeAutomated: true, Limit: 10,
		})
		require.NoError(t, err)
		require.NotEmpty(t, results.Matches)
		require.Equal(t, id, results.Matches[0].SessionID)
	})

	t.Run("without the flag", func(t *testing.T) {
		d := testDB(t)
		const id = "plain"
		seed(t, d, id)
		before := coretest.FillTestSnapshot(t, d.DB, messagesQuery, id)

		_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{candidateWrite(id, false)})
		require.NoError(t, err)

		after := coretest.FillTestSnapshot(t, d.DB, messagesQuery, id)
		require.Len(t, after, 5)
		require.Equal(t, before, after[:4], "no stored row may change")
	})

	t.Run("revokes recall evidence", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		const id = "recall-extend"
		coretest.SeedRecallEvidenceWindow(t, d.DB, id, 10, "extend", "")
		insertVerifiedRecallSelection(t, d, "extend-entry", id, 10, 11, []string{"tool-a"})
		require.True(t, requireRecallEntry(t, d, "extend-entry").ProvenanceOK)
		messages, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, messages, 3)
		messages[0].Content += " Then run the tests."
		messages[0].ContentLength = len(messages[0].Content)
		session, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, session)

		_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
			Session:            *session,
			Messages:           messages[:1],
			CompleteStoredRows: true,
		}})
		require.NoError(t, err)

		stored, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "Run the formatter. Then run the tests.", stored[0].Content)
		require.False(t, requireRecallEntry(t, d, "extend-entry").ProvenanceOK)
	})
}

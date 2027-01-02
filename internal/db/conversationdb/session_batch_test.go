package conversationdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func extendTestExportActive(t *testing.T, d *Conversation) bool {
	t.Helper()
	var active bool
	require.NoError(t, d.RawReader().QueryRowContext(t.Context(),
		`SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key = ?)`,
		db.ConversationExportInitializedKey,
	).Scan(&active))
	return active
}

func TestWriteSessionBatchAtomicExtendedTextReconcilesConversationExport(t *testing.T) {
	const id = "export-extend"
	const cut = "The reply was cut"
	const full = "The reply was cut short by the converter"
	seed := func(t *testing.T, d *Conversation) {
		t.Helper()
		_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: coretest.ExtendTestSession(id, 2),
			Messages: []db.Message{
				{SessionID: id, Ordinal: 0, Role: "user", Content: "Question", ContentLength: 8},
				coretest.ExtendTestMsg(id, 1, cut),
			},
			ReplaceMessages: true,
		}})
		require.NoError(t, err)
	}
	repair := func(t *testing.T, d *Conversation) {
		t.Helper()
		_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session:            coretest.ExtendTestSession(id, 2),
			Messages:           []db.Message{coretest.ExtendTestMsg(id, 1, full)},
			CompleteStoredRows: true,
		}})
		require.NoError(t, err)
	}
	body := func(t *testing.T, d *Conversation, page ConversationExportResult, change db.ConversationChange) string {
		t.Helper()
		msg, err := d.GetConversationMessage(t.Context(), ConversationMessageOptions{
			DatabaseID: page.DatabaseID, SessionID: id, MessageID: change.MessageID, Revision: change.Revision,
		})
		require.NoError(t, err)
		require.NotNil(t, msg.Text)
		return *msg.Text
	}

	t.Run("active export keeps message id", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seed(t, d)
		initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
		require.NoError(t, err)
		var original db.ConversationChange
		for _, change := range initial.Changes {
			if change.Type == "message" && change.Ordinal == 1 {
				original = change
			}
		}
		require.NotEmpty(t, original.MessageID)
		require.Equal(t, cut, body(t, d, initial, original))

		repair(t, d)

		delta, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
		require.NoError(t, err)
		var repaired []db.ConversationChange
		for _, change := range delta.Changes {
			if change.Type == "message" {
				repaired = append(repaired, change)
			}
		}
		require.Len(t, repaired, 1)
		require.Equal(t, original.MessageID, repaired[0].MessageID)
		require.Equal(t, 1, repaired[0].Ordinal)
		require.False(t, repaired[0].Deleted)
		require.NotEqual(t, original.Revision, repaired[0].Revision)
		require.Equal(t, int64(len(full)), repaired[0].TextBytes)
		require.Equal(t, full, body(t, d, delta, repaired[0]))
	})

	t.Run("cold export stays cold", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seed(t, d)
		require.False(t, extendTestExportActive(t, d))

		repair(t, d)

		require.False(t, extendTestExportActive(t, d), "a repair must not initialize the export")
		page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
		require.NoError(t, err)
		var found bool
		for _, change := range page.Changes {
			if change.Type == "message" && change.Ordinal == 1 {
				found = true
				require.Equal(t, full, body(t, d, page, change))
			}
		}
		require.True(t, found)
	})
}

package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// Archive-source reparses replace messages through the batch writer. Rows
// that only gain source IDs must stay in place there too, so pins and notes
// survive, including on system rows that the legacy pin match skips.
func TestWriteSessionBatchKeepsRowsThatGainSourceUUIDs(t *testing.T) {
	tests := []struct {
		name    string
		refresh func(*db.Message)
	}{
		{name: "only ids change"},
		{
			// A data-version upgrade can add native IDs and reclassify
			// dialogue in the same reparse. The bodies are unchanged, so
			// the rows are still the same messages.
			name:    "dialogue refreshes too",
			refresh: func(m *db.Message) { m.DialogueText = new("dialogue: " + m.Content) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			const sessionID = "batch-gain"
			v1 := []db.Message{
				coretest.DiffTestMsg(sessionID, 0, "user", "be brief", func(m *db.Message) { m.IsSystem = true }),
				coretest.DiffTestMsg(sessionID, 1, "user", "question"),
				coretest.DiffTestMsg(sessionID, 2, "assistant", "answer"),
			}
			write := db.SessionBatchWrite{
				Session:         db.Session{ID: sessionID, Project: "project", Agent: "deepseek-harness", Machine: "local"},
				Messages:        v1,
				ReplaceMessages: true,
			}
			result, err := d.WriteSessionBatchContext(t.Context(), []db.SessionBatchWrite{write})
			require.NoError(t, err)
			require.Equal(t, 1, result.WrittenSessions)
			ids := coretest.MessageIDsByOrdinal(t, d.DB, sessionID)
			note := "keep the prompt"
			_, err = d.PinMessage(t.Context(), sessionID, ids[0], &note)
			require.NoError(t, err)
			revisionBefore, err := d.TranscriptRevision(t.Context(), sessionID)
			require.NoError(t, err)

			write.Messages = append([]db.Message(nil), v1...)
			for i, id := range []string{"s-1", "u-1", "a-1"} {
				write.Messages[i].SourceUUID = id
				if tt.refresh != nil {
					tt.refresh(&write.Messages[i])
				}
			}
			result, err = d.WriteSessionBatchContext(t.Context(), []db.SessionBatchWrite{write})
			require.NoError(t, err)
			require.Equal(t, 1, result.WrittenSessions)

			assert.Equal(t, ids, coretest.MessageIDsByOrdinal(t, d.DB, sessionID))
			stored, err := d.GetAllMessages(t.Context(), sessionID)
			require.NoError(t, err)
			require.Len(t, stored, 3)
			for i, want := range write.Messages {
				assert.Equal(t, want.SourceUUID, stored[i].SourceUUID)
				assert.Equal(t, want.DialogueText, stored[i].DialogueText)
			}
			pins, err := d.ListPinnedMessages(t.Context(), sessionID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, ids[0], pins[0].MessageID)
			require.NotNil(t, pins[0].Note)
			assert.Equal(t, note, *pins[0].Note)
			revisionAfter, err := d.TranscriptRevision(t.Context(), sessionID)
			require.NoError(t, err)
			assert.NotEqual(t, revisionBefore, revisionAfter,
				"mirrors must still see the new source IDs")
		})
	}
}

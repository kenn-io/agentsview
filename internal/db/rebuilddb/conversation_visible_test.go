package rebuilddb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
)

func TestConversationVisibleCopyAndPolicy(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			source := testDB(t)
			require.NoError(t, source.UpsertSession(t.Context(), db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "sample-agent"}))
			require.NoError(t, source.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "assistant", Content: "Rendered transcript", DialogueText: new("Retained dialogue"), SourceUUID: "reply"}}))
			before, err := conversationdb.New(source.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{TextMode: "visible"})
			require.NoError(t, err)
			path := source.Path()
			require.NoError(t, source.Close())
			destination := testDB(t)
			destination.SetArchiveContent(policy)
			require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), path))
			_, err = destination.CopyOrphanedDataFrom(t.Context(), path)
			require.NoError(t, err)
			after, err := conversationdb.New(destination.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{TextMode: "visible"})
			require.NoError(t, err)
			messages := 0
			for _, change := range after.Changes {
				if change.Type != "message" {
					continue
				}
				messages++
				assert.Equal(t, before.Changes[0].MessageID, change.MessageID)
				body, err := conversationdb.New(destination.DB).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{TextMode: "visible", DatabaseID: after.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision})
				if policy == config.ArchiveContentUsage {
					require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
					assert.Empty(t, change.Digest)
					assert.Zero(t, change.TextBytes)
				} else {
					require.NoError(t, err)
					require.NotNil(t, body.Text)
					assert.Equal(t, "Retained dialogue", *body.Text)
				}
			}
			assert.Equal(t, 1, messages, "the retained message must remain represented in the export")
		})
	}
}

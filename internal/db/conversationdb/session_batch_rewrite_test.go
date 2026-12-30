package conversationdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// exportedRewriteTestMessages applies pages of the conversation export in order
// and returns the live message IDs by ordinal.
func exportedRewriteTestMessages(t *testing.T, pages ...ConversationExportResult) map[int]string {
	t.Helper()
	ordinals := map[string]int{}
	for _, page := range pages {
		for _, change := range page.Changes {
			if change.Type != "message" || change.SessionID != coretest.RewriteTestID {
				continue
			}
			if change.Deleted {
				delete(ordinals, change.MessageID)
			} else {
				ordinals[change.MessageID] = change.Ordinal
			}
		}
	}
	ids := make(map[int]string, len(ordinals))
	for id, ordinal := range ordinals {
		ids[ordinal] = id
	}
	require.Len(t, ids, len(ordinals), "each ordinal must have one live message")
	return ids
}

// Rereading a whole transcript must store what a first import would, without
// rewriting the rows before the first message that changed.
func TestWriteSessionBatchKeepsRowsBeforeFirstChange(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		next func() []db.Message
		kept int
	}{
		{"unchanged", func() []db.Message { return coretest.RewriteTestTranscript("u1", "a1", "u2", "a2") }, 4},
		{"messages appended", func() []db.Message { return coretest.RewriteTestTranscript("u1", "a1", "u2", "a2", "u3", "a3") }, 4},
		{"record sorts before the last message", func() []db.Message { return coretest.RewriteTestTranscript("u1", "a1", "u2", "h1", "a2", "u3") }, 3},
		{"last reply completed", func() []db.Message {
			msgs := coretest.RewriteTestTranscript("u1", "a1", "u2", "a2", "u3")
			msgs[3].Content += " and the rest"
			msgs[3].ContentLength = len(msgs[3].Content)
			return msgs
		}, 4},
		{"middle message replaced", func() []db.Message { return coretest.RewriteTestTranscript("u1", "a9", "u2", "a2") }, 1},
		{"messages removed", func() []db.Message { return coretest.RewriteTestTranscript("u1", "a1") }, 2},
		{"first message replaced", func() []db.Message { return coretest.RewriteTestTranscript("u9", "a1", "u2", "a2") }, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d, fresh := testDB(t), testDB(t)
			coretest.RequireFTS(t, d.DB)
			coretest.WriteRewriteTestTranscript(t, d.DB, coretest.RewriteTestTranscript("u1", "a1", "u2", "a2"))
			// Hold later row IDs so that a reinserted row cannot get its old ID back.
			coretest.SeedDiffSession(t, d.DB, "neighbor", []db.Message{coretest.DiffTestMsg("neighbor", 0, "user", "other")})
			before := coretest.MessageIDsByOrdinal(t, d.DB, coretest.RewriteTestID)
			first, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			exported := exportedRewriteTestMessages(t, first)

			coretest.WriteRewriteTestTranscript(t, d.DB, tt.next())
			coretest.WriteRewriteTestTranscript(t, fresh.DB, tt.next())

			after := coretest.MessageIDsByOrdinal(t, d.DB, coretest.RewriteTestID)
			for ordinal, id := range before {
				if ordinal < tt.kept {
					assert.Equal(t, id, after[ordinal], "ordinal %d keeps its row", ordinal)
				} else {
					assert.NotEqual(t, id, after[ordinal], "ordinal %d holds another message", ordinal)
				}
			}
			got, err := d.GetAllMessages(ctx, coretest.RewriteTestID)
			require.NoError(t, err)
			want, err := fresh.GetAllMessages(ctx, coretest.RewriteTestID)
			require.NoError(t, err)
			assert.Equal(t, coretest.StripRowIdentity(want), coretest.StripRowIdentity(got))

			for _, key := range []string{"u1", "a1", "a9", "u2", "h1", "a2", "rest"} {
				count := func(d *Conversation) (n int) {
					require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM messages_fts f
						JOIN messages m ON m.id = f.rowid WHERE messages_fts MATCH ? AND m.session_id = ?`,
						key, coretest.RewriteTestID).Scan(&n))
					return n
				}
				assert.Equal(t, count(fresh), count(d), "search for %s", key)
			}

			second, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: first.Checkpoint})
			require.NoError(t, err)
			live := exportedRewriteTestMessages(t, first, second)
			assert.Len(t, live, len(want))
			for ordinal, id := range exported {
				if ordinal < tt.kept {
					assert.Equal(t, id, live[ordinal], "ordinal %d keeps its exported message", ordinal)
				}
			}
		})
	}
}

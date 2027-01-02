package conversationdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// A gained ID that an earlier export row already held is a returning native
// identity, not a new one. Reconciliation must give the row its original
// export ID back.
func TestConversationExportGainedSourceIDRestoresTombstone(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const sessionID = "gain-export"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: sessionID, Project: "project", Machine: "local", Agent: "deepseek-harness"}))
	_, err := d.EnsureConversationExportInitialized(t.Context())
	require.NoError(t, err)
	withID := func(id string) func(*db.Message) {
		return func(m *db.Message) { m.SourceUUID = id }
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), sessionID, []db.Message{
		coretest.DiffTestMsg(sessionID, 0, "user", "question"),
		coretest.DiffTestMsg(sessionID, 1, "assistant", "answer", withID("a-1")),
	}))
	original := liveConversationMessageID(t, d, sessionID, 1)

	// The reply loses its native ID, so its export row is reissued and the
	// original becomes a tombstone that still holds a-1.
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), sessionID, []db.Message{
		coretest.DiffTestMsg(sessionID, 0, "user", "question"),
		coretest.DiffTestMsg(sessionID, 1, "assistant", "edited answer"),
	}))
	require.NotEqual(t, original, liveConversationMessageID(t, d, sessionID, 1))

	require.NoError(t, d.ReplaceSessionMessages(t.Context(), sessionID, []db.Message{
		coretest.DiffTestMsg(sessionID, 0, "user", "question"),
		coretest.DiffTestMsg(sessionID, 1, "assistant", "edited answer", withID("a-1")),
	}))
	assert.Equal(t, original, liveConversationMessageID(t, d, sessionID, 1))
}

func liveConversationMessageID(t *testing.T, d *Conversation, sessionID string, ordinal int) string {
	t.Helper()
	var id string
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		"SELECT message_id FROM conversation_messages WHERE session_id = ? AND ordinal = ? AND removed = 0",
		sessionID, ordinal).Scan(&id))
	return id
}

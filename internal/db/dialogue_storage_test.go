package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func storedDialogueColumn(t *testing.T, d *DB, sessionID string) []sql.NullString {
	t.Helper()
	rows, err := d.Reader().Query(t.Context(),
		"SELECT dialogue_text FROM messages WHERE session_id = ? ORDER BY ordinal", sessionID)
	require.NoError(t, err)
	defer rows.Close()
	var out []sql.NullString
	for rows.Next() {
		var v sql.NullString
		require.NoError(t, rows.Scan(&v))
		out = append(out, v)
	}
	require.NoError(t, rows.Err())
	return out
}

func dialogueValues(t *testing.T, d *DB, sessionID string) []*string {
	t.Helper()
	msgs, err := d.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	out := make([]*string, len(msgs))
	for i, m := range msgs {
		out[i] = m.DialogueText
	}
	return out
}

// Messages covering each dialogue shape: a copy of content, an unclassified
// legacy row, a copy beside thinking text, and a projection that differs.
func dialogueStorageMessages(sessionID string) []Message {
	return []Message{
		{SessionID: sessionID, Ordinal: 0, Role: "user", Content: "plainneedle", DialogueText: new("plainneedle")},
		{SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "legacyneedle"},
		{SessionID: sessionID, Ordinal: 2, Role: "assistant", Content: "thinkcopy", DialogueText: new("thinkcopy"), ThinkingText: "why", HasThinking: true},
		{SessionID: sessionID, Ordinal: 3, Role: "assistant", Content: "said\n[Bash] $ true\ndone", DialogueText: new("said\ndone"), HasToolUse: true},
	}
}

func TestDuplicateDialogueStoredOnceAndRestoredOnRead(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	insertSession(t, d, "s", "proj")
	insertMessages(t, d, dialogueStorageMessages("s")...)

	assert.Equal(t, []sql.NullString{
		{}, {}, {String: "thinkcopy", Valid: true}, {String: "said\ndone", Valid: true},
	}, storedDialogueColumn(t, d, "s"))
	assert.Equal(t, []*string{new("plainneedle"), nil, new("thinkcopy"), new("said\ndone")}, dialogueValues(t, d, "s"))

	single, err := d.GetMessageByOrdinal(t.Context(), "s", 0)
	require.NoError(t, err)
	require.NotNil(t, single)
	assert.Equal(t, new("plainneedle"), single.DialogueText)
}

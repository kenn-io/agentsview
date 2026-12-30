package coretest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// Messages covering each dialogue shape: a copy of content, an unclassified
// legacy row, a copy beside thinking text, and a projection that differs.
func DialogueStorageMessages(sessionID string) []db.Message {
	return []db.Message{
		{SessionID: sessionID, Ordinal: 0, Role: "user", Content: "plainneedle", DialogueText: new("plainneedle")},
		{SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "legacyneedle"},
		{SessionID: sessionID, Ordinal: 2, Role: "assistant", Content: "thinkcopy", DialogueText: new("thinkcopy"), ThinkingText: "why", HasThinking: true},
		{SessionID: sessionID, Ordinal: 3, Role: "assistant", Content: "said\n[Bash] $ true\ndone", DialogueText: new("said\ndone"), HasToolUse: true},
	}
}

func DialogueValues(t *testing.T, d *db.DB, sessionID string) []*string {
	t.Helper()
	msgs, err := d.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	out := make([]*string, len(msgs))
	for i, m := range msgs {
		out[i] = m.DialogueText
	}
	return out
}

func StoredDialogueColumn(t *testing.T, d *db.DB, sessionID string) []sql.NullString {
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

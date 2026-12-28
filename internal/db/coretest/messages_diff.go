package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func DiffTestMsg(
	sessionID string, ord int, role, content string,
	mut ...func(*db.Message),
) db.Message {
	m := db.Message{
		SessionID:     sessionID,
		Ordinal:       ord,
		Role:          role,
		Content:       content,
		Timestamp:     "2026-06-20T10:00:00Z",
		ContentLength: len(content),
	}
	for _, f := range mut {
		f(&m)
	}
	return m
}

func MessageIDsByOrdinal(
	t *testing.T, d *db.DB, sessionID string,
) map[int]int64 {
	t.Helper()

	rows, err := d.Reader().Query(t.Context(),
		"SELECT ordinal, id FROM messages WHERE session_id = ?",
		sessionID,
	)
	require.NoError(t, err)
	defer rows.Close()
	out := make(map[int]int64)
	for rows.Next() {
		var ord int
		var id int64
		require.NoError(t, rows.Scan(&ord, &id))
		out[ord] = id
	}
	require.NoError(t, rows.Err())
	return out
}

func SeedDiffSession(
	t *testing.T, d *db.DB, sessionID string, msgs []db.Message,
) {
	t.Helper()
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:      sessionID,
		Project: "proj",
		Machine: DefaultMachine,
		Agent:   DefaultAgent,
	}), "seed session %s", sessionID)
	require.NoError(t, d.InsertMessages(t.Context(), msgs),
		"seed messages for %s", sessionID)
}

// StripRowIdentity zeroes rowid-derived fields so state comparisons
// ignore legitimately different id allocations.
func StripRowIdentity(msgs []db.Message) []db.Message {
	out := append([]db.Message(nil), msgs...)
	for i := range out {
		out[i].ID = 0
		out[i].ToolCalls = append([]db.ToolCall(nil), out[i].ToolCalls...)
		for j := range out[i].ToolCalls {
			out[i].ToolCalls[j].MessageID = 0
		}
	}
	return out
}

// MessageID returns the row ID of one message.
func MessageID(t *testing.T, d *db.DB, sessionID string, ordinal int) int64 {
	t.Helper()
	var id int64
	require.NoError(t, d.Reader().QueryRowContext(t.Context(),
		`SELECT id FROM messages WHERE session_id = ? AND ordinal = ?`,
		sessionID, ordinal,
	).Scan(&id), "message ID %s/%d", sessionID, ordinal)
	return id
}

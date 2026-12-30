package coretest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func ExtendTestMsg(id string, ord int, content string) db.Message {
	return db.Message{
		SessionID: id, Ordinal: ord, Role: "assistant",
		Content: content, ContentLength: len(content),
		Timestamp: time.Unix(int64(ord), 0).UTC().Format(time.RFC3339),
	}
}

func ExtendTestSession(id string, count int) db.Session {
	return db.Session{
		ID: id, Project: "project", Machine: DefaultMachine,
		Agent: "chatgpt", MessageCount: count,
	}
}

func FillTestSnapshot(t *testing.T, d *db.DB, query string, args ...any) [][]any {
	t.Helper()
	rows, err := d.RawReader().QueryContext(t.Context(), query, args...)
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		require.NoError(t, rows.Scan(ptrs...))
		out = append(out, vals)
	}
	require.NoError(t, rows.Err())
	return out
}

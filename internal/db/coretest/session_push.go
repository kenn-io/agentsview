package coretest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func RequireSessionPushReceipt(t *testing.T, d *db.DB, id string) {
	t.Helper()
	var origin, hash string
	require.NoError(t, d.Reader().QueryRowContext(t.Context(),
		`SELECT source_origin, payload_hash FROM session_push_receipts WHERE session_id = ?`, id,
	).Scan(&origin, &hash))
	assert.Equal(t, "push-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", origin)
	assert.Equal(t, strings.Repeat("a", 64), hash)
}

func SessionPushFixture(id string) (db.SessionPushReceipt, db.SessionBatchWrite) {
	return db.SessionPushReceipt{
			SessionID: id, SourceOrigin: "push-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PayloadHash: strings.Repeat("a", 64),
		}, db.SessionBatchWrite{
			Session:     db.Session{ID: id, Project: "project", Machine: "source-machine", Agent: "claude", MessageCount: 1, UserMessageCount: 1},
			Messages:    []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "first snapshot", ContentLength: 14}},
			UsageEvents: []db.UsageEvent{{SessionID: id, Source: "session", Model: "model", InputTokens: 10, OutputTokens: 3}},
			DataVersion: db.CurrentDataVersion(), ReplaceMessages: true,
		}
}

package coretest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func UsageCandidateFixture(t *testing.T) *db.DB {
	t.Helper()

	database := Open(t)
	seedSession := func(
		id, project, started string, userMessages int, name string,
	) {
		t.Helper()
		InsertSession(t, database, id, project, func(session *db.Session) {
			session.Machine = "machine-a"
			session.Agent = "claude"
			session.GitBranch = "main"
			session.StartedAt = &started
			session.UserMessageCount = userMessages
			session.SessionName = &name
		})
		_, err := database.Writer().Exec(t.Context(),
			`UPDATE sessions SET created_at = '2026-08-01T00:00:00.000Z' WHERE id = ?`, id)
		require.NoError(t, err)
	}
	tokenMessage := func(id, timestamp, model string) db.Message {
		return db.Message{
			SessionID: id, Ordinal: 0, Role: "assistant", Timestamp: timestamp,
			Model: model, TokenUsage: jsontext.Value(`{"input_tokens":1}`),
			Content: "answer", ContentLength: 6,
		}
	}

	seedSession("inside-message", "keep", "2026-08-01T00:00:00Z", 2, "Inside")
	InsertMessages(t, database,
		tokenMessage("inside-message", "2026-08-10T10:00:00Z", "model-x"))
	seedSession("blank-message", "keep", "2026-08-10T09:00:00Z", 2, "Blank")
	InsertMessages(t, database, tokenMessage("blank-message", "", "model-x"))
	seedSession("event", "keep", "2026-08-01T00:00:00Z", 2, "Event")
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "event", []db.UsageEvent{{
		Source: "session", Model: "model-x", InputTokens: 1, OutputTokens: 2,
		OccurredAt: "2026-08-10T12:00:00Z", DedupKey: "e1",
	}}))
	seedSession("filtered-competitor", "drop", "2026-08-01T00:00:00Z", 2, "Drop")
	InsertMessages(t, database,
		tokenMessage("filtered-competitor", "2026-08-10T11:00:00Z", "other-model"))
	seedSession("model-filtered", "keep", "2026-08-01T00:00:00Z", 2, "Model")
	InsertMessages(t, database,
		tokenMessage("model-filtered", "2026-08-10T11:30:00Z", "other-model"))
	seedSession("outside", "keep", "2026-08-01T00:00:00Z", 2, "Outside")
	InsertMessages(t, database,
		tokenMessage("outside", "2026-08-20T10:00:00Z", "model-x"))
	seedSession("relaxed", "keep", "2026-08-01T00:00:00Z", 2, "Relaxed")
	InsertMessages(t, database, db.Message{
		SessionID: "relaxed", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T13:00:00Z", Content: "answer", ContentLength: 6,
	})
	seedSession("user-only", "keep", "2026-08-10T08:00:00Z", 1, "User")
	InsertMessages(t, database, db.Message{
		SessionID: "user-only", Ordinal: 0, Role: "user",
		Timestamp: "2026-08-10T08:00:00Z", Content: "question", ContentLength: 8,
	})
	seedSession("all-empty", "keep", "2026-08-10T07:00:00Z", 0, "Empty")
	seedSession("deleted", "keep", "2026-08-10T06:00:00Z", 2, "Deleted")
	InsertMessages(t, database,
		tokenMessage("deleted", "2026-08-10T06:00:00Z", "model-x"))
	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = '2026-08-10T14:00:00Z' WHERE id = 'deleted'`)
	require.NoError(t, err)

	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		OccurredAt: "2026-08-10T15:00:00Z", Model: "cursor-model", DedupKey: "cursor-1",
	}}))
	return database
}

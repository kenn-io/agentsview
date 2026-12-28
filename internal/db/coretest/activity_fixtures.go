package coretest

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
)

func KeptActivitySession(t *testing.T, d *db.DB, id, project, date string) {
	t.Helper()
	InsertSession(t, d, id, project, func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new(date + "T10:00:00Z")
		s.EndedAt = new(date + "T10:01:00Z")
		s.MessageCount = 2
	})
	InsertMessages(t, d,
		db.Message{SessionID: id, Ordinal: 0, Role: "user", Content: "question", Timestamp: date + "T10:00:00Z"},
		db.Message{SessionID: id, Ordinal: 1, Role: "assistant", Content: "answer", Timestamp: date + "T10:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":500}`)},
	)
}

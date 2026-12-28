package coretest

import (
	"encoding/json/v2"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func SeedToolRateFixture(t *testing.T, d *db.DB) {
	t.Helper()
	data, err := os.ReadFile("testdata/tool_effectiveness.json")
	require.NoError(t, err)
	var cases []db.SessionBatchWrite
	require.NoError(t, json.Unmarshal(data, &cases))
	var messages []db.Message
	for _, fixture := range cases {
		id := fixture.Session.ID
		InsertSession(t, d, id, fixture.Session.Project, func(s *db.Session) {
			s.StartedAt = fixture.Session.StartedAt
			s.UserMessageCount = fixture.Session.UserMessageCount
		})
		for _, call := range fixture.Messages {
			m := AsstMsgAt(id, call.Ordinal, "tool", call.Timestamp)
			m.Model = call.Model
			m.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: call.ToolCalls[0].ToolName, Category: call.ToolCalls[0].Category}}
			messages = append(messages, m)
		}
	}
	InsertMessages(t, d, messages...)
	facts := map[string][]db.ToolObservation{
		"recovered": {{MessageOrdinal: 2, Outcome: "empty", Repeat: "none", SequenceEnding: new("recovered")}, {MessageOrdinal: 4, Outcome: "empty", Repeat: "identical"}, {MessageOrdinal: 5, Outcome: "content", Repeat: "none"}},
		"abandoned": {{Outcome: "empty", Repeat: "none", SequenceEnding: new("abandoned")}},
		"open":      {{Outcome: "empty", Repeat: "none", SequenceEnding: new("open")}},
		"unknown":   {{Outcome: "empty", Repeat: "none", SequenceEnding: new("unknown")}, {MessageOrdinal: 1, Outcome: "unknown", Repeat: "near_identical"}},
	}
	for id, observations := range facts {
		UpdateSignals(t, d, id, db.SessionSignalUpdate{ToolObservations: observations, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
	}
}

package coretest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// BenchSummary renders the parser's summary for the seeded events without
// depending on a db-level summarizer, so the file compiles on builds that
// store the summary and on builds that derive it.
func BenchSummary(events []db.ToolResultEvent) string {
	if len(events) == 1 {
		return events[0].Content
	}
	parts := make([]string, 0, len(events))
	for _, ev := range events {
		parts = append(parts, ev.AgentID+":\n"+ev.Content)
	}
	return strings.Join(parts, "\n\n")
}

func SeedBenchToolResultSession(
	b *testing.B, d *db.DB, sessionID string, msgs, callsPerMsg, eventsPerCall int,
) {
	b.Helper()
	if err := d.UpsertSession(b.Context(), db.Session{
		ID: sessionID, Project: "bench", Machine: "local", Agent: "claude",
	}); err != nil {
		require.NoError(b, err, "seed session")
	}
	out := make([]db.Message, 0, msgs)
	for i := range msgs {
		m := db.Message{
			SessionID:  sessionID,
			Ordinal:    i,
			Role:       "assistant",
			Content:    fmt.Sprintf("assistant turn %d", i),
			HasToolUse: true,
			Timestamp:  "2026-06-01T10:00:00Z",
		}
		for c := range callsPerMsg {
			tc := db.ToolCall{
				SessionID: sessionID,
				ToolName:  "Agent",
				Category:  "Task",
				ToolUseID: fmt.Sprintf("call_%d_%d", i, c),
			}
			for e := range eventsPerCall {
				content := fmt.Sprintf(
					"agent %d reporting on turn %d call %d with a few "+
						"hundred bytes of output text so the row is "+
						"realistic: %s",
					e, i, c, string(make([]byte, 300)),
				)
				ev := db.ToolResultEvent{
					Source:        "subagent_notification",
					Status:        "completed",
					Content:       content,
					ContentLength: len(content),
					EventIndex:    e,
				}
				if eventsPerCall > 1 {
					ev.AgentID = fmt.Sprintf("agent-%d", e)
				}
				tc.ResultEvents = append(tc.ResultEvents, ev)
			}
			tc.ResultContent = BenchSummary(tc.ResultEvents)
			tc.ResultContentLength = len(tc.ResultContent)
			m.ToolCalls = append(m.ToolCalls, tc)
		}
		out = append(out, m)
	}
	if err := d.InsertMessages(b.Context(), out); err != nil {
		require.NoError(b, err, "seed messages")
	}
}

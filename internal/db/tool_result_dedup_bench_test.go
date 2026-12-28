package db_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// Read-path cost of deriving tool-result summaries from events. Every call
// with events pays the summarizer on load, so the worst case is a session
// where each call carries several events from several agents, which takes
// the multi-agent rendering path. The single-event case is what almost every
// real call looks like.

func benchGetMessagesWithEvents(b *testing.B, eventsPerCall int) {
	b.Helper()

	d := coretest.Open(b)
	const msgs, callsPerMsg = 200, 3
	coretest.SeedBenchToolResultSession(b, d, "bench-events", msgs, callsPerMsg, eventsPerCall)
	ctx := b.Context()
	b.ResetTimer()
	for b.Loop() {
		got, err := d.GetMessages(ctx, "bench-events", 0, msgs, true)
		if err != nil {
			require.NoError(b, err)
		}
		if len(got) != msgs || got[0].ToolCalls[0].ResultContent == "" {
			require.NotEmpty(b, got, "unexpected load")
			require.NotEmpty(b, got[0].ToolCalls, "unexpected load")
			require.NotEmpty(b, got[0].ToolCalls[0].ResultContent, "unexpected load")
		}
	}
}

func BenchmarkGetMessagesSingleEventCalls(b *testing.B) {
	benchGetMessagesWithEvents(b, 1)
}

func BenchmarkGetMessagesFiveAgentEventCalls(b *testing.B) {
	benchGetMessagesWithEvents(b, 5)
}

func BenchmarkToolCallResultStateFixedAgent(b *testing.B) {
	for _, mixed := range []bool{false, true} {
		b.Run(fmt.Sprintf("sole1MiB/mixed%t", mixed), func(b *testing.B) {
			d := coretest.Open(b)
			require.NoError(b, d.UpsertSession(b.Context(), db.Session{ID: "sole", Project: "bench", Machine: "local", Agent: "codex"}))
			messages := []db.Message{{SessionID: "sole", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: "summary", ResultEvents: []db.ToolResultEvent{{Content: strings.Repeat("x", 1<<20)}}}}}}
			positions := []db.ToolCallPosition{{}}
			if mixed {
				messages = append(messages, db.Message{SessionID: "sole", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: "summary", ResultEvents: []db.ToolResultEvent{{Content: "[image]"}, {EventIndex: 1, Content: "text"}}}}})
				positions = append(positions, db.ToolCallPosition{MessageOrdinal: 1})
			}
			require.NoError(b, d.InsertMessages(b.Context(), messages))
			tx, err := d.Writer().Begin(b.Context())
			require.NoError(b, err)
			for _, position := range positions {
				require.NoError(b, db.EnsureToolCallAgentStateTx(b.Context(), tx, "sole", position))
			}
			require.NoError(b, tx.Commit())
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				tx, err := d.Writer().Begin(b.Context())
				require.NoError(b, err)
				facts, err := db.NewSignalTxQueryForTest(tx, "sole").ToolCallsByPosition(b.Context(), positions)
				require.NoError(b, err)
				require.Len(b, facts, len(positions))
				for _, fact := range facts {
					require.False(b, fact.ResultContentUnknown)
				}
				require.NoError(b, tx.Rollback())
			}
		})
	}
	for _, count := range []int{100, 10000} {
		for _, blank := range []bool{false, true} {
			firstSizes := []int{0}
			if !blank {
				firstSizes = append(firstSizes, 1<<20)
			}
			for _, firstSize := range firstSizes {
				b.Run(fmt.Sprintf("events%d/blank%t/first%d", count, blank, firstSize), func(b *testing.B) {
					d := coretest.Open(b)
					require.NoError(b, d.UpsertSession(b.Context(), db.Session{ID: "state", Project: "bench", Machine: "local", Agent: "codex"}))
					events := make([]db.ToolResultEvent, count)
					for i := range events {
						events[i] = db.ToolResultEvent{AgentID: "agent-a", EventIndex: i}
						if !blank {
							events[i].Content = fmt.Sprintf("result %d", i)
						}
						if i == 0 && firstSize > 0 {
							events[i].Content = strings.Repeat("x", firstSize)
						}
						db.PrepareToolResultEvent(&events[i])
					}
					require.NoError(b, d.InsertMessages(b.Context(), []db.Message{{SessionID: "state", Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "wait_agent", ResultEvents: events}}}}))
					tx, err := d.Writer().Begin(b.Context())
					require.NoError(b, err)
					require.NoError(b, db.EnsureToolCallAgentStateTx(b.Context(), tx, "state", db.ToolCallPosition{}))
					require.NoError(b, tx.Commit())
					content := "next result"
					if blank {
						content = "\t"
					}
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						tx, err := d.Writer().Begin(b.Context())
						require.NoError(b, err)
						changed, _, err := db.ApplyToolCallResultUpdateTxForTest(b.Context(), tx, "state", db.ToolCallResultUpdate{ToolUseID: "call", Events: []db.ToolResultEvent{{AgentID: "agent-a", Content: content}}}, nil, "", "")
						require.NoError(b, err)
						require.True(b, changed)
						facts, err := db.NewSignalTxQueryForTest(tx, "state").ToolCallsByPosition(b.Context(), []db.ToolCallPosition{{}})
						require.NoError(b, err)
						require.Len(b, facts, 1)
						require.False(b, facts[0].ResultContentUnknown)
						require.NoError(b, tx.Rollback())
					}
				})
			}
		}
	}
}

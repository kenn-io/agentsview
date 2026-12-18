package ingest_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestIntervalOccurrencePairing(t *testing.T) {
	for _, tc := range []struct {
		name, sequence string
		results        []string
		unresolved     []bool
	}{
		{"sequential", "crcr", []string{"1", "3"}, []bool{false, false}},
		{"overlap", "ccr", []string{"", "2"}, []bool{true, true}},
		{"overlap answered", "ccrr", []string{"3", "2"}, []bool{true, true}},
		{"lone updates", "crr", []string{"2"}, []bool{false}},
		{"late ambiguous", "crcrr", []string{"1", "4"}, []bool{true, true}},
		{"early ambiguous", "rcc", []string{"", "0"}, []bool{true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var messages []db.Message
			for i, kind := range tc.sequence {
				m := db.Message{}
				if kind == 'c' {
					m.ToolCalls = []db.ToolCall{{ToolUseID: "x", StartedAt: "2026-01-01T00:00:00.123Z"}}
				} else {
					m.ToolResults = []db.ToolResult{{ToolUseID: "x", ContentText: string(rune('0' + i))}}
				}
				messages = append(messages, m)
			}
			require.NoError(t, ingest.PairToolResultsContext(t.Context(), messages, nil))
			n := 0
			for _, m := range messages {
				for _, c := range m.ToolCalls {
					require.Equal(t, tc.results[n], c.ResultContent)
					require.Equal(t, tc.unresolved[n], c.PairingUnresolved)
					n++
				}
			}
		})
	}
}

func TestIntervalPiResultEventsByOccurrence(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP} {
		t.Run(string(agent), func(t *testing.T) {
			start := time.Date(2026, 1, 1, 0, 0, 0, 123000000, time.UTC)
			var parsed []parser.ParsedMessage
			for i, output := range []string{"", "done"} {
				parsed = append(parsed, parser.ParsedMessage{Role: "assistant", Timestamp: start.Add(time.Duration(2*i) * time.Second), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "x", StartedAt: start.Add(time.Duration(2*i) * time.Second)}}}, parser.ParsedMessage{Role: "user", Timestamp: start.Add(time.Duration(2*i+1) * time.Second), ToolResults: []parser.ParsedToolResult{{ToolUseID: "x", Source: "tool_result", ContentText: output, ContentLength: len(output)}}})
			}
			msgs, err := ingest.ConvertMessagesContext(t.Context(), "interval", agent, parsed, nil)
			require.NoError(t, err)
			require.Len(t, msgs, 2)
			for i, m := range msgs {
				require.Len(t, m.ToolCalls[0].ResultEvents, 1)
				require.False(t, m.ToolCalls[0].PairingUnresolved)
				require.Equal(t, start.Add(time.Duration(2*i+1)*time.Second).Format(time.RFC3339Nano), m.ToolCalls[0].ResultEvents[0].Timestamp)
			}
		})
	}
}

func TestIntervalPiBlankUpdateKeepsLastOutput(t *testing.T) {
	for _, output := range []string{"", " "} {
		msgs := []db.Message{
			{Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "x", StartedAt: "2026-01-01T00:00:00.123Z"}}},
			{Role: "user", SourceType: "toolResult", Timestamp: "2026-01-01T00:00:01.123Z", ToolResults: []db.ToolResult{{ToolUseID: "x", Source: "tool_result", ContentText: "done"}}},
			{Role: "user", SourceType: "toolResult", Timestamp: "2026-01-01T00:00:02.123Z", ToolResults: []db.ToolResult{{ToolUseID: "x", Source: "tool_result", ContentText: output}}},
		}
		paired, err := ingest.PairAndFilterContext(t.Context(), msgs, nil)
		require.NoError(t, err)
		require.Len(t, paired, 1)
		call := paired[0].ToolCalls[0]
		require.Len(t, call.ResultEvents, 2)
		require.Equal(t, output, call.ResultContent)
		require.Equal(t, len(output), call.ResultContentLength)
	}
}

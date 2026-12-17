package ingest_test

import (
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"testing"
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
		{"early ambiguous", "rcc", []string{"", ""}, []bool{true, true}},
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

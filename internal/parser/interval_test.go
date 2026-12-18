package parser

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeIntervalMergedChunks(t *testing.T) {
	first := time.Date(2026, 1, 1, 0, 0, 0, 123000000, time.UTC)
	second := first.Add(time.Second)
	merged, err := mergeClaudeAssistantRunContext(t.Context(), []dagEntry{
		{timestamp: first, line: `{"message":{"content":[{"type":"tool_use","id":"a","name":"Bash","input":{}}]}}`},
		{timestamp: second, line: `{"message":{"content":[{"type":"tool_use","id":"b","name":"Bash","input":{}}]}}`},
	})
	require.NoError(t, err)
	require.Equal(t, first, merged.callStarts["a"])
	require.Equal(t, second, merged.callStarts["b"])
	merged.entryType = "assistant"
	full, _, _, err := extractMessagesContext(t.Context(), []dagEntry{merged})
	require.NoError(t, err)
	tail, _, _, err := extractMessagesFrom(t.Context(), []dagEntry{merged}, 3)
	require.NoError(t, err)
	for _, msgs := range [][]ParsedMessage{full, tail} {
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].ToolCalls, 2)
		require.Equal(t, first, msgs[0].ToolCalls[0].StartedAt)
		require.Equal(t, second, msgs[0].ToolCalls[1].StartedAt)
	}
}

func TestPiIntervalResultSources(t *testing.T) {
	for _, tc := range []struct {
		name, results string
		sources       []string
	}{
		{"single", `{"type":"message","id":"r","message":{"role":"toolResult","toolCallId":"x","content":[{"type":"text","text":"done"}]},"timestamp":"2026-01-01T00:00:01.234Z"}`, []string{"tool_result"}},
		{"blank", `{"type":"message","id":"r","message":{"role":"toolResult","toolCallId":"x","content":[{"type":"text","text":" "}]},"timestamp":"2026-01-01T00:00:01.234Z"}`, []string{"tool_result"}},
		{"repeated", `{"type":"message","id":"r","message":{"role":"toolResult","toolCallId":"x","content":[{"type":"text","text":"done"}]},"timestamp":"2026-01-01T00:00:01.234Z"}
{"type":"message","id":"r2","message":{"role":"toolResult","toolCallId":"x","content":[]},"timestamp":"2026-01-01T00:00:02.234Z"}`, []string{"tool_result", "tool_result"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, msgs := runPiParserTest(t, `{"type":"session","id":"interval","cwd":"/workspace"}
{"type":"message","id":"c","timestamp":"2026-01-01T00:00:00.123Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"x","name":"bash","arguments":{"command":"true"}}]}}
`+tc.results)
			require.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 123000000, time.UTC), msgs[0].ToolCalls[0].StartedAt)
			var sources []string
			for _, m := range msgs {
				for _, r := range m.ToolResults {
					sources = append(sources, r.Source)
				}
			}
			require.Equal(t, tc.sources, sources)
		})
	}
}

func TestCodexIntervalSequentialReuse(t *testing.T) {
	_, msgs := runCodexParserTest(t, "interval.jsonl", `{"type":"session_meta","payload":{"id":"interval","cwd":"/workspace"}}
{"timestamp":"2026-01-01T00:00:00.123Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"x","arguments":"{}"}}
{"timestamp":"2026-01-01T00:00:01.123Z","type":"response_item","payload":{"type":"function_call_output","call_id":"x","output":"first"}}
{"timestamp":"2026-01-01T00:00:02.123Z","type":"response_item","payload":{"type":"custom_tool_call","name":"shell","call_id":"x","input":"true"}}
{"timestamp":"2026-01-01T00:00:03.123Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"x","output":"second"}}
{"timestamp":"2026-01-01T00:00:04.123Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"x","output":"third"}}`, false)
	require.Len(t, msgs, 2)
	for i, m := range msgs {
		require.Len(t, m.ToolCalls, 1)
		c := m.ToolCalls[0]
		require.False(t, c.PairingUnresolved)
		require.Equal(t, time.Date(2026, 1, 1, 0, 0, 2*i, 123000000, time.UTC), c.StartedAt)
		require.Equal(t, time.Date(2026, 1, 1, 0, 0, 2*i+1, 123000000, time.UTC), c.ResultEvents[0].Timestamp)
	}
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 2)
}

func TestCodexIntervalOverlapRemainsUnresolved(t *testing.T) {
	_, msgs := runCodexParserTest(t, "interval.jsonl", `{"type":"session_meta","payload":{"id":"interval","cwd":"/workspace"}}
{"timestamp":"2026-01-01T00:00:00.123Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"x","arguments":"{}"}}
{"timestamp":"2026-01-01T00:00:01.123Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"x","arguments":"{}"}}
{"timestamp":"2026-01-01T00:00:02.123Z","type":"response_item","payload":{"type":"function_call_output","call_id":"x","output":"first"}}
{"timestamp":"2026-01-01T00:00:03.123Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"x","arguments":"{}"}}
{"timestamp":"2026-01-01T00:00:04.123Z","type":"response_item","payload":{"type":"function_call_output","call_id":"x","output":"second"}}`, false)
	require.Len(t, msgs, 3)
	for _, m := range msgs {
		require.True(t, m.ToolCalls[0].PairingUnresolved)
	}
}

func TestCodexIntervalRetainsOutputOccurrence(t *testing.T) {
	_, msgs := runCodexParserTest(t, "interval.jsonl", `{"type":"session_meta","payload":{"id":"interval","cwd":"/workspace"}}
{"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"x","arguments":"{}"}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"x","output":"first"}}
{"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"y","arguments":"{}"}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"x","output":"late"}}`, false)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 2)
	require.Empty(t, msgs[1].ToolCalls[0].ResultEvents)
}

func TestCodexIntervalCursorRetainsAnsweredCall(t *testing.T) {
	b := &codexSessionBuilder{sink: NewCodexCollectingSink(0)}
	b.rememberToolCall("x", "exec_command", &ParsedToolCallPosition{MessageOrdinal: 0})
	b.handleFunctionCallOutput(t.Context(), gjson.Parse(`{"call_id":"x","output":"first"}`), time.Time{})
	_, ok := b.toolCallPosition("x")
	require.True(t, ok)
}

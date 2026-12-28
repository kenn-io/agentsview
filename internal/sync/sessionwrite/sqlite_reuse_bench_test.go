package sessionwrite

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func BenchmarkCodexStagingToolResult(b *testing.B) {
	sink, err := NewCodexStagingSink(b.Context(), b.TempDir(), nil)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, sink.Close()) })
	ids := make([]string, b.N)
	for i := range ids {
		ids[i] = fmt.Sprintf("call-%d", i)
		sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{
			ToolUseID: ids[i], ToolName: "exec_command", Category: "Bash",
		}}})
	}
	const content = "Synthetic tool result for SQL preparation measurement."
	b.ReportAllocs()
	b.ResetTimer()
	for _, id := range ids {
		sink.AppendToolResultEvent(b.Context(), id, nil, parser.ParsedToolResultEvent{
			ToolUseID: id, Source: "function_call_output", Status: "completed", Content: content,
		})
	}
	b.StopTimer()
	require.NoError(b, sink.Err())
	var count int
	require.NoError(b, sink.Scratch.QueryRowContext(b.Context(), `SELECT COUNT(*) FROM stage_events`).Scan(&count))
	require.Equal(b, b.N, count)
	var stored string
	require.NoError(b, sink.Scratch.QueryRowContext(b.Context(),
		`SELECT content FROM stage_events WHERE seq = 1`).Scan(&stored))
	require.Equal(b, content, stored)
}

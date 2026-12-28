package sourcefile

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestCodexStagingReusesSQL(t *testing.T) {
	t.Parallel()
	sink, err := sessionwrite.NewCodexStagingSink(t.Context(), t.TempDir(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sink.Close()) })
	preparations := syncfixture.CountSQLiteQueryPreparations(t, sink.Scratch)

	for i := range 22 {
		id := fmt.Sprintf("call-%d", i)
		sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{
			ToolUseID: id, ToolName: "exec_command", Category: "Bash",
		}}})
		sink.AppendToolResultEvent(t.Context(), id, nil, parser.ParsedToolResultEvent{
			ToolUseID: id, Source: "function_call_output", Status: "completed",
			Content: fmt.Sprintf("tool result %d", i),
		})
		require.NoError(t, sink.Err())
		if i == 1 {
			preparations.Store(0)
		}
	}
	assert.Zero(t, preparations.Load(), "later results must reuse the compiled deduplication lookup")
	var count int
	require.NoError(t, sink.Scratch.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM stage_events`).Scan(&count))
	assert.Equal(t, 22, count)
	var content string
	require.NoError(t, sink.Scratch.QueryRowContext(t.Context(),
		`SELECT content FROM stage_events WHERE tool_use_id = 'call-21'`).Scan(&content))
	assert.Equal(t, "tool result 21", content)
}

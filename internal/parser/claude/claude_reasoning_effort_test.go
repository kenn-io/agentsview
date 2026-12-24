package claude

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestReasoningEffortClaudeFullAndIncremental(t *testing.T) {
	t.Parallel()
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", testkit.TimeEarly),
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a1","requestId":"r1","effort":"high","message":{"model":"claude-test","content":[{"type":"text","text":"answer"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
	)
	path := testkit.CreateFile(t, "reasoning-effort-claude.jsonl", initial)
	results, err := parseClaudeSession(path, "proj", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 2)
	assert.Empty(t, results[0].Messages[0].ReasoningEffort)
	assert.Equal(t, "high", results[0].Messages[1].ReasoningEffort)

	info, err := os.Stat(path)
	require.NoError(t, err)
	appended := `{"type":"assistant","timestamp":"2026-01-01T00:00:02Z","uuid":"a2","requestId":"r2","message":{"model":"claude-test","content":[{"type":"text","text":"follow up"}],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMessages, _, _, err := callParseClaudeSessionFrom(path, info.Size(), 2, "")
	require.NoError(t, err)
	require.Len(t, newMessages, 1)
	assert.Empty(t, newMessages[0].ReasoningEffort,
		"an absent effort must not inherit the previous assistant effort")
}

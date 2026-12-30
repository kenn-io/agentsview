package codex

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestReasoningEffortCodexContextAndAssistantCarriers(t *testing.T) {
	t.Parallel()
	turn := testjsonl.CodexTurnContextJSON("gpt-test", testkit.TimeEarlyS1)
	turn = strings.Replace(turn, `"model":"gpt-test"`, `"model":"gpt-test","effort":"xhigh"`, 1)
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("effort-1", "/tmp", "user", testkit.TimeEarly),
		turn,
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("assistant", "answer", testkit.TimeEarlyS5),
		testjsonl.CodexFunctionCallJSON("shell", "run command", testkit.TimeLate),
	)
	_, messages := runCodexParserTest(t, "reasoning-effort-codex.jsonl", content, false)
	require.Len(t, messages, 3)
	assert.Empty(t, messages[0].ReasoningEffort)
	assert.Equal(t, "xhigh", messages[1].ReasoningEffort)
	assert.Equal(t, "xhigh", messages[2].ReasoningEffort)
}

func TestReasoningEffortCodexResetAndSeed(t *testing.T) {
	t.Parallel()
	turn := testjsonl.CodexTurnContextJSON("gpt-test", testkit.TimeEarlyS1)
	turn = strings.Replace(turn, `"model":"gpt-test"`, `"model":"gpt-test","effort":"high"`, 1)
	reset := testjsonl.CodexTurnContextJSON("gpt-test", testkit.TimeLate)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("effort-2", "/tmp", "user", testkit.TimeEarly),
		turn,
		testjsonl.CodexMsgJSON("user", "hello", testkit.TimeEarlyS1),
		reset,
	)
	path := testkit.CreateFile(t, "reasoning-effort-seed.jsonl", initial)
	info, err := os.Stat(path)
	require.NoError(t, err)
	more := testjsonl.CodexMsgJSON("assistant", "after reset", testkit.TimeLateS5) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(more)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	messages, _, _, err := parseCodexTestSessionFrom(t, path, info.Size(), 2, false)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Empty(t, messages[0].ReasoningEffort)
}

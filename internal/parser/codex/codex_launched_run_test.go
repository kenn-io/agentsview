package codex

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexTranscriptLaunchedRuns(t *testing.T) {
	t.Parallel()
	const parent = "019eb791-cf7d-75c1-8439-9ed74c122c80"
	const codeModeClaude = "22222222-2222-4222-8222-222222222222"
	const codeModeCodex = "33333333-3333-4333-8333-333333333333"
	const lateBanner = "44444444-4444-4444-8444-444444444444"
	codeModeCall := func(id, command string) string {
		script := "const r = await tools.exec_command({cmd: " + strconv.Quote(command) + "}); text(r.output);"
		return `{"type":"response_item","timestamp":"2026-10-01T10:00:06Z","payload":{"type":"custom_tool_call","name":"exec","call_id":"` + id + `","input":` + strconv.Quote(script) + `}}`
	}
	codeModeOutput := func(id, output string) string {
		return `{"type":"response_item","timestamp":"2026-10-01T10:00:07Z","payload":{"type":"custom_tool_call_output","call_id":"` + id + `","output":[{"type":"input_text","text":"Script completed\nWall time 1 seconds\nOutput:\n"},{"type":"input_text","text":` + strconv.Quote(output) + `}]}}`
	}
	content := strings.Join([]string{
		testjsonl.CodexSessionMetaJSON(parent, "/workspace/project", "cli", "2026-10-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "Review", "2026-10-01T10:00:00Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-1", map[string]any{"cmd": "codex exec review"}, "2026-10-01T10:00:01Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-1", "Chunk ID: abc\nWall time: 1 seconds\nOutput:\n"+testkit.CodexBannerFor(testkit.LaunchedID), "2026-10-01T10:00:02Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-2", map[string]any{"cmd": "claude -p --session-id " + testkit.LaunchedOther + " review"}, "2026-10-01T10:00:03Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-3", map[string]any{"cmd": "rg 'session id' ~/.codex"}, "2026-10-01T10:00:04Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-3", testkit.CodexBannerFor("99999999-9999-4999-8999-999999999999"), "2026-10-01T10:00:05Z"),
		codeModeCall("call-4", "claude -p --session-id "+codeModeClaude+" review"),
		codeModeOutput("call-4", "done\n"),
		codeModeCall("call-5", "codex exec review"),
		codeModeOutput("call-5", testkit.CodexBannerFor(codeModeCodex)),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-6", map[string]any{"cmd": "codex exec long"}, "2026-10-01T10:00:08Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-6", "Process running with session ID 7", "2026-10-01T10:00:09Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-6", testkit.CodexBannerFor(lateBanner), "2026-10-01T10:00:10Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-7", map[string]any{"cmd": "codex exec review"}, "2026-10-01T10:00:11Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-7", map[string]any{"cmd": "cat banner.txt"}, "2026-10-01T10:00:12Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-7", testkit.CodexBannerFor("88888888-8888-4888-8888-888888888888"), "2026-10-01T10:00:13Z"),
	}, "\n") + "\n"
	sess, _ := runCodexParserTest(t, "rollout-2026-10-01T10-00-00-"+parent+".jsonl", content, false)
	require.NotNil(t, sess)
	assert.Equal(t, []string{codeModeClaude, testkit.LaunchedOther, "codex:" + testkit.LaunchedID, "codex:" + codeModeCodex, "codex:" + lateBanner}, sess.LaunchedRuns)
}

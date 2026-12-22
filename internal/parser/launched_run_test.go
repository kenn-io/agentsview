package parser

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/testjsonl"
)

const (
	launchedID    = "12345678-1234-1234-1234-123456789abc"
	launchedOther = "abcdefab-1234-1234-1234-123456789abc"
)

func codexBannerFor(id string) string {
	return "OpenAI Codex v0.1.0\n--------\nworkdir: /tmp\nsession id: " + id + "\n--------\nuser\nhello\n"
}

func TestLaunchedRunID(t *testing.T) {
	t.Parallel()
	banner := codexBannerFor(launchedID)
	thread := `{"type":"thread.started","thread_id":"` + launchedID + `"}`
	result := `{"type":"result","session_id":"` + launchedID + `"}`
	tests := []struct {
		name, input, output, want string
	}{
		{"codex banner", "codex exec hello", banner, "codex:" + launchedID},
		{"codex banner in exec_command output", `{"cmd":"codex exec hello"}`, "Chunk ID: abc\nWall time: 1 seconds\nProcess exited with code 0\nOutput:\n" + banner, "codex:" + launchedID},
		{"codex banner with CRLF", "codex exec hello", strings.ReplaceAll(banner, "\n", "\r\n"), "codex:" + launchedID},
		{"codex thread.started", "codex exec --json hello", "Output:\n" + thread + "\n" + `{"type":"turn.started"}`, "codex:" + launchedID},
		{"codex wrapped in env and bash -c", "env X=1 bash -lc 'codex.exe exec --json hello'", thread, "codex:" + launchedID},
		{"codex argv input", `{"command":["codex","exec","hello"]}`, banner, "codex:" + launchedID},
		{"loose session id line is not a banner", "codex exec hello", "session id: " + launchedID, ""},
		{"claude --session-id", `{"command":"claude -p --session-id ` + launchedID + ` hello"}`, "", launchedID},
		{"claude --session-id=", "claude --session-id=" + launchedID + " -p hello", "", launchedID},
		{"claude Windows path", `'C:\Program Files\claude.exe' -p --session-id ` + launchedID, "", launchedID},
		{"claude option value is not the flag", "claude -p --model --session-id " + launchedID, "", ""},
		{"claude JSON result", "claude -p --output-format json hello", result, launchedID},
		{"claude flag and matching output", "claude -p --output-format json --session-id " + launchedID, result, launchedID},
		{"conflicting claude IDs", "claude -p --output-format json --session-id " + launchedOther, result, ""},
		{"conflicting codex banners", "codex exec hello", banner + codexBannerFor(launchedOther), ""},
		{"two launches", "codex exec a; codex exec b", banner, ""},
		{"other agent's evidence", "codex exec hello", result, ""},
		{"ID in a call that starts no run", "grep 'session id' ~/.codex/log.txt", banner, ""},
		{"quoted launcher text", "echo 'codex exec hello'", banner, ""},
		{"launch inside a launcher's argument", `codex exec "$(claude -p --session-id ` + launchedOther + ` x)"`, banner, ""},
		{"quoted launcher in an argument stays text", `codex exec 'claude -p --session-id ` + launchedOther + `'`, banner, "codex:" + launchedID},
		{"interactive session", "claude --session-id " + launchedID, "", ""},
		{"codex exec resume", "codex exec resume " + launchedID, banner, ""},
		{"codex exec resume with options", "codex exec --json resume --last", thread, ""},
		{"codex resume after --color value", "codex exec --color never resume --last", banner, ""},
		{"codex resume after --thread-source value", "codex exec --thread-source cli resume " + launchedID, banner, ""},
		{"codex prompt mentioning resume", "codex exec 'resume the review'", banner, "codex:" + launchedID},
		{"claude -r", "claude -p --output-format json -r " + launchedID, result, ""},
		{"claude --resume", "claude --resume=" + launchedID + " -p --output-format json", result, ""},
		{"claude --continue", "claude -p --continue --output-format json", result, ""},
		{"claude -c", "claude -c -p --session-id " + launchedID, "", ""},
		{"codex exec alias", "codex e x", banner, "codex:" + launchedID},
		{"codex option before exec", "codex -m model exec hello", banner, "codex:" + launchedID},
		{"claude option before print", "claude --model opus -p --session-id " + launchedID, "", launchedID},
		{"codex directory named exec", "codex -C exec", banner, ""},
		{"claude prompt flag value", "claude --append-system-prompt -p --session-id " + launchedID, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, LaunchedRunID(tt.input, tt.output))
		})
	}
}

func TestClaudeTranscriptLaunchedRuns(t *testing.T) {
	t.Parallel()
	use := func(uuid, parent, id, command string) string {
		return `{"type":"assistant","uuid":"` + uuid + `","parentUuid":"` + parent + `","timestamp":"2026-10-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":` + strconv.Quote(command) + `}}]}}`
	}
	res := func(uuid, parent, id, output string) string {
		return `{"type":"user","uuid":"` + uuid + `","parentUuid":"` + parent + `","timestamp":"2026-10-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":` + strconv.Quote(output) + `}]}}`
	}
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Review"}}`,
		use("a1", "u1", "call-1", "codex exec review"),
		res("r1", "a1", "call-1", codexBannerFor(launchedID)),
		use("a2", "r1", "call-2", "claude -p --session-id "+launchedOther+" review"),
		use("a3", "a2", "call-3", "cat run.log"),
		res("r3", "a3", "call-3", codexBannerFor("99999999-9999-4999-8999-999999999999")),
	}, "\n") + "\n"
	sess, _ := runClaudeParserTest(t, "launcher.jsonl", content)
	assert.Equal(t, []string{launchedOther, "codex:" + launchedID}, sess.LaunchedRuns)
}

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
		testjsonl.CodexFunctionCallOutputJSON("call-1", "Chunk ID: abc\nWall time: 1 seconds\nOutput:\n"+codexBannerFor(launchedID), "2026-10-01T10:00:02Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-2", map[string]any{"cmd": "claude -p --session-id " + launchedOther + " review"}, "2026-10-01T10:00:03Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-3", map[string]any{"cmd": "rg 'session id' ~/.codex"}, "2026-10-01T10:00:04Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-3", codexBannerFor("99999999-9999-4999-8999-999999999999"), "2026-10-01T10:00:05Z"),
		codeModeCall("call-4", "claude -p --session-id "+codeModeClaude+" review"),
		codeModeOutput("call-4", "done\n"),
		codeModeCall("call-5", "codex exec review"),
		codeModeOutput("call-5", codexBannerFor(codeModeCodex)),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-6", map[string]any{"cmd": "codex exec long"}, "2026-10-01T10:00:08Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-6", "Process running with session ID 7", "2026-10-01T10:00:09Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-6", codexBannerFor(lateBanner), "2026-10-01T10:00:10Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-7", map[string]any{"cmd": "codex exec review"}, "2026-10-01T10:00:11Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-7", map[string]any{"cmd": "cat banner.txt"}, "2026-10-01T10:00:12Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-7", codexBannerFor("88888888-8888-4888-8888-888888888888"), "2026-10-01T10:00:13Z"),
	}, "\n") + "\n"
	sess, _ := runCodexParserTest(t, "rollout-2026-10-01T10-00-00-"+parent+".jsonl", content, false)
	require.NotNil(t, sess)
	assert.Equal(t, []string{codeModeClaude, launchedOther, "codex:" + launchedID, "codex:" + codeModeCodex, "codex:" + lateBanner}, sess.LaunchedRuns)
}

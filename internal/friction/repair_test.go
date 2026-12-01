package friction

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func (c RawToolCall) repairOutcome(agent string, failed bool) repairOutcome {
	_, repair := c.outcomes(agent, failed, false)
	return repair
}

func TestExecutionEnvelopeScope(t *testing.T) {
	cmd := RawToolCall{Category: "Bash", EventSource: "function_call_output", LastEventContent: `{"output":"","metadata":{"exit_code":1}}`}
	assert.Equal(t, repairPassed, cmd.repairOutcome("claude", false))
	assert.Equal(t, repairFailed, cmd.repairOutcome("codex", false))
	cmd.Category = "Read"
	assert.Equal(t, repairPassed, cmd.repairOutcome("codex", false))
	cmd.Category = "Bash"
	cmd.LastEventContent = `{"response":{"output":"diagnostic data","metadata":{"exit_code":1}}}`
	assert.Equal(t, repairPassed, cmd.repairOutcome("codex", false))
}

func TestRolloutExecutionEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		failed     bool
		want       repairOutcome
	}{
		{"nonzero", `{"output":"","metadata":{"exit_code":1}}`, false, repairFailed},
		{"successful sample", `{"output":"command not found","metadata":{"exit_code":0}}`, true, repairPassed},
		{"nonzero null", `{"output":null,"metadata":{"exit_code":1}}`, false, repairFailed},
		{"nonzero missing", `{"metadata":{"exit_code":1}}`, false, repairFailed},
		{"zero null", `{"output":null,"metadata":{"exit_code":0}}`, false, repairUnknown},
		{"zero missing", `{"metadata":{"exit_code":0}}`, false, repairUnknown},
		{"running", `{"output":"building","session_id":17}`, false, repairUnknown},
		{"running with exit metadata", `{"output":"","metadata":{"exit_code":0},"session_id":"17"}`, false, repairUnknown},
		{"running in metadata", `{"output":"","metadata":{"exit_code":0,"session_id":17}}`, false, repairUnknown},
		{"completed", `{"output":"","metadata":{"exit_code":0,"session_id":null}}`, false, repairPassed},
		{"running text", "Chunk ID: a\nWall time: 1 seconds\nProcess running with session ID 17\nOutput:\nbuilding", false, repairUnknown},
		{"running script cell", "Script running with cell ID g1\nWall time 30 seconds", false, repairUnknown},
		{"business output without metadata", `{"output":"request failed","code":"account_disabled"}`, false, repairUnknown},
		{"empty content array", `[]`, false, repairPassed},
		{"missing fields", `{"metadata":{}}`, false, repairUnknown},
		{"business field", `{"output":"","metadata":{"exit_code":1},"status":"ok"}`, false, repairUnknown},
	} {
		for _, agent := range parser.CodexFormatAgents() {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				call := RawToolCall{Category: "Bash", EventSource: "function_call_output", LastEventContent: tc.body}
				assert.Equal(t, tc.want, call.repairOutcome(string(agent), tc.failed))
			})
		}
	}
}

func TestCodexExecOutcome(t *testing.T) {
	for _, tc := range []struct {
		body    string
		want    repairOutcome
		handled bool
	}{
		{`{"output":"request failed","metadata":{"exit_code":0,"code":"quota_exhausted"}}`, repairUnknown, true},
		{`{"chunk_id":"c1","output":"building","session_id":17}`, repairUnknown, true},
		{`[{"type":"input_text","text":"{\"output\":\"building\",\"session_id\":17}"}]`, repairUnknown, true},
		{`[{"type":"input_text","text":"log"},{"type":"input_text","text":"Process running with session ID 17"}]`, repairUnknown, true},
		{`[{"type":"output_text","text":"Chunk ID: ab\nWall time: 1 seconds\nProcess exited with code 1\nFinal output:\nfailed"}]`, repairFailed, true},
		{`[{"type":"input_text","text":"FAIL example/build"}]`, repairFailed, true},
		{`[{"type":"input_text","text":"FAIL example/build"},{"type":"output_text","text":"Exit code: 0\nWall time: 1 seconds\nOutput:\nok"}]`, repairPassed, true},
		{`[{"type":"input_text","text":"Script running with cell ID g1"}]`, repairUnknown, true},
		{`[{"type":"input_text","text":"Process running with session ID 17"},{"code":17}]`, repairUnknown, true},
		{`[{"type":"text","text":"Process running with session ID 17","code":17}]`, repairUnknown, true},
		{`[null,{"type":"text","text":"ok","text":"ok"}]`, repairUnknown, true},
		{`{"output":"building","metadata":{"exit_code":0,"duration_seconds":{"code":"quota_exhausted"}}}`, repairUnknown, true},
		{`{"output":"building","metadata":{"exit_code":0,"chunk_id":{"code":"quota_exhausted"}}}`, repairUnknown, true},
		{`{"output":"building","session_id":17`, repairUnknown, true},
		{`[{"type":"input_text","text":"{\"output\":\"building\",\"session_id\":17`, repairUnknown, true},
		{`[{"text":"Process running with session ID 17","type":"input_text"}`, repairUnknown, true},
		{`{"other":"x","session_id":17`, repairUnknown, true},
		{`{"output":"building","session_id":17,"session_id":18}`, repairUnknown, true},
	} {
		got, ok := codexExecOutcome(tc.body, false)
		assert.Equal(t, tc.handled, ok, tc.body)
		assert.Equal(t, tc.want, got, tc.body)
	}
}

func TestCodexSplitExecBlocks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []string
		want  repairOutcome
	}{
		{"running", []string{`{"sess`, `ion_id":"s1","output":"running"}`}, repairUnknown},
		{"object with trailing output", []string{`{"sess`, `ion_id":1}` + "\ntail"}, repairUnknown},
		{"truncated object", []string{`{"sess`, `ion_id":1`}, repairUnknown},
		{"split zero exit", []string{"Exit code: 0\n", "Wall time: 1 second\nOutput:\nFAIL sample"}, repairPassed},
		{"split process header", []string{"log", "Process run", "ning with session ID 1"}, repairUnknown},
		{"split script header", []string{"log", "Script run", "ning with cell ID g1"}, repairUnknown},
		{"running after exit header", []string{"Exit code: 0\nWall time: 1 second\nOutput:\nok", "Process running with session ID 1"}, repairPassed},
		{"stdout session", []string{"Exit code: 0\nWall time: 1 second\nOutput:\n", `{"session_id":1}`}, repairPassed},
		{"stdout exit", []string{"Exit code: 0\nWall time: 1 second\nOutput:\n", `{"metadata":{"exit_code":1}}`}, repairPassed},
		{"split failure suffix", []string{"log", "build fail", "ed"}, repairFailed},
		{"split failure summary", []string{"FA", "IL example/build"}, repairFailed},
		{"chunk between logs", []string{"log", `{"ch`, `unk_id":"c1"}`, "tail"}, repairUnknown},
		{"nonzero", []string{"log", `{"metadata":{`, `"exit_code":1}}`}, repairFailed},
		{"zero", []string{"log", `{"output":"ok","metadata":{`, `"exit_code":0}}`, "tail"}, repairPassed},
		{"space inside key", []string{`{"output":"ok","metadata":{"exit_`, ` code":0}}`}, repairUnknown},
		{"running in remainder", []string{`{"sample":`, `{"session_id":1}}` + "\nProcess run", "ning with session ID 1"}, repairUnknown},
		{"business payload", []string{"log", `{"sample":`, `{"session_id":"s1"}`, `}`}, repairPassed},
		{"running after zero", []string{`{"output":"","metadata":{"exit_code":0}}`, `{"sess`, `ion_id":"s1"}`}, repairUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var blocks []map[string]string
			for _, part := range tc.parts {
				blocks = append(blocks, map[string]string{"type": "text", "text": part})
			}
			raw, err := json.Marshal(blocks)
			require.NoError(t, err)
			got, handled := codexExecOutcome(string(raw), false)
			require.True(t, handled)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Transport block boundaries must not change which retry repairs the failure.
func TestCodexRepairAcrossTextBlockBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		want         *int
	}{
		{"running", `{"output":"building","session_id":17}`, nil},
		{"failed", "Exit code: 1\nWall time: 1 second\nOutput:\n", nil},
		{"completed", "Exit code: 0\nWall time: 1 second\nOutput:\nFAIL sample", new(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fail := RawToolCall{MessageOrdinal: 1, Category: "Bash", ToolName: "exec_command", InputJSON: `{"cmd":"build"}`, EventSource: "function_call_output", ResultContent: "command not found", LastEventContent: "command not found"}
			for cut := 0; cut <= len(tc.output); cut++ {
				raw, err := json.Marshal([]map[string]string{{"type": "text", "text": tc.output[:cut]}, {"type": "text", "text": tc.output[cut:]}})
				require.NoError(t, err)
				retry := fail
				retry.MessageOrdinal, retry.LastEventContent, retry.ResultContent = 2, string(raw), string(raw)
				in := BuildSessionInput("retry", Dims{Agent: "codex"}, false, nil, []RawToolCall{fail, retry}, BuildOptions{})
				got := DetectErrors(in.Messages, in.SubjectID)
				require.NotEmpty(t, got)
				require.Equal(t, tc.want, got[0].RepairOrdinal, "split at byte %d", cut)
			}
		})
	}
}

func TestCodexCustomBashOutput(t *testing.T) {
	call := RawToolCall{
		Category: "Bash", EventSource: "custom_tool_call_output", EventStatus: "completed",
		LastEventContent: `[{"type":"text","text":"log"},{"type":"text","text":"{\"session_id\":1}"}]`,
	}
	for _, agent := range parser.CodexFormatAgents() {
		assert.Equal(t, repairUnknown, call.repairOutcome(string(agent), false))
	}
}

func TestCodexProjectedImageOutcome(t *testing.T) {
	const start = `[{"type":"text","text":"Exit code: 0\nWall time: 1 second\nOutput:\nok"},`
	const image = `{"type":"agentsview_image","version":1,"text":"Process running with session ID 17","media_type":"image/png","byte_size":3`
	for _, tc := range []struct {
		block string
		want  repairOutcome
	}{
		{image + `}`, repairPassed}, // ignore the caption, not the text sibling
		{image + `,"vendor":"business data"}`, repairUnknown},
		{`{"type":"text","text":"plain","version":1}`, repairUnknown},
	} {
		got, handled := codexExecOutcome(start+tc.block+"]", false)
		require.True(t, handled)
		assert.Equal(t, tc.want, got)
	}
	for _, tc := range []struct {
		wire string
		want repairOutcome
	}{
		{`[{"type":"text","text":"build fail"},` + image + `},{"type":"text","text":"ed"}]`, repairPassed},
		{start + image + `},{"type":"text","text":"Process running with session ID 1"}]`, repairUnknown},
	} {
		got, handled := codexExecOutcome(tc.wire, false)
		require.True(t, handled)
		assert.Equal(t, tc.want, got)
	}
	// Without an exit envelope, a validated block array must ignore image captions
	// instead of falling through to raw-JSON negativeResult scanning.
	const plainWithImageCaption = `[{"type":"input_text","text":"ok"},{"type":"agentsview_image","version":1,"text":"FAIL example/build: 2 tests failed","media_type":"image/png","byte_size":3}]`
	call := RawToolCall{
		Category: "Bash", EventSource: "function_call_output",
		LastEventContent: plainWithImageCaption,
		ResultContent:    plainWithImageCaption + " (2 tests failed)",
	}
	assert.Equal(t, repairPassed, call.repairOutcome("codex", false))
	assert.Equal(t, repairFailed, call.repairOutcome("codex", true))

	// An image also separates text runs; joining across it would invent a zero exit.
	const before = `[{"type":"text","text":"{\"output\":\"ok\",\"metadata\":"},`
	const after = `},{"type":"text","text":"{\"exit_code\":0}}"}]`
	got, handled := codexExecOutcome(before+image+after, false)
	require.True(t, handled)
	assert.Equal(t, repairUnknown, got)

	// A running header split by an image is not a status, even when its
	// caption would complete the line.
	const split = `[{"type":"text","text":"Process run"},` + image + `},{"type":"text","text":"ning with session ID 17"}]`
	got, handled = codexExecOutcome(split, false)
	require.True(t, handled)
	assert.Equal(t, repairPassed, got)
}

func TestCodexRunningRetry(t *testing.T) {
	const args = `{"cmd":"build"}`
	call := func(ord int, tool, input, output string) RawToolCall {
		return RawToolCall{
			MessageOrdinal: ord, ToolName: tool, Category: "Bash", InputJSON: input,
			EventSource: "function_call_output", ResultContent: output, LastEventContent: output,
		}
	}
	blocks := func(parts ...string) string {
		var out []map[string]string
		for _, part := range parts {
			out = append(out, map[string]string{"type": "text", "text": part})
		}
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		return string(raw)
	}
	const success = `{"output":"","metadata":{"exit_code":0}}`
	const suffix = "\nWall time: 1 second\nProcess exited with code 0\nOutput:"
	chunk := "Chunk ID: " + strings.Repeat("a", 1024-len("Chunk ID: ")-len(suffix))
	for _, middle := range []struct{ name, output string }{
		// A recognized failure or running header must override the earlier zero exit.
		{"split exit with trailing spaces", blocks(success, "Exit code: 1\nWall time: 0.1 seconds\n", "Output:   ")},
		{"long running header", blocks(success, "Process run", "ning with session ID "+strings.Repeat("1", 1100))},
		// A byte cut just after Output: must not hide the failing stdout.
		{"truncated non-header", blocks("log", chunk, suffix+" trailing prose\nFAIL sample")},
		{"session json", `{"output":"starting","session_id":17}`},
		{"script cell", "Script running with cell ID g1\nWall time 30 seconds"},
		{"script cell block", `[{"type":"input_text","text":"Script running with cell ID g1"}]`},
		{"failed text block", `[{"type":"input_text","text":"FAIL example/build"}]`},
	} {
		t.Run(middle.name, func(t *testing.T) {
			calls := []RawToolCall{
				call(1, "exec_command", args, "command not found"),
				call(2, "exec_command", args, middle.output),
				call(3, "write_stdin", `{"session_id":17}`, "exit status 1"),
				call(4, "exec_command", args, `{"output":"","metadata":{"exit_code":0}}`),
			}
			for _, tc := range []struct {
				count  int
				repair *int
			}{{2, nil}, {3, nil}, {4, new(4)}} {
				in := BuildSessionInput("retry", Dims{Agent: "codex"}, false, nil, calls[:tc.count], BuildOptions{})
				got := DetectErrors(in.Messages, in.SubjectID)
				require.NotEmpty(t, got)
				assert.Equal(t, tc.repair, got[0].RepairOrdinal)
			}
		})
	}
}

func TestLegacyCloudCommandIdentity(t *testing.T) {
	call := RawToolCall{ToolName: "shell_command", InputJSON: `{"command":"run x y","cwd":"/src"}`}
	assert.Empty(t, call.repairInput("codex-cloud"))
}

func TestEmptyResultRepair(t *testing.T) {
	for _, tc := range []struct {
		name, content, status string
		ambiguous             bool
		want                  *int
	}{
		{"legacy empty", "", "", true, nil},
		{"legacy output", "ok", "", true, new(2)},
		{"legacy completed", "", "completed", true, new(2)},
		{"current silent", "", "", false, new(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fail := RawToolCall{MessageOrdinal: 1, ToolName: "Bash", InputJSON: `{"command":"build"}`, EventSource: "tool_result", EventStatus: "error"}
			retry := fail
			fail.ResultContent = "command not found"
			retry.MessageOrdinal, retry.EventStatus, retry.LastEventContent = 2, tc.status, tc.content
			in := BuildSessionInput("retry", Dims{Agent: "claude"}, false, nil, []RawToolCall{fail, retry}, BuildOptions{EmptyResultStatusAmbiguous: tc.ambiguous})
			got := DetectErrors(in.Messages, in.SubjectID)
			require.Len(t, got, 1)
			assert.Equal(t, tc.want, got[0].RepairOrdinal)
		})
	}
}

func TestErrorRepair(t *testing.T) {
	call := func(ord, index int, tool, input, status string) RawToolCall {
		return RawToolCall{
			MessageOrdinal: ord, CallIndex: index, ToolName: tool,
			InputJSON: input, EventSource: "tool_result", EventStatus: status, ResultContent: "build output",
		}
	}
	const args = `{"command":"build"}`
	fail := call(1, 0, "exec", args, "errored")
	nonzero := call(2, 0, "exec", args, "")
	nonzero.ResultContent = "exit status 1"
	pass := call(3, 0, "exec", args, "completed")
	for _, tc := range []struct {
		name  string
		calls []RawToolCall
		want  []*int
	}{
		{"first later pass", []RawToolCall{fail, call(2, 0, "exec", args, "error"), pass, call(4, 0, "exec", args, "error"), call(6, 0, "exec", args, "queued")}, []*int{new(3), new(3), nil}},
		{"nonzero retry leaves failure pending", []RawToolCall{fail, nonzero, pass}, []*int{new(3)}},
		{"same message", []RawToolCall{fail, call(1, 1, "exec", args, "success"), call(1, 2, "exec", args, "error")}, []*int{new(1), nil}},
		{"same call coordinate", []RawToolCall{fail, call(1, 0, "exec", args, "success")}, []*int{nil}},
		{"different tool or inputs", []RawToolCall{fail, call(2, 0, "Bash", args, "completed"), call(3, 0, "exec", "{}", "completed")}, []*int{nil}},
		{"input not retained", []RawToolCall{call(1, 0, "exec", "", "error"), call(2, 0, "exec", "", "completed")}, []*int{nil}},
		{"no result evidence", []RawToolCall{fail, {MessageOrdinal: 2, ToolName: "exec", InputJSON: args}}, []*int{nil}},
		{"first of two passes", []RawToolCall{pass, fail, call(2, 0, "exec", args, "completed")}, []*int{new(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := BuildSessionInput("s1", Dims{}, false, nil, tc.calls, BuildOptions{})
			got := DetectErrors(in.Messages, in.SubjectID)
			require.Len(t, got, len(tc.want))
			for i, want := range tc.want {
				assert.Equal(t, want, got[i].RepairOrdinal)
				assert.NotEmpty(t, got[i].ErrorKey)
			}
		})
	}
}

func TestCodexFragmentedBlocksLinearScan(t *testing.T) {
	const blockCount = 32768
	payload := strings.Repeat("ordinary output line\n", 50_000) // ~1 MiB

	buildWire := func(parts []string) string {
		blocks := make([]map[string]string, 0, len(parts))
		for _, part := range parts {
			blocks = append(blocks, map[string]string{"type": "text", "text": part})
		}
		raw, err := json.Marshal(blocks)
		require.NoError(t, err)
		return string(raw)
	}

	t.Run("many empty blocks before large text", func(t *testing.T) {
		parts := make([]string, blockCount+1)
		parts[blockCount] = payload
		got, handled := codexExecOutcome(buildWire(parts), false)
		require.True(t, handled)
		assert.Equal(t, repairPassed, got)
	})

	t.Run("many space blocks before split failure", func(t *testing.T) {
		parts := make([]string, 0, blockCount+3)
		parts = append(parts, "log")
		for range blockCount {
			parts = append(parts, " ")
		}
		parts = append(parts, "build fail", "ed\n"+payload)
		got, handled := codexExecOutcome(buildWire(parts), false)
		require.True(t, handled)
		assert.Equal(t, repairFailed, got)
	})

	t.Run("many empty blocks before split running header", func(t *testing.T) {
		parts := make([]string, blockCount+2)
		parts[blockCount] = "Process run"
		parts[blockCount+1] = "ning with session ID 1\n" + payload
		got, handled := codexExecOutcome(buildWire(parts), false)
		require.True(t, handled)
		assert.Equal(t, repairUnknown, got)
	})
}

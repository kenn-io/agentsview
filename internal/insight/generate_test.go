package insight

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCodexStream(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      string
		wantError string
	}{
		{
			name: "agent messages",
			input: `{"type":"thread.started","thread_id":"abc"}
{"type":"turn.started"}
{"type":"item.started","item":{"id":"m1","type":"agent_message"}}
{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"partial"}}
{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"# Summary\nDone."}}
{"type":"turn.completed"}
`,
			want: `# Summary
Done.`,
		},
		{
			name: "multiple messages",
			input: `{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"First"}}
{"type":"item.completed","item":{"id":"m2","type":"agent_message","text":"Second"}}
`,
			want: `First
Second`,
		},
		{
			name: "turn failed",
			input: `{"type":"turn.started"}
{"type":"turn.failed","error":{"message":"rate limit"}}
`,
			wantError: "rate limit",
		},
		{
			name: "error without turn end",
			input: `{"type":"turn.started"}
{"type":"error","message":"usage limit reached"}
`,
			wantError: "usage limit reached",
		},
		{
			name: "empty turn failure keeps earlier reason",
			input: `{"type":"error","message":"usage limit reached"}
{"type":"turn.failed","error":{"message":""}}
`,
			wantError: "usage limit reached",
		},
		{
			name: "empty turn failure without reason",
			input: `{"type":"turn.failed","error":{"message":""}}
`,
			wantError: "codex stream error",
		},
		{
			name: "empty error keeps earlier reason",
			input: `{"type":"error","message":"usage limit reached"}
{"type":"error","message":""}
`,
			wantError: "usage limit reached",
		},
		{
			name: "empty error without turn end",
			input: `{"type":"error","message":""}
`,
			wantError: "codex stream error",
		},
		{
			name: "reconnect then success",
			input: `{"type":"turn.started"}
{"type":"error","message":"Reconnecting... 1/5"}
{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"OK"}}
{"type":"turn.completed"}
`,
			want: "OK",
		},
		{
			name: "deduplicates by id",
			input: `{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"v1"}}
{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"v2"}}
{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"v3"}}
`,
			want: "v3",
		},
		{
			name: "skips malformed json",
			input: `not valid json
{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"OK"}}
`,
			want: "OK",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseCodexStream(strings.NewReader(tt.input), nil)
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, result)
		})
	}
}

func TestParseStreamJSON(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      string
		wantError string
	}{
		{
			name: "result event",
			input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":"Working..."}}
{"type":"result","result":"# Final Summary"}
`,
			want: "# Final Summary",
		},
		{
			name: "falls back to assistant messages",
			input: `{"type":"assistant","message":{"content":"Part 1"}}
{"type":"assistant","message":{"content":"Part 2"}}
`,
			want: `Part 1
Part 2`,
		},
		{
			name: "gemini joins the pieces of one message",
			input: `{"type":"init","session_id":"s","model":"m"}
{"type":"message","role":"user","content":"prompt"}
{"type":"message","role":"assistant","content":"","delta":true}
{"type":"message","role":"assistant","content":"## Sum","delta":true}
{"type":"message","role":"assistant","content":"mary\n\nAll","delta":true}
{"type":"message","role":"assistant","content":" done.","delta":true}
{"type":"result","status":"success","stats":{}}
`,
			want: "## Summary\n\nAll done.",
		},
		{
			name: "gemini separates messages around a tool call",
			input: `{"type":"message","role":"assistant","content":"Reading ","delta":true}
{"type":"message","role":"assistant","content":"files.","delta":true}
{"type":"tool_use","tool_name":"read_file","tool_id":"t1","parameters":{}}
{"type":"tool_result","tool_id":"t1","status":"success","output":""}
{"type":"message","role":"assistant","content":"## Sum","delta":true}
{"type":"message","role":"assistant","content":"mary","delta":true}
{"type":"result","status":"success","stats":{}}
`,
			want: "Reading files.\n## Summary",
		},
		{
			name: "error event",
			input: `{"type":"system","subtype":"init"}
{"type":"error","error":{"message":"rate limited"}}
`,
			wantError: "rate limited",
		},
		{
			name:  "empty",
			input: "",
			want:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseStreamJSON(strings.NewReader(tt.input), nil)
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, result)
		})
	}
}

func TestCollectStreamLines_LargeLine(t *testing.T) {
	longLine := strings.Repeat("x", 3*1024*1024)
	input := longLine + "\nsmall-line\n"
	var got []LogEvent

	done := collectStreamLines(
		strings.NewReader(input), "stderr",
		func(ev LogEvent) {
			got = append(got, ev)
		},
	)
	text := <-done

	require.Len(t, got, 2)
	assert.Equal(t, "stderr", got[0].Stream)
	assert.Len(t, got[0].Line, len(longLine))
	assert.Equal(t, "small-line", got[1].Line)
	assert.Contains(t, text, "small-line")
}

func TestAgentEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
	t.Setenv("CUSTOM_VAR", "custom-val")

	env := agentEnv()
	envMap := make(map[string]string, len(env))
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		envMap[strings.ToUpper(k)] = v
	}

	// Full env is passed through — no filtering.
	assert.Equal(t, "sk-secret", envMap["ANTHROPIC_API_KEY"], "ANTHROPIC_API_KEY should be preserved")
	assert.Equal(t, "custom-val", envMap["CUSTOM_VAR"], "CUSTOM_VAR should be preserved")
	assert.Equal(t, "1", envMap["CLAUDE_NO_SOUND"])
}

func createMockBinary(
	t *testing.T, stdout string, exitCode int, writeArgs bool, name string,
) (bin, argsFile string) {
	t.Helper()

	dir := t.TempDir()
	dataFile := filepath.Join(dir, "stdout.txt")
	require.NoError(t, os.WriteFile(dataFile, []byte(stdout), 0o644))

	if writeArgs {
		argsFile = filepath.Join(dir, "args.txt")
	}

	if runtime.GOOS == "windows" {
		bin = filepath.Join(dir, name+".cmd")
		var script string
		if writeArgs {
			script = fmt.Sprintf(
				"@echo off\r\n@break > %q\r\n@:write_args\r\n@if \"%%~1\"==\"\" goto done_args\r\n@>> %q echo %%~1\r\n@shift\r\n@goto write_args\r\n@:done_args\r\n@type %q\r\n@exit /b %d\r\n",
				argsFile,
				argsFile,
				dataFile,
				exitCode,
			)
		} else {
			script = fmt.Sprintf("@type %q\r\n@exit /b %d\r\n", dataFile, exitCode)
		}
		require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
		return bin, argsFile
	}

	bin = filepath.Join(dir, name)
	var script string
	if writeArgs {
		script = fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\nprintf '%%s' %s\nexit %d\n", shellQuote(argsFile), shellQuote(stdout), exitCode)
	} else {
		script = fmt.Sprintf("#!/bin/sh\nprintf '%%s' %s\nexit %d\n", shellQuote(stdout), exitCode)
	}
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	return bin, argsFile
}

// fakeClaudeBin writes a script that prints the given stdout
// and exits with the given code, ignoring all flags. Uses a
// .cmd batch file on Windows and a shell script elsewhere.
func fakeClaudeBin(
	t *testing.T, stdout string, exitCode int,
) string {
	t.Helper()

	bin, _ := createMockBinary(t, stdout, exitCode, false, "claude")
	return bin
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func readArgLines(t *testing.T, argsFile string) []string {
	t.Helper()
	argsData, err := os.ReadFile(argsFile)
	require.NoError(t, err, "reading args")
	lines := strings.Split(strings.TrimSpace(string(argsData)), "\n")
	args := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			args = append(args, line)
		}
	}
	return args
}

func TestGenerateStreamWithOptions_UsesConfiguredBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test not supported on windows")
	}

	stdout := `[{"type":"result","result":"OK","modelUsage":{"m1":{}}}]`
	bin, _ := createMockBinary(t, stdout, 0, false, "custom-claude")
	t.Setenv("PATH", "/bin:/usr/bin")

	result, err := GenerateStreamWithOptions(
		t.Context(), "claude", "test prompt", nil,
		GenerateOptions{
			Agents: map[string]AgentConfig{
				"claude": {Binary: bin},
			},
		},
	)
	require.NoError(t, err)
	assert.Equal(t, "OK", result.Content)
}

func TestGenerateStreamWithOptions_ClaudeSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix path resolution")
	}
	configured := fakeClaudeBin(t, `{"type":"result","result":"configured"}`, 0)
	other := fakeClaudeBin(t, `{"type":"result","result":"other"}`, 0)
	t.Chdir(filepath.Dir(other))
	target := filepath.Join(filepath.Dir(configured), "v1")
	require.NoError(t, os.Mkdir(target, 0o700))
	require.NoError(t, os.Symlink(target, "current"))
	t.Setenv("TMPDIR", filepath.Dir(other)+"/current/..")

	opts := GenerateOptions{Agents: map[string]AgentConfig{
		"claude": {Binary: "current/../claude"},
	}}
	result, err := GenerateStreamWithOptions(t.Context(), "claude", "test prompt", nil, opts)
	require.NoError(t, err)
	assert.Equal(t, "configured", result.Content)
}

func TestGenerateClaude_FileMentions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test not supported on windows")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TMPDIR", dir)
	require.NoError(t, os.WriteFile("notes.txt", []byte("notes"), 0o600))
	const script = `#!/bin/sh
test ! -e notes.txt && test ! -e ../notes.txt || exit 1
read -r prompt
test "${prompt% *}" = '\@/report.txt @notes.txt' || exit 2
printf '{"type":"result","result":"%s"}' "$(pwd -P)"
`
	require.NoError(t, os.WriteFile("claude", []byte(script), 0o755))

	result, err := generateClaude(t.Context(), "./claude", "@/report.txt @notes.txt @..#L1", nil)
	require.NoError(t, err)
	require.NotEmpty(t, result.Content)
	assert.NoDirExists(t, filepath.Dir(result.Content))
}

func TestGenerateClaude_CLIFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test not supported on windows")
	}

	stdout := `[{"type":"result","result":"OK","modelUsage":{"m1":{}}}]`
	bin, argsFile := createMockBinary(
		t, stdout, 0, true, "claude",
	)

	result, err := generateClaude(
		t.Context(), bin, "test prompt", nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "OK", result.Content)

	argsData, err := os.ReadFile(argsFile)
	require.NoError(t, err, "reading args")
	args := strings.Split(
		strings.TrimSpace(string(argsData)), "\n",
	)

	// The empty string value for --tools is lost by the
	// shell printf, so verify args as a joined string.
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-p",
		"--output-format json",
		"--no-session-persistence",
		"--tools",
	} {
		assert.Contains(t, joined, want)
	}
}

func TestGenerateCodex_CLIFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test not supported on windows")
	}

	stdout := `{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"OK"}}
`
	bin, argsFile := createMockBinary(
		t, stdout, 0, true, "codex",
	)

	result, err := generateCodex(
		t.Context(), bin, "test prompt", nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "OK", result.Content)

	argsData, err := os.ReadFile(argsFile)
	require.NoError(t, err, "reading args")
	args := strings.Split(
		strings.TrimSpace(string(argsData)), "\n",
	)

	wantArgs := []string{
		"exec", "--json",
		"--sandbox", "read-only",
		"--skip-git-repo-check",
		"--ephemeral",
		"-",
	}
	assert.Equal(t, wantArgs, args)
}

func TestGenerateCopilot_CLIFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test not supported on windows")
	}

	bin, argsFile := createMockBinary(
		t, "Hello from copilot", 0, true, "copilot",
	)

	result, err := generateCopilot(
		t.Context(), bin, "test prompt", nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "Hello from copilot", result.Content)
	assert.Equal(t, "copilot", result.Agent)

	argsData, err := os.ReadFile(argsFile)
	require.NoError(t, err, "reading args")
	args := strings.Split(
		strings.TrimSpace(string(argsData)), "\n",
	)

	wantArgs := []string{
		"-p", "test prompt",
		"--silent",
		"--no-custom-instructions",
		"--no-ask-user",
		"--disable-builtin-mcps",
	}
	assert.Equal(t, wantArgs, args)
}

func TestGenerateCopilot_EmptyResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test not supported on windows")
	}

	bin, _ := createMockBinary(
		t, "", 0, false, "copilot",
	)

	_, err := generateCopilot(
		t.Context(), bin, "test", nil,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty result")
}

func TestGenerateCopilot_PreservesBlankLines(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test not supported on windows")
	}

	multiParagraph := "# Summary\n\nParagraph one.\n\nParagraph two.\n"
	bin, _ := createMockBinary(
		t, multiParagraph, 0, false, "copilot",
	)

	result, err := generateCopilot(
		t.Context(), bin, "test", nil,
	)
	require.NoError(t, err)
	assert.Contains(t, result.Content, "\n\n", "blank lines lost")
}

func TestGenerateClaude_FailedResult(t *testing.T) {
	for _, output := range []string{
		`{"type":"result","is_error":true,"result":"Not logged in · Please run /login"}`,
		`[{"type":"result","is_error":true,"result":"Not logged in · Please run /login"}]`,
	} {
		bin := fakeClaudeBin(t, output, 0)
		result, err := generateClaude(t.Context(), bin, "test", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Not logged in · Please run /login")
		assert.Empty(t, result.Content)
	}
	message := strings.Repeat("error ", 1000)
	bin := fakeClaudeBin(t, fmt.Sprintf(`{"type":"result","is_error":true,"result":%q}`, message), 0)
	_, err := generateClaude(t.Context(), bin, "test", nil)
	require.Error(t, err)
	assert.Equal(t, "claude CLI failed: "+message, err.Error())
}

func TestGenerateClaude_SalvageOnNonZeroExit(t *testing.T) {
	tests := []struct {
		name       string
		stdout     string
		exitCode   int
		wantResult string
		wantErr    bool
	}{
		{
			name:       "non-zero exit with valid result",
			stdout:     `[{"type":"result","result":"# Analysis\nDone.","modelUsage":{"m1":{}}}]`,
			exitCode:   1,
			wantResult: "# Analysis\nDone.",
		},
		{
			name:     "non-zero exit with empty result",
			stdout:   `[{"type":"result","result":"","modelUsage":{"m1":{}}}]`,
			exitCode: 1,
			wantErr:  true,
		},
		{
			name:     "non-zero exit with invalid JSON",
			stdout:   `not json`,
			exitCode: 1,
			wantErr:  true,
		},
		{
			name:     "non-zero exit with no stdout",
			stdout:   "",
			exitCode: 1,
			wantErr:  true,
		},
		{
			name:       "zero exit with valid result",
			stdout:     `[{"type":"result","result":"OK","modelUsage":{"m2":{}}}]`,
			exitCode:   0,
			wantResult: "OK",
		},
		{
			name:     "zero exit with empty result",
			stdout:   `[{"type":"result","result":"","modelUsage":{"m2":{}}}]`,
			exitCode: 0,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := fakeClaudeBin(
				t, tt.stdout, tt.exitCode,
			)
			result, err := generateClaude(
				t.Context(), bin, "test", nil,
			)

			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, result.Content)
			assert.Equal(t, "claude", result.Agent)
		})
	}
}

// fakeGeminiBin writes a script that records its argv to an
// args file, then prints stream-json output. This lets tests
// verify both the CLI flags and the parsed result.
func fakeGeminiBin(
	t *testing.T, stdout string, exitCode int,
) (bin, argsFile string) {
	t.Helper()

	return createMockBinary(t, stdout, exitCode, true, "gemini")
}

func fakeGeminiBinWithEnvCapture(
	t *testing.T, stdout string, exitCode int,
) (bin, argsFile, envFile string) {
	t.Helper()

	dir := t.TempDir()
	dataFile := filepath.Join(dir, "stdout.txt")
	require.NoError(t, os.WriteFile(dataFile, []byte(stdout), 0o644))
	argsFile = filepath.Join(dir, "args.txt")
	envFile = filepath.Join(dir, "env.txt")

	if runtime.GOOS == "windows" {
		bin = filepath.Join(dir, "gemini.cmd")
		script := fmt.Sprintf(
			"@echo off\r\n@break > %q\r\n@:write_args\r\n@if \"%%~1\"==\"\" goto done_args\r\n@>> %q echo %%~1\r\n@shift\r\n@goto write_args\r\n@:done_args\r\n@echo %%GEMINI_SANDBOX%%> %q\r\n@type %q\r\n@exit /b %d\r\n",
			argsFile,
			argsFile,
			envFile,
			dataFile,
			exitCode,
		)
		require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
		return bin, argsFile, envFile
	}

	bin = filepath.Join(dir, "gemini")
	script := fmt.Sprintf(
		"#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\nprintf '%%s' \"$GEMINI_SANDBOX\" > %s\ncat %s\nexit %d\n",
		shellQuote(argsFile),
		shellQuote(envFile),
		shellQuote(dataFile),
		exitCode,
	)
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	return bin, argsFile, envFile
}

func TestGenerateGemini_ModelFlag(t *testing.T) {
	streamJSON := `{"type":"message","role":"assistant","content":"Hello"}
{"type":"result","result":"# Analysis"}
`

	bin, argsFile := fakeGeminiBin(t, streamJSON, 0)

	result, err := generateGemini(
		t.Context(), bin, "test prompt", nil,
		AgentConfig{AllowUnsafe: true},
	)
	require.NoError(t, err)

	assert.Equal(t, "# Analysis", result.Content)
	assert.Equal(t, "gemini", result.Agent)
	assert.Equal(t, geminiInsightModel, result.Model)

	// Verify the CLI was invoked with --model flag.
	args := readArgLines(t, argsFile)

	wantArgs := []string{
		"--model", geminiInsightModel,
		"--output-format", "stream-json",
	}
	assert.Equal(t, wantArgs, args)
}

func TestGenerateGemini_RequiresSandboxOrUnsafeOptIn(t *testing.T) {
	bin, _ := fakeGeminiBin(t, "", 0)

	_, err := generateGemini(
		t.Context(), bin, "test prompt", nil,
		AgentConfig{},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "explicit sandbox or unsafe opt-in")
}

func TestGenerateGemini_SetsSandboxEnv(t *testing.T) {
	streamJSON := `{"type":"result","result":"# Analysis"}`
	bin, argsFile, envFile := fakeGeminiBinWithEnvCapture(
		t, streamJSON, 0,
	)

	result, err := generateGemini(
		t.Context(), bin, "test prompt", nil,
		AgentConfig{Sandbox: "sandbox-exec"},
	)
	require.NoError(t, err)
	assert.Equal(t, "# Analysis", result.Content)
	assert.Equal(t, []string{
		"--model", geminiInsightModel,
		"--output-format", "stream-json",
	}, readArgLines(t, argsFile))
	envData, err := os.ReadFile(envFile)
	require.NoError(t, err)
	assert.Equal(t, "sandbox-exec", strings.TrimSpace(string(envData)))
}

func TestGenerateClaude_CancelledContext(t *testing.T) {
	// Pre-cancelled context: cmd.Run fails (runErr != nil)
	// and ctx.Err() != nil → cancellation error.
	bin := fakeClaudeBin(
		t, `[{"type":"result","result":"OK","modelUsage":{"m1":{}}}]`, 0,
	)
	ctx, cancel := context.WithCancel(
		t.Context(),
	)
	cancel()

	_, err := generateClaude(ctx, bin, "test", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cancel")
}

func TestGenerateClaude_SuccessNotDiscarded(t *testing.T) {
	// Successful cmd.Run should return the result even if
	// the context is not fresh (regression test for gating
	// ctx.Err() on runErr != nil).
	bin := fakeClaudeBin(
		t, `[{"type":"result","result":"OK","modelUsage":{"m1":{}}}]`, 0,
	)
	result, err := generateClaude(
		t.Context(), bin, "test", nil,
	)
	require.NoError(t, err)
	assert.Equal(t, "OK", result.Content)
}

func TestParseCLIResult(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantResult string
		wantModel  string
		wantError  bool
	}{
		{
			name:       "array error after other event",
			input:      `[{"type":"system"},{"type":"result","is_error":true,"result":"Not logged in"}]`,
			wantResult: "Not logged in",
			wantError:  true,
		},
		{
			name:       "legacy error",
			input:      `{"result":"Not logged in","is_error":true}`,
			wantResult: "Not logged in",
			wantError:  true,
		},
		{
			name:       "array format with result event",
			input:      `[{"type":"result","result":"# Summary","modelUsage":{"claude-3":{}}}]`,
			wantResult: "# Summary",
			wantModel:  "claude-3",
		},
		{
			name:       "legacy single-object format",
			input:      `{"result":"legacy result","model":"old-model"}`,
			wantResult: "legacy result",
			wantModel:  "old-model",
		},
		{
			name:       "array with no result event",
			input:      `[{"type":"system_prompt","content":"hello"},{"type":"turn","result":""}]`,
			wantResult: "",
			wantModel:  "",
		},
		{
			name:       "empty input",
			input:      ``,
			wantResult: "",
			wantModel:  "",
		},
		{
			name:       "garbage input",
			input:      `not json at all`,
			wantResult: "",
			wantModel:  "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, model, isError := parseCLIResult([]byte(tc.input))
			assert.Equal(t, tc.wantResult, result)
			assert.Equal(t, tc.wantModel, model)
			assert.Equal(t, tc.wantError, isError)
		})
	}
}

func TestGenerateClaude_TruncatesLargeStdoutLogEvent(t *testing.T) {
	largeResult := strings.Repeat("x", claudeStdoutLogMaxBytes*2)
	stdout := fmt.Sprintf(`[{"type":"result","result":%q,"modelUsage":{"m1":{}}}]`, largeResult)
	bin := fakeClaudeBin(t, stdout, 0)

	var logs []LogEvent
	result, err := generateClaude(
		t.Context(),
		bin,
		"test",
		func(ev LogEvent) { logs = append(logs, ev) },
	)
	require.NoError(t, err)
	assert.Equal(t, largeResult, result.Content, "result content was truncated unexpectedly")

	var stdoutLog string
	for _, ev := range logs {
		if ev.Stream == "stdout" {
			stdoutLog = ev.Line
			break
		}
	}
	require.NotEmpty(t, stdoutLog, "expected stdout log event")
	assert.Contains(t, stdoutLog, "[truncated ", "expected truncation marker in stdout log")
	assert.Less(t, len(stdoutLog), len(stdout), "expected truncated stdout log to be smaller than raw payload")
}

func TestPromptArgLimit_SkipsEndpointMode(t *testing.T) {
	assert.Positive(t, PromptArgLimit("copilot", GenerateOptions{}))
	assert.Zero(t, PromptArgLimit("copilot", GenerateOptions{Endpoint: &EndpointConfig{}}))
	assert.Zero(t, PromptArgLimit("claude", GenerateOptions{}))
}

func TestWindowsArgLength(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"", 2},
		{"plain", 5},
		{"two words", 11},
		{`say "hi"`, 12},
		{`x"y`, 4},
		{`a\"b`, 6},
		{`dir\ `, 7},
		{`dir\`, 4},
		{"日本 語", 6},
		{"😀", 2},
	} {
		assert.Equal(t, tc.want, windowsArgLength(tc.in), tc.in)
	}
}

// The test binary also plays an agent CLI and the helper it starts. Both dial
// the test and stay until it hangs up, so a closed connection shows that a
// process is gone.
const (
	fakeAgentRoleEnv    = "AGENTSVIEW_TEST_AGENT_ROLE"
	fakeAgentAddressEnv = "AGENTSVIEW_TEST_AGENT_ADDRESS"

	// hangingAgentRole starts a helper that inherits its output, then waits.
	hangingAgentRole = "hanging"
	// answeringAgentRole answers as Codex, starts such a helper, then exits.
	answeringAgentRole = "answering"
	agentHelperRole    = "helper"

	fakeAgentTimeout = 20 * time.Second
)

func runFakeAgent(role string) {
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", os.Getenv(fakeAgentAddressEnv))
	if err != nil {
		os.Exit(2)
	}
	switch role {
	case hangingAgentRole:
		startAgentHelper()
	case answeringAgentRole:
		fmt.Println(`{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"OK"}}`)
		startAgentHelper()
		return
	case agentHelperRole:
		// Tells the agent that this process has dialed the test.
		fmt.Fprintln(os.Stderr, "ready")
	}
	_, _ = io.Copy(io.Discard, conn)
}

// startAgentHelper starts a helper that inherits this process's stdout.
func startAgentHelper() {
	// The helper outlives this function, so it takes no context.
	child := exec.Command(os.Args[0]) //nolint:noctx // fixed current test executable.
	child.Env = append(os.Environ(), fakeAgentRoleEnv+"="+agentHelperRole)
	child.Stdout = os.Stdout
	ready, err := child.StderrPipe()
	if err != nil {
		os.Exit(2)
	}
	if err := child.Start(); err != nil {
		os.Exit(2)
	}
	if _, err := bufio.NewReader(ready).ReadString('\n'); err != nil {
		os.Exit(2)
	}
}

// startFakeAgent generates an insight with the test binary as the agent in
// role, and returns the connections of the agent and its helper.
func startFakeAgent(
	ctx context.Context, t *testing.T, agent, role string,
) ([]net.Conn, <-chan error, *Result) {
	t.Helper()

	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })
	t.Setenv(fakeAgentRoleEnv, role)
	t.Setenv(fakeAgentAddressEnv, listener.Addr().String())

	result := new(Result)
	done := make(chan error, 1)
	go func() {
		var err error
		*result, err = GenerateStreamWithOptions(ctx, agent, "prompt", nil, GenerateOptions{
			Agents: map[string]AgentConfig{agent: {Binary: os.Args[0], AllowUnsafe: true}},
		})
		done <- err
	}()

	conns := make([]net.Conn, 2)
	for i := range conns {
		require.NoError(t, listener.SetDeadline(time.Now().Add(fakeAgentTimeout)))
		conn, err := listener.Accept()
		require.NoError(t, err)
		// Hanging up ends a process that is still running.
		t.Cleanup(func() { _ = conn.Close() })
		conns[i] = conn
	}
	return conns, done, result
}

func waitForInsight(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(fakeAgentTimeout):
		require.FailNow(t, "insight generation did not return")
		return nil
	}
}

func requireProcessesGone(t *testing.T, conns []net.Conn) {
	t.Helper()
	for _, conn := range conns {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(fakeAgentTimeout)))
		// A killed process ends its connection with EOF or a reset.
		_, err := conn.Read(make([]byte, 1))
		require.Error(t, err)
		require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "a process is still running")
	}
}

func TestGenerateStreamWithOptions_CancelStopsAgentAndItsHelpers(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "copilot", "gemini", "kiro"} {
		t.Run(agent, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conns, done, _ := startFakeAgent(ctx, t, agent, hangingAgentRole)

			cancel()

			require.Error(t, waitForInsight(t, done))
			requireProcessesGone(t, conns)
		})
	}
}

func TestGenerateStreamWithOptions_KeepsAnswerWhenHelperHoldsOutput(t *testing.T) {
	conns, done, result := startFakeAgent(t.Context(), t, "codex", answeringAgentRole)

	require.NoError(t, waitForInsight(t, done))
	assert.Equal(t, "OK", result.Content)
	requireProcessesGone(t, conns)
}

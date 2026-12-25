package server

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func canonicalTestDir(path string) string {
	if path == "" {
		return ""
	}
	if normalized := normalizeCursorDir(path); normalized != "" {
		return normalized
	}
	return filepath.Clean(path)
}

func assertSameDir(t *testing.T, label, got, want string) {
	t.Helper()
	got = canonicalTestDir(got)
	want = canonicalTestDir(want)
	assert.Equal(t, want, got, label)
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"simple uuid", "abc-123-def", "abc-123-def"},
		{"alphanumeric", "session42", "session42"},
		{"with colon", "a:b", "'a:b'"},
		{"with spaces", "has space", "'has space'"},
		{"with single quote", "it's", `'it'"'"'s'`},
		{"command injection attempt", "$(whoami)", "'$(whoami)'"},
		{"backtick injection", "`rm -rf /`", "'`rm -rf /`'"},
		{"semicolon", "id;rm -rf /", "'id;rm -rf /'"},
		{"pipe", "id|cat", "'id|cat'"},
		{"empty passthrough", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shellQuote(tt.in)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResumeCommandAugureCode(t *testing.T) {
	t.Parallel()
	assert.True(t, resumeAgentNeedsModel("augure-code"))

	// Model selection mirrors the frontend: codex-shaped -m flag,
	// omitted when the session has no eligible model usage.
	cmd := resumeCommand("augure-code", resumeAgents["augure-code"], "sess-1", "")
	assert.Equal(t, "augure resume sess-1", cmd)

	cmd = resumeCommand("augure-code", resumeAgents["augure-code"], "run-1", "ossington-5")
	assert.Equal(t, "augure resume run-1 -m ossington-5", cmd)
}

func TestResumeCommandOpenInterpreter(t *testing.T) {
	t.Parallel()
	assert.True(t, resumeAgentNeedsModel("open-interpreter"))

	tmpl := resumeAgents["open-interpreter"]
	assert.Equal(t, "interpreter resume sess-1",
		resumeCommand("open-interpreter", tmpl, "sess-1", ""))
	assert.Equal(t, "interpreter resume run-1 -m 'glm-5.2'",
		resumeCommand("open-interpreter", tmpl, "run-1", "glm-5.2"))
}

func TestResumeCommandAltSession(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "gemini --resume abc", resumeCommand("gemini", resumeAgents["gemini"], "abc_alt-0a1b2c3d4e5f6a7b", ""))
	assert.Equal(t, "gemini --resume abc_alt-notahash", resumeCommand("gemini", resumeAgents["gemini"], "abc_alt-notahash", ""))
	assert.Equal(t, "amp --resume abc_alt-0a1b2c3d4e5f6a7b", resumeCommand("amp", resumeAgents["amp"], "abc_alt-0a1b2c3d4e5f6a7b", ""))
}

func TestResumeCommandCopilotSubagent(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "copilot --resume=parent", resumeCommand("copilot", resumeAgents["copilot"], "parent:subagent:worker", ""))
}

func TestResumeCommandCodexRevertPage(t *testing.T) {
	const (
		thread = "11111111-1111-4111-8111-111111111111"
		fork   = thread + "-22222222-2222-4222-8222-222222222222"
		page   = thread + "_22222222-2222-4222-8222-222222222222"
	)
	tests := []struct {
		name  string
		agent string
		rawID string
		want  string
	}{
		{"Claude fork resumes its root", "claude", fork, "claude --resume " + thread},
		{"Gemini keeps fork-shaped id", "gemini", fork, "gemini --resume " + fork},
		{"codex page resumes its thread", "codex", page, "codex resume " + thread},
		{"traex page resumes its thread", "traex", page, "traex resume " + thread},
		{"augure page resumes its thread", "augure-code", page, "augure resume " + thread},
		{"open interpreter page resumes its thread", "open-interpreter", page, "interpreter resume " + thread},
		{"plain codex thread", "codex", thread, "codex resume " + thread},
		{"augure underscore id", "augure-code", "run_1", "augure resume run_1"},
		{"other agent keeps page-shaped id", "claude", page, "claude --resume " + page},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resumeCommand(tt.agent, resumeAgents[tt.agent], tt.rawID, ""))
		})
	}
}

func TestCommandWithDir(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ dir, want string }{
		{"/work/it's", `cd '/work/it'"'"'s' && agy`},
		{`C:\work\it's`, `Set-Location -LiteralPath 'C:\work\it''s' -ErrorAction Stop; agy`},
		{`\\server\share`, `Set-Location -LiteralPath '\\server\share' -ErrorAction Stop; agy`},
	} {
		assert.Equal(t, tc.want, commandWithDir("agy", tc.dir))
	}
}

func TestCommandWithCleanup(t *testing.T) {
	t.Parallel()
	assert.Equal(t,
		"claude < prompt.txt; rm -f -- 'prompt.txt'",
		commandWithCleanup("claude < prompt.txt", "prompt.txt"),
	)
	assert.Equal(t,
		"claude < prompt.txt",
		commandWithCleanup("claude < prompt.txt", ""),
	)
}

func TestClaudeMessagePointResponseCommandUsesPOSIXShellOffWindows(
	t *testing.T,
) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths")
	}
	cwd := t.TempDir()
	promptPath := filepath.Join(t.TempDir(), "prompt file.txt")

	got := claudeMessagePointResponseCommand(promptPath, true, cwd, "linux")

	want := "cd " + shellQuote(cwd) + " && claude --dangerously-skip-permissions < " +
		shellQuote(promptPath) + "; rm -f -- " + shellQuote(promptPath)
	assert.Equal(t, want, got)
}

func TestClaudeMessagePointResponseCommandUsesPowerShellOnWindows(
	t *testing.T,
) {
	promptPath := `C:\Users\Ada\AppData\Local\Temp\prompt's file.txt`
	cwd := `C:\Users\Ada\source\agentsview`

	got := claudeMessagePointResponseCommand(
		promptPath, true, cwd, "windows",
	)

	const prefix = "powershell.exe -NoProfile -EncodedCommand "
	require.True(t, strings.HasPrefix(got, prefix), "command = %q", got)
	assert.NotContains(t, got, " < ")
	assert.NotContains(t, got, "rm -f --")

	script := decodePowerShellEncodedCommandForTest(
		t, strings.TrimPrefix(got, prefix),
	)
	assert.Contains(t, script,
		"Set-Location -LiteralPath 'C:\\Users\\Ada\\source\\agentsview'")
	assert.Contains(t, script,
		"Get-Content -Raw -Encoding UTF8 -LiteralPath "+
			"'C:\\Users\\Ada\\AppData\\Local\\Temp\\prompt''s file.txt' | "+
			"& 'claude' --dangerously-skip-permissions")
	assert.Contains(t, script,
		"Remove-Item -LiteralPath "+
			"'C:\\Users\\Ada\\AppData\\Local\\Temp\\prompt''s file.txt' "+
			"-Force -ErrorAction SilentlyContinue")
	assert.NotContains(t, script, " < ")
	assert.NotContains(t, script, "rm -f --")
	assert.True(t, strings.HasPrefix(script,
		"$OutputEncoding = [System.Text.UTF8Encoding]::new($false); "+
			"$ErrorActionPreference = 'Stop'; "))
	assert.Contains(t, script, "; if ($LASTEXITCODE -eq 0) { Remove-Item")
	assert.Less(t, strings.Index(script, "& 'claude'"),
		strings.Index(script, "Remove-Item"))
	assert.NotContains(t, script, "finally")
}

func decodePowerShellEncodedCommandForTest(
	t *testing.T, encoded string,
) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	require.Zero(t, len(raw)%2, "UTF-16LE byte length must be even")

	codeUnits := make([]uint16, len(raw)/2)
	for i := range codeUnits {
		codeUnits[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(codeUnits))
}

func TestClaudeMessagePointPromptPathIsUniquePerLaunch(t *testing.T) {
	t.Parallel()
	first, err := claudeMessagePointPromptPath("sess-1", 2)
	require.NoError(t, err)
	second, err := claudeMessagePointPromptPath("sess-1", 2)
	require.NoError(t, err)
	assert.NotEqual(t, first, second)
}

func TestDetectTerminalLinux_NoTerminal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux-only terminal detection")
	}
	// Empty PATH and no $TERMINAL — no terminal should be found.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("TERMINAL", "")
	_, _, _, err := detectTerminalLinux("echo test")
	assert.Error(t, err, "expected error with empty PATH")
}

func TestDetectTerminalLinux_EnvTerminal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux-only terminal detection")
	}
	// Create a fake terminal binary on PATH.
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "myterm")
	require.NoError(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", binDir)
	t.Setenv("TERMINAL", "myterm")

	bin, args, name, err := detectTerminalLinux("echo hello")
	require.NoError(t, err)
	assert.Equal(t, fakeBin, bin)
	assert.Equal(t, "myterm", name)
	assert.NotEmpty(t, args, "expected non-empty args")
}

func TestDetectTerminalLinux_EnvTerminalWithArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux-only terminal detection")
	}
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "kitty")
	require.NoError(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", binDir)
	t.Setenv("TERMINAL", "kitty --single-instance")

	bin, args, name, err := detectTerminalLinux("echo hello")
	require.NoError(t, err)
	assert.Equal(t, fakeBin, bin)
	assert.Equal(t, "kitty", name)
	// Should have --single-instance prepended before template args.
	require.GreaterOrEqual(t, len(args), 2,
		"args = %v, want --single-instance as first arg", args)
	assert.Equal(t, "--single-instance", args[0],
		"args = %v, want --single-instance as first arg", args)
}

func TestLaunchClaudeDesktop(t *testing.T) {
	tests := []struct {
		name      string
		sessionID string
		cwd       string
		wantArg   string
	}{
		{
			name:      "simple session id",
			sessionID: "abc-123",
			cwd:       "",
			wantArg:   "claude://resume?session=abc-123",
		},
		{
			name:      "session id with cwd",
			sessionID: "abc-123",
			cwd:       "/Users/test/project",
			wantArg:   "claude://resume?session=abc-123&cwd=%2FUsers%2Ftest%2Fproject",
		},
		{
			name:      "cwd with spaces",
			sessionID: "sess-1",
			cwd:       "/Users/test/my project",
			wantArg:   "claude://resume?session=sess-1&cwd=%2FUsers%2Ftest%2Fmy+project",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := launchClaudeDesktop(t.Context(), tt.sessionID, tt.cwd)
			require.NotEmpty(t, cmd.Path,
				"expected non-empty command path")
			// The command should be "open <url>".
			args := cmd.Args
			require.Len(t, args, 2,
				"args = %v, want 2 elements", args)
			assert.Equal(t, tt.wantArg, args[1])
		})
	}
}

func TestReadSessionCwd_LargeLine(t *testing.T) {
	t.Parallel()
	// Verify that readSessionCwd handles lines larger than the
	// old 2MB scanner limit without losing the cwd field.
	dir := t.TempDir()
	cwdDir := filepath.Join(dir, "project")
	require.NoError(t, os.Mkdir(cwdDir, 0o755))

	cwdJSON, _ := json.Marshal(cwdDir)
	// Build a 3MB padding string to exceed the old scanner limit.
	padding := strings.Repeat("x", 3*1024*1024)
	line := `{"cwd":` + string(cwdJSON) +
		`,"big":"` + padding + `"}` + "\n"

	sessionFile := filepath.Join(dir, "session.jsonl")
	require.NoError(t, os.WriteFile(sessionFile, []byte(line), 0o644))

	got := readSessionCwd(sessionFile)
	assert.Equal(t, cwdDir, got)
}

func TestReadSessionCwd_CopilotFormat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cwdDir := filepath.Join(dir, "project")
	require.NoError(t, os.Mkdir(cwdDir, 0o755))

	cwdJSON, _ := json.Marshal(cwdDir)
	line := `{"type":"session.start","data":{"sessionId":"abc","context":{"cwd":` +
		string(cwdJSON) + `}}}` + "\n"

	sessionFile := filepath.Join(dir, "session.jsonl")
	require.NoError(t, os.WriteFile(sessionFile, []byte(line), 0o644))

	got := readSessionCwd(sessionFile)
	assert.Equal(t, cwdDir, got)
}

func TestReadCursorLastWorkingDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	workspaceDir := filepath.Join(dir, "project")
	lastDir := filepath.Join(workspaceDir, "frontend")
	require.NoError(t, os.MkdirAll(lastDir, 0o755))

	firstJSON, _ := json.Marshal(workspaceDir)
	lastJSON, _ := json.Marshal(lastDir)
	sessionFile := filepath.Join(dir, "cursor.jsonl")
	content := "" +
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"ReadFile","input":{"path":"/tmp/file.txt"}}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` + string(firstJSON) + `}}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":"relative/path"}}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","parameters":{"command":"pwd","working_directory":` + string(lastJSON) + `}}]}}` + "\n"
	require.NoError(t, os.WriteFile(sessionFile, []byte(content), 0o644))

	got := readCursorLastWorkingDir(sessionFile)
	assertSameDir(t, "readCursorLastWorkingDir()", got, lastDir)
}

func TestCursorProjectDirNameFromTranscriptPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "flat transcript",
			path: filepath.Join(
				"/tmp", ".cursor", "projects",
				"Users-alice-code-my-app",
				"agent-transcripts", "sess.jsonl",
			),
			want: "Users-alice-code-my-app",
		},
		{
			name: "nested transcript",
			path: filepath.Join(
				"/tmp", ".cursor", "projects",
				"Users-alice-code-my-app",
				"agent-transcripts", "sess", "sess.jsonl",
			),
			want: "Users-alice-code-my-app",
		},
		{
			name: "missing agent transcripts ancestor",
			path: filepath.Join(
				"/tmp", ".cursor", "projects",
				"Users-alice-code-my-app", "other", "sess.jsonl",
			),
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cursorProjectDirNameFromTranscriptPath(tt.path)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveCursorProjectDirNameFromRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	want := filepath.Join(
		root, "Users", "alice", "code", "li",
		"project-cache-hdfs",
	)
	require.NoError(t, os.MkdirAll(want, 0o755))
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "Users", "alice", "code", "li"),
		0o755,
	))
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "Users", "alice", "code", "li", "project"),
		0o755,
	))

	got := resolveCursorProjectDirNameFromRoot(
		root, "Users-alice-code-li-project-cache-hdfs",
	)
	assert.Equal(t, want, got)
}

func TestResolveCursorProjectDirNameFromRootMatchesUnderscoreComponents(
	t *testing.T,
) {
	root := t.TempDir()
	want := filepath.Join(
		root, "Users", "alice", "code", "li",
		"project_cache_hdfs",
	)
	require.NoError(t, os.MkdirAll(want, 0o755))

	got := resolveCursorProjectDirNameFromRoot(
		root, "Users-alice-code-li-project-cache-hdfs",
	)
	assert.Equal(t, want, got)
}

func TestResolveCursorProjectDirFromSessionFileDetectsAmbiguity(
	t *testing.T,
) {
	root := t.TempDir()
	want := filepath.Join(
		root, "Users", "alice", "code", "li-tools",
	)
	require.NoError(t, os.MkdirAll(want, 0o755))
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "Users", "alice", "code", "li", "tools"),
		0o755,
	))

	filePath := filepath.Join(
		root, ".cursor", "projects",
		"Users-alice-code-li-tools",
		"agent-transcripts", "sess", "sess.jsonl",
	)
	dirName := cursorProjectDirNameFromTranscriptPath(filePath)
	matches := resolveCursorProjectDirNameFromRootMatches(
		root, dirName, "", 2,
	)
	got := ""
	if len(matches) > 0 {
		got = matches[0]
	}
	ambiguous := len(matches) > 1
	assert.Equal(t, want, got)
	assert.True(t, ambiguous, "expected ambiguous transcript path")
}

func TestResolveCursorProjectDirFromSessionFileUnambiguous(
	t *testing.T,
) {
	root := t.TempDir()
	want := filepath.Join(
		root, "Users", "alice", "code", "li-openhouse",
	)
	require.NoError(t, os.MkdirAll(want, 0o755))

	filePath := filepath.Join(
		root, ".cursor", "projects",
		"Users-alice-code-li-openhouse",
		"agent-transcripts", "sess", "sess.jsonl",
	)
	dirName := cursorProjectDirNameFromTranscriptPath(filePath)
	matches := resolveCursorProjectDirNameFromRootMatches(
		root, dirName, "", 2,
	)
	got := ""
	if len(matches) > 0 {
		got = matches[0]
	}
	ambiguous := len(matches) > 1
	assert.Equal(t, want, got)
	assert.False(t, ambiguous, "expected unambiguous transcript path")
}

func TestResolveCursorProjectDirNameFromRootBacktracksOnDeadEnd(
	t *testing.T,
) {
	root := t.TempDir()
	want := filepath.Join(
		root, "Users", "alice", "code", "li", "tools-app",
	)
	require.NoError(t, os.MkdirAll(want, 0o755))
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "Users", "alice", "code", "li-tools"),
		0o755,
	))

	got := resolveCursorProjectDirNameFromRoot(
		root, "Users-alice-code-li-tools-app",
	)
	assert.Equal(t, want, got)
}

func TestResolveCursorProjectDirNameFromRootHintPrefersContainingPath(
	t *testing.T,
) {
	root := t.TempDir()
	want := filepath.Join(
		root, "Users", "alice", "code", "li", "tools",
	)
	hint := filepath.Join(want, "frontend")
	require.NoError(t, os.MkdirAll(hint, 0o755))
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "Users", "alice", "code", "li-tools"),
		0o755,
	))

	got := resolveCursorProjectDirNameFromRootHint(
		root, "Users-alice-code-li-tools", hint,
	)
	assert.Equal(t, want, got)
}

func TestResolveCursorProjectDirNameFromRootHintStaleReturnsEmpty(
	t *testing.T,
) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "Users", "alice", "code", "li-tools"),
		0o755,
	))
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "Users", "alice", "code", "li", "tools"),
		0o755,
	))

	staleHint := filepath.Join(root, "unrelated")
	require.NoError(t, os.MkdirAll(staleHint, 0o755))

	got := resolveCursorProjectDirNameFromRootHint(
		root, "Users-alice-code-li-tools", staleHint,
	)
	assert.Empty(t, got, "with stale hint = %q, want empty", got)
}

func TestResolveCursorProjectDirNameFromRootHintSymlinkMatch(
	t *testing.T,
) {
	root := t.TempDir()

	// Real project with a hint subdir.
	realProject := filepath.Join(root, "repos", "li-tools")
	hintDir := filepath.Join(realProject, "src")
	require.NoError(t, os.MkdirAll(hintDir, 0o755))
	// Second ambiguous path.
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "repos", "li", "tools"),
		0o755,
	))

	// Symlink: root/code -> root/repos. The DFS walks through
	// the symlink but the hint uses the resolved real path.
	if err := os.Symlink(
		filepath.Join(root, "repos"),
		filepath.Join(root, "code"),
	); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	got := resolveCursorProjectDirNameFromRootHint(
		root, "code-li-tools", hintDir,
	)
	assertSameDir(t, "result", got, realProject)
}

func TestResolveSessionDir(t *testing.T) {
	// Create a real temp directory for the "absolute path" cases.
	tmpDir := t.TempDir()

	// Create a session file with a cwd field.
	sessionFile := filepath.Join(tmpDir, "session.jsonl")
	cwdDir := filepath.Join(tmpDir, "project")
	require.NoError(t, os.Mkdir(cwdDir, 0o755))
	cwdJSON, _ := json.Marshal(cwdDir)
	content := `{"cwd":` + string(cwdJSON) + `}` + "\n"
	require.NoError(t, os.WriteFile(sessionFile, []byte(content), 0o644))

	kiroStoreDir := filepath.Join(tmpDir, "kiro-store")
	require.NoError(t, os.Mkdir(kiroStoreDir, 0o755))
	kiroProjectDir := filepath.Join(tmpDir, "kiro-project")
	require.NoError(t, os.Mkdir(kiroProjectDir, 0o755))
	kiroVirtualPath := filepath.Join(kiroStoreDir, "data.sqlite3") + "#sqlite-session"

	hashPathDir := filepath.Join(tmpDir, "project#dev")
	hashPathCwd := filepath.Join(hashPathDir, "workspace")
	require.NoError(t, os.MkdirAll(hashPathCwd, 0o755))
	hashPathSessionFile := filepath.Join(hashPathDir, "session.jsonl")
	hashPathCwdJSON, _ := json.Marshal(hashPathCwd)
	hashPathContent := `{"cwd":` + string(hashPathCwdJSON) + `}` + "\n"
	require.NoError(t, os.WriteFile(
		hashPathSessionFile, []byte(hashPathContent), 0o644,
	))

	cursorProject := filepath.Join(
		tmpDir, "workspace-root", "li-openhouse",
	)
	require.NoError(t, os.MkdirAll(cursorProject, 0o755))
	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects",
		encodeCursorProjectPathForTest(cursorProject),
		"agent-transcripts", "cursor-sess",
		"cursor-sess.jsonl",
	)
	require.NoError(t, os.MkdirAll(
		filepath.Dir(cursorTranscript), 0o755,
	))
	require.NoError(t, os.WriteFile(cursorTranscript, []byte("{}\n"), 0o644))
	cursorLastDir := filepath.Join(cursorProject, "frontend")
	require.NoError(t, os.MkdirAll(cursorLastDir, 0o755))
	cursorLastDirJSON, _ := json.Marshal(cursorLastDir)
	cursorTranscriptWithLastDir := filepath.Join(
		tmpDir, ".cursor", "projects",
		encodeCursorProjectPathForTest(cursorProject),
		"agent-transcripts", "cursor-sess-last",
		"cursor-sess-last.jsonl",
	)
	require.NoError(t, os.MkdirAll(
		filepath.Dir(cursorTranscriptWithLastDir), 0o755,
	))
	lastDirContent := `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` +
		string(cursorLastDirJSON) + `}}]}}` + "\n"
	require.NoError(t, os.WriteFile(
		cursorTranscriptWithLastDir, []byte(lastDirContent), 0o644,
	))

	tests := []struct {
		name    string
		session *db.Session
		want    string
	}{
		{
			name: "absolute project path",
			session: &db.Session{
				Project: tmpDir,
			},
			want: tmpDir,
		},
		{
			name: "relative project name returns empty",
			session: &db.Session{
				Project: "my-repo",
			},
			want: "",
		},
		{
			name: "nil file_path with relative project",
			session: &db.Session{
				Project:  "my-repo",
				FilePath: nil,
			},
			want: "",
		},
		{
			name: "file_path with cwd in session file",
			session: &db.Session{
				Project:  "my-repo",
				FilePath: &sessionFile,
			},
			want: cwdDir,
		},
		{
			name: "file_path takes precedence over project",
			session: &db.Session{
				Project:  tmpDir,
				FilePath: &sessionFile,
			},
			want: cwdDir,
		},
		{
			name: "file_path takes precedence over cached cwd",
			session: &db.Session{
				Cwd:      tmpDir,
				FilePath: &sessionFile,
			},
			want: cwdDir,
		},
		{
			name: "nonexistent file_path falls back to project",
			session: func() *db.Session {
				bad := "/nonexistent/session.jsonl"
				return &db.Session{
					Project:  tmpDir,
					FilePath: &bad,
				}
			}(),
			want: tmpDir,
		},
		{
			name: "kiro sqlite virtual path uses cached cwd not storage dir",
			session: &db.Session{
				Agent:    "kiro",
				Cwd:      kiroProjectDir,
				Project:  kiroStoreDir,
				FilePath: &kiroVirtualPath,
			},
			want: kiroProjectDir,
		},
		{
			name: "real file path with hash still reads embedded cwd",
			session: &db.Session{
				Cwd:      tmpDir,
				FilePath: &hashPathSessionFile,
			},
			want: hashPathCwd,
		},
		{
			name: "cursor transcript path resolves workspace dir",
			session: &db.Session{
				Agent:    "cursor",
				Project:  cursorProject,
				FilePath: &cursorTranscript,
			},
			want: cursorProject,
		},
		{
			name: "cursor transcript with last shell dir still resolves workspace",
			session: &db.Session{
				Agent:    "cursor",
				Project:  cursorProject,
				FilePath: &cursorTranscriptWithLastDir,
			},
			want: cursorProject,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveSessionDir(tt.session)
			if tt.want == "" {
				assert.Empty(t, got,
					"resolveSessionDir() = %q, want empty", got)
				return
			}
			assert.Equal(t,
				canonicalTestDir(tt.want),
				canonicalTestDir(got),
				"resolveSessionDir()",
			)
		})
	}
}

func TestResolveResumeDir(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	cursorProject := filepath.Join(
		tmpDir, "workspace-root", "li-openhouse",
	)
	cursorLastDir := filepath.Join(cursorProject, "frontend")
	require.NoError(t, os.MkdirAll(cursorLastDir, 0o755))

	cursorLastDirJSON, _ := json.Marshal(cursorLastDir)
	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects",
		encodeCursorProjectPathForTest(cursorProject),
		"agent-transcripts", "cursor-sess-last",
		"cursor-sess-last.jsonl",
	)
	require.NoError(t, os.MkdirAll(
		filepath.Dir(cursorTranscript), 0o755,
	))
	lastDirContent := `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` +
		string(cursorLastDirJSON) + `}}]}}` + "\n"
	require.NoError(t, os.WriteFile(
		cursorTranscript, []byte(lastDirContent), 0o644,
	))

	got := resolveResumeDir(&db.Session{
		Agent:    "cursor",
		Project:  "li_openhouse",
		FilePath: &cursorTranscript,
	})
	assertSameDir(t, "resolveResumeDir()", got, cursorLastDir)
}

func TestResolveCursorWorkspaceDirUsesLastWorkingDirHint(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	cursorProject := filepath.Join(
		tmpDir, "workspace-root", "li", "tools",
	)
	cursorLastDir := filepath.Join(cursorProject, "frontend")
	require.NoError(t, os.MkdirAll(cursorLastDir, 0o755))
	require.NoError(t, os.MkdirAll(
		filepath.Join(tmpDir, "workspace-root", "li-tools"),
		0o755,
	))

	cursorLastDirJSON, _ := json.Marshal(cursorLastDir)
	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects",
		encodeCursorProjectPathForTest(cursorProject),
		"agent-transcripts", "cursor-sess-last",
		"cursor-sess-last.jsonl",
	)
	require.NoError(t, os.MkdirAll(
		filepath.Dir(cursorTranscript), 0o755,
	))
	lastDirContent := `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` +
		string(cursorLastDirJSON) + `}}]}}` + "\n"
	require.NoError(t, os.WriteFile(
		cursorTranscript, []byte(lastDirContent), 0o644,
	))

	got := resolveCursorWorkspaceDirWithHint(
		&db.Session{
			Agent:    "cursor",
			Project:  cursorProject,
			FilePath: &cursorTranscript,
		},
		func() string { return cursorLastDir },
	)
	assertSameDir(t, "resolveCursorWorkspaceDirWithHint()", got, cursorProject)
}

func TestResolveCursorWorkspaceDirAmbiguousWithoutHintReturnsEmpty(
	t *testing.T,
) {
	tmpDir := t.TempDir()

	// Create two paths that decode from the same encoded name.
	pathA := filepath.Join(tmpDir, "li-tools")
	pathB := filepath.Join(tmpDir, "li", "tools")
	require.NoError(t, os.MkdirAll(pathA, 0o755))
	require.NoError(t, os.MkdirAll(pathB, 0o755))

	encoded := encodeCursorProjectPathForTest(pathA)
	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects",
		encoded,
		"agent-transcripts", "cursor-sess",
		"cursor-sess.jsonl",
	)

	got := resolveCursorWorkspaceDir(&db.Session{
		Agent:    "cursor",
		Project:  "li_tools", // Not absolute — no hint.
		FilePath: &cursorTranscript,
	})
	assert.Empty(t, got,
		"resolveCursorWorkspaceDir() = %q, want empty "+
			"(ambiguous without hint)", got)
}

func TestResolveCursorWorkspaceDirStaleHintReturnsEmpty(
	t *testing.T,
) {
	tmpDir := t.TempDir()

	pathA := filepath.Join(tmpDir, "li-tools")
	pathB := filepath.Join(tmpDir, "li", "tools")
	require.NoError(t, os.MkdirAll(pathA, 0o755))
	require.NoError(t, os.MkdirAll(pathB, 0o755))

	// Stale hint: exists on disk but not under either candidate.
	staleDir := filepath.Join(tmpDir, "unrelated-project")
	require.NoError(t, os.MkdirAll(staleDir, 0o755))

	encoded := encodeCursorProjectPathForTest(pathA)
	staleDirJSON, _ := json.Marshal(staleDir)
	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects",
		encoded,
		"agent-transcripts", "cursor-sess",
		"cursor-sess.jsonl",
	)
	require.NoError(t, os.MkdirAll(
		filepath.Dir(cursorTranscript), 0o755,
	))
	content := `{"role":"assistant","message":{"content":[` +
		`{"type":"tool_use","name":"Shell","input":{` +
		`"command":"pwd","working_directory":` +
		string(staleDirJSON) + `}}]}}` + "\n"
	require.NoError(t, os.WriteFile(
		cursorTranscript, []byte(content), 0o644,
	))

	got := resolveCursorWorkspaceDirWithHint(
		&db.Session{
			Agent:    "cursor",
			Project:  "li_tools",
			FilePath: &cursorTranscript,
		},
		func() string { return staleDir },
	)
	assert.Empty(t, got,
		"resolveCursorWorkspaceDirWithHint() with stale hint = %q, want empty",
		got)
}

func TestResolveSessionDirDoesNotUseCursorLastWorkingDirHint(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	pathA := filepath.Join(tmpDir, "li-tools")
	pathB := filepath.Join(tmpDir, "li", "tools")
	lastDir := filepath.Join(pathA, "frontend")
	require.NoError(t, os.MkdirAll(lastDir, 0o755))
	require.NoError(t, os.MkdirAll(pathB, 0o755))

	encoded := encodeCursorProjectPathForTest(pathA)
	lastDirJSON, _ := json.Marshal(lastDir)
	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects", encoded,
		"agent-transcripts", "cursor-sess", "cursor-sess.jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(cursorTranscript), 0o755))
	require.NoError(t, os.WriteFile(cursorTranscript, []byte(
		`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":`+
			string(lastDirJSON)+`}}]}}`+"\n",
	), 0o644))

	got := resolveSessionDir(&db.Session{
		Agent:    "cursor",
		Project:  "li_tools",
		FilePath: &cursorTranscript,
	})
	assert.Empty(t, got,
		"non-resume session directory lookup must keep passive ambiguity")
}

func TestResolveCursorWorkspaceDirWithoutTranscriptContents(
	t *testing.T,
) {
	tmpDir := t.TempDir()

	cursorProject := filepath.Join(
		tmpDir, "workspace-root", "li-openhouse",
	)
	require.NoError(t, os.MkdirAll(cursorProject, 0o755))

	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects",
		encodeCursorProjectPathForTest(cursorProject),
		"agent-transcripts", "cursor-sess",
		"cursor-sess.jsonl",
	)

	got := resolveCursorWorkspaceDir(&db.Session{
		Agent:    "cursor",
		Project:  cursorProject,
		FilePath: &cursorTranscript,
	})
	assertSameDir(t, "resolveCursorWorkspaceDir()", got, cursorProject)
}

func TestResolveCursorResumePathsUsesProvidedLastWorkingDir(
	t *testing.T,
) {
	tmpDir := t.TempDir()

	cursorProject := filepath.Join(
		tmpDir, "workspace-root", "li", "tools",
	)
	cursorLastDir := filepath.Join(cursorProject, "frontend")
	require.NoError(t, os.MkdirAll(cursorLastDir, 0o755))
	require.NoError(t, os.MkdirAll(
		filepath.Join(tmpDir, "workspace-root", "li-tools"),
		0o755,
	))

	cursorTranscript := filepath.Join(
		tmpDir, ".cursor", "projects",
		encodeCursorProjectPathForTest(cursorProject),
		"agent-transcripts", "cursor-sess-last",
		"cursor-sess-last.jsonl",
	)

	launchDir, workspaceDir := resolveCursorResumePaths(
		&db.Session{
			Agent:    "cursor",
			Project:  cursorProject,
			FilePath: &cursorTranscript,
		},
		cursorLastDir,
	)
	assertSameDir(t, "launchDir", launchDir, cursorLastDir)
	assertSameDir(t, "workspaceDir", workspaceDir, cursorProject)
}

func TestResolveCursorResumePathsUsesStoredWorkspace(t *testing.T) {
	t.Parallel()
	workspaceDir := t.TempDir()
	lastCwd := filepath.Join(workspaceDir, "frontend")
	require.NoError(t, os.MkdirAll(lastCwd, 0o755))

	launchDir, gotWorkspaceDir := resolveCursorResumePaths(
		&db.Session{
			Agent: "cursor",
			Cwd:   workspaceDir,
		},
		lastCwd,
	)
	assertSameDir(t, "launchDir", launchDir, lastCwd)
	assertSameDir(t, "workspaceDir", gotWorkspaceDir, workspaceDir)
}

func TestResolveCursorResumePathsFallbackWorkspaceToLastWorkingDir(
	t *testing.T,
) {
	lastCwd := filepath.Join(t.TempDir(), "frontend")
	require.NoError(t, os.MkdirAll(lastCwd, 0o755))

	launchDir, workspaceDir := resolveCursorResumePaths(
		&db.Session{
			Agent:    "cursor",
			Project:  "li_tools",
			FilePath: nil,
		},
		lastCwd,
	)
	assertSameDir(t, "launchDir", launchDir, lastCwd)
	assert.Empty(t, workspaceDir,
		"a raw tool working directory is a launch hint, not workspace identity")
}

func TestResolveResumeDirCanonicalizesSymlink(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	realProject := filepath.Join(tmpDir, "repos", "openhouse")
	require.NoError(t, os.MkdirAll(realProject, 0o755))
	cacheDir := filepath.Join(tmpDir, "project_cache_hdfs")
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	linkProject := filepath.Join(cacheDir, "openhouse")
	if err := os.Symlink(realProject, linkProject); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	linkJSON, _ := json.Marshal(linkProject)
	sessionFile := filepath.Join(tmpDir, "cursor-symlink.jsonl")
	content := `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"pwd","working_directory":` +
		string(linkJSON) + `}}]}}` + "\n"
	require.NoError(t, os.WriteFile(sessionFile, []byte(content), 0o644))

	got := resolveResumeDir(&db.Session{
		Agent:    "cursor",
		Project:  "li_openhouse",
		FilePath: &sessionFile,
	})
	assertSameDir(t, "resolveResumeDir()", got, realProject)
}

func TestResolveSessionDirCursorProjectFallbackCanonicalizesSymlink(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()

	realProject := filepath.Join(tmpDir, "repos", "openhouse")
	require.NoError(t, os.MkdirAll(realProject, 0o755))
	cacheDir := filepath.Join(tmpDir, "project_cache_hdfs")
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	linkProject := filepath.Join(cacheDir, "openhouse")
	if err := os.Symlink(realProject, linkProject); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	got := resolveSessionDir(&db.Session{
		Agent:   "cursor",
		Project: linkProject,
	})
	assertSameDir(t, "resolveSessionDir()", got, realProject)
}

func TestResumeLaunchCwd(t *testing.T) {
	cwd := t.TempDir()

	tests := []struct {
		name     string
		agent    string
		openerID string
		goos     string
		want     string
	}{
		{
			name:     "claude keeps cwd for auto darwin launch",
			agent:    "claude",
			openerID: "auto",
			goos:     "darwin",
			want:     cwd,
		},
		{
			name:     "cursor auto darwin launch keeps cwd",
			agent:    "cursor",
			openerID: "auto",
			goos:     "darwin",
			want:     cwd,
		},
		{
			name:     "cursor iterm2 darwin launch keeps cwd",
			agent:    "cursor",
			openerID: "iterm2",
			goos:     "darwin",
			want:     cwd,
		},
		{
			name:     "cursor terminal darwin launch keeps cwd",
			agent:    "cursor",
			openerID: "terminal",
			goos:     "darwin",
			want:     cwd,
		},
		{
			name:     "cursor ghostty darwin launch keeps cwd",
			agent:    "cursor",
			openerID: "ghostty",
			goos:     "darwin",
			want:     cwd,
		},
		{
			name:     "cursor kitty darwin launch keeps cwd flag",
			agent:    "cursor",
			openerID: "kitty",
			goos:     "darwin",
			want:     cwd,
		},
		{
			name:     "cursor linux launch keeps cwd",
			agent:    "cursor",
			openerID: "ghostty",
			goos:     "linux",
			want:     cwd,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resumeLaunchCwd(
				tt.agent, tt.openerID, tt.goos, cwd,
			)
			assert.Equal(t, tt.want, got)
		})
	}
}

func encodeCursorProjectPathForTest(path string) string {
	clean := filepath.Clean(path)
	var tokens []string
	if volume := filepath.VolumeName(clean); volume != "" {
		tokens = append(tokens, strings.TrimSuffix(volume, ":"))
		clean = strings.TrimPrefix(clean, volume)
	}
	parts := strings.SplitSeq(clean, string(filepath.Separator))
	for part := range parts {
		if part == "" {
			continue
		}
		tokens = append(tokens, strings.FieldsFunc(part, func(r rune) bool {
			return r == '-' || r == '.' || r == '_'
		})...)
	}
	return strings.Join(tokens, "-")
}

func TestDetectTerminalWindows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cmd.exe")
	psPath := filepath.Join(dir, "powershell.exe")
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o755))
	require.NoError(t, os.WriteFile(psPath, []byte("x"), 0o755))
	t.Setenv("PATH", dir)
	t.Setenv("PATHEXT", ".EXE")

	bin, args, name, err := detectTerminalWindows("claude --resume 'abc'", `C:\work\O'Brien`)
	require.NoError(t, err)
	assert.Equal(t, "PowerShell", name)
	assert.Equal(t, path, bin)
	require.Len(t, args, 8)
	assert.Equal(t, []string{
		"/c", "start", "", psPath, "-NoLogo",
		"-NoExit", "-EncodedCommand",
	}, args[:7])
	assert.Equal(t,
		"$ErrorActionPreference = 'Stop'; "+
			"Set-Location -LiteralPath 'C:\\work\\O''Brien'; "+
			"$ErrorActionPreference = 'Continue'; claude --resume 'abc'",
		decodePowerShellEncodedCommandForTest(t, args[7]))

	_, args, _, err = detectTerminalWindows("x", "")
	require.NoError(t, err)
	assert.Equal(t, "x", decodePowerShellEncodedCommandForTest(t, args[7]))

	require.NoError(t, os.Remove(psPath))
	_, _, _, err = detectTerminalWindows("x", "")
	require.EqualError(t, err, "powershell.exe not found")

	require.NoError(t, os.Remove(path))
	_, _, _, err = detectTerminalWindows("x", "")
	require.EqualError(t, err, "cmd.exe not found")
}

func TestDetectTerminalFindsProgramMissingFromPathOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PATH is only refreshed on Windows")
	}
	t.Setenv("PATH", t.TempDir())

	bin, _, _, err := detectTerminal("x", "", config.TerminalConfig{
		Mode: "custom", CustomBin: "powershell.exe",
	})
	require.NoError(t, err)
	assert.Equal(t, "powershell.exe", strings.ToLower(filepath.Base(bin)))
}

func TestResumeCommandQuotedAppliesQuote(t *testing.T) {
	t.Parallel()
	quote := func(v string) string { return "<" + v + ">" }
	assert.Equal(t, "pi --session <abc>",
		resumeCommandQuoted("pi", "pi --session %s", "abc", "", quote))
	assert.Equal(t, "claude --resume <abc> --model <m>",
		resumeCommandQuoted("claude", "claude --resume %s", "abc", "m", quote))
}

func TestWindowsDefaultTerminal(t *testing.T) {
	t.Parallel()
	auto := config.TerminalConfig{Mode: "auto"}
	custom := config.TerminalConfig{Mode: "custom", CustomBin: "x"}
	assert.True(t, windowsDefaultTerminal("windows", auto))
	assert.False(t, windowsDefaultTerminal("windows", custom))
	assert.True(t, windowsDefaultTerminal("windows",
		config.TerminalConfig{Mode: "custom"}))
	assert.False(t, windowsDefaultTerminal("linux", auto))
}

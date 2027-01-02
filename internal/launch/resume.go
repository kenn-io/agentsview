package launch

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/shellquote"
)

// ResumeAgents maps agent type strings to their resume command templates.
// The %s placeholder is replaced with the (quoted) session ID. TraeX ships the
// traex, traecli, and trae-cli aliases; the shortest is used. The Augure Code
// agent's command is the vendor's own `augure resume` CLI, not the agent id,
// and Open Interpreter installs as `interpreter`.
var ResumeAgents = map[string]string{
	"claude":           "claude --resume %s",
	"codex":            "codex resume %s",
	"traex":            "traex resume %s",
	"augure-code":      "augure resume %s",
	"open-interpreter": "interpreter resume %s",
	"copilot":          "copilot --resume=%s",
	"cursor":           "cursor agent --resume %s",
	"gemini":           "gemini --resume %s",
	"antigravity-cli":  "agy --conversation %s",
	"opencode":         "opencode --session %s",
	"amp":              "amp --resume %s",
	"kiro":             "kiro-cli chat --resume-id %s",
	"pi":               "pi --session %s",
}

const syntheticModel = "<synthetic>"

// ResumeCLISessionID returns the session id the agent's CLI knows the
// session by, which can differ from the id the archive stores it under.
func ResumeCLISessionID(agent, rawID string) string {
	// Claude appends the fork entry ID to the session UUID in the archive.
	if agent == "claude" && len(rawID) > 37 && rawID[36] == '-' && uuid.Validate(rawID[:36]) == nil {
		return rawID[:36]
	}
	if agent == "copilot" {
		rawID, _, _ = strings.Cut(rawID, ":subagent:")
	}
	if providers.SharesSessionIDs(parser.AgentType(agent)) {
		// A second file sharing a session id is stored under a derived id; the CLI resumes the original.
		rawID = parser.BaseSessionID(rawID)
	}
	if parser.IsCodexFormatAgent(parser.AgentType(agent)) {
		// Codex stores a revert page as <thread>_<rollout>; the CLI resumes the thread.
		rawID = parser.CodexThreadIDFromSessionKey(rawID)
	}
	return rawID
}

func resumeCommand(agent, tmpl, rawID, model string) string {
	return ResumeCommandQuoted(agent, tmpl, rawID, model, ShellQuote)
}

// ResumeCommandQuoted builds the resume command with quote applied to
// every argument value, so the result matches the target shell's syntax.
func ResumeCommandQuoted(
	agent, tmpl, rawID, model string, quote func(string) string,
) string {
	rawID = ResumeCLISessionID(agent, rawID)
	codexFormat := parser.IsCodexFormatAgent(parser.AgentType(agent))
	cmd := fmt.Sprintf(tmpl, quote(rawID))
	if !ResumeAgentNeedsModel(agent) {
		return cmd
	}
	if model == "" {
		return cmd
	}
	switch {
	case agent == "claude":
		cmd += " --model " + quote(model)
	case codexFormat:
		cmd += " -m " + quote(model)
	}
	return cmd
}

func ResumeAgentNeedsModel(agent string) bool {
	return agent == "claude" || parser.IsCodexFormatAgent(parser.AgentType(agent))
}

func PrimaryResumeModel(counts []db.ModelCount) string {
	best := ""
	bestN := 0
	for _, count := range counts {
		if !resumeModelEligible(count.Model) {
			continue
		}
		model, n := count.Model, count.Count
		if best == "" || n > bestN ||
			(n == bestN && utf16LexLess(model, best)) {
			best = model
			bestN = n
		}
	}
	return best
}

func resumeModelEligible(model string) bool {
	return model != "" && model != syntheticModel
}

func utf16LexLess(a, b string) bool {
	if b == "" {
		return a != ""
	}
	aUnits := utf16.Encode([]rune(a))
	bUnits := utf16.Encode([]rune(b))
	for i := 0; i < len(aUnits) && i < len(bUnits); i++ {
		if aUnits[i] == bUnits[i] {
			continue
		}
		return aUnits[i] < bUnits[i]
	}
	return len(aUnits) < len(bUnits)
}

// ShellQuote applies POSIX single-quote escaping.
func ShellQuote(s string) string {
	// Simple IDs: alphanumeric + hyphens need no quoting,
	// but a leading '-' must always be quoted to prevent
	// the value being interpreted as a CLI flag.
	safe := len(s) == 0 || s[0] != '-'
	if safe {
		for _, c := range s {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') &&
				(c < '0' || c > '9') && c != '-' && c != '_' {
				safe = false
				break
			}
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func CommandWithCwd(cmd, cwd string) string {
	if !IsDir(cwd) {
		return cmd
	}
	return CommandWithDir(cmd, cwd)
}

// CommandWithDir enters dir before cmd in the shell of the machine that
// recorded it: PowerShell for a drive or UNC path, POSIX sh otherwise.
func CommandWithDir(cmd, dir string) string {
	if dir == "" {
		return cmd
	}
	if WindowsPath(dir) {
		return fmt.Sprintf("Set-Location -LiteralPath %s -ErrorAction Stop; %s", shellquote.PowerShell(dir), cmd)
	}
	return fmt.Sprintf("cd %s && %s", ShellQuote(dir), cmd)
}

// PowerShellArg quotes like ShellQuote, but with PowerShell's rules where
// quoting is needed.
func PowerShellArg(s string) string {
	if q := ShellQuote(s); q == s {
		return s
	}
	return shellquote.PowerShell(s)
}

// WindowsPath reports whether s is a Windows drive or UNC path.
func WindowsPath(s string) bool {
	return len(s) >= 3 && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) && s[1] == ':' && (s[2] == '\\' || s[2] == '/') || strings.HasPrefix(s, `\\`)
}

func commandWithCleanup(cmd, cleanupPath string) string {
	if cleanupPath == "" {
		return cmd
	}
	return cmd + "; rm -f -- " + ShellQuote(cleanupPath)
}

func ClaudeMessagePointLaunchCommand(
	promptPath string, skipPermissions bool,
) string {
	cmd := "claude"
	if skipPermissions {
		cmd += " --dangerously-skip-permissions"
	}
	cmd += " < " + ShellQuote(promptPath)
	return commandWithCleanup(cmd, promptPath)
}

func ClaudeMessagePointResponseCommand(
	promptPath string, skipPermissions bool, cwd string, goos string,
) string {
	if goos == "windows" {
		return claudeMessagePointWindowsCommand(
			promptPath, skipPermissions, cwd,
		)
	}
	return CommandWithCwd(
		ClaudeMessagePointLaunchCommand(promptPath, skipPermissions),
		cwd,
	)
}

func claudeMessagePointWindowsCommand(
	promptPath string, skipPermissions bool, cwd string,
) string {
	script := ClaudeMessagePointWindowsScript(
		promptPath, skipPermissions, cwd,
	)
	return "powershell.exe -NoProfile -EncodedCommand " +
		powerShellEncodedCommand(script)
}

func ClaudeMessagePointWindowsScript(
	promptPath string, skipPermissions bool, cwd string,
) string {
	var b strings.Builder
	// Windows PowerShell 5.1 pipes native-command input as ASCII.
	b.WriteString("$OutputEncoding = [System.Text.UTF8Encoding]::new($false); ")
	// A failure before claude reads the prompt leaves the file for a retry.
	b.WriteString("$ErrorActionPreference = 'Stop'; ")
	if cwd != "" {
		b.WriteString("Set-Location -LiteralPath ")
		b.WriteString(shellquote.PowerShell(cwd))
		b.WriteString("; ")
	}
	b.WriteString("Get-Content -Raw -Encoding UTF8 -LiteralPath ")
	b.WriteString(shellquote.PowerShell(promptPath))
	b.WriteString(" | & 'claude'")
	if skipPermissions {
		b.WriteString(" --dangerously-skip-permissions")
	}
	b.WriteString("; if ($LASTEXITCODE -eq 0) { Remove-Item -LiteralPath ")
	b.WriteString(shellquote.PowerShell(promptPath))
	b.WriteString(" -Force -ErrorAction SilentlyContinue }")
	return b.String()
}

func powerShellEncodedCommand(script string) string {
	codeUnits := utf16.Encode([]rune(script))
	raw := make([]byte, len(codeUnits)*2)
	for i, unit := range codeUnits {
		binary.LittleEndian.PutUint16(raw[i*2:], unit)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func claudeMessagePointPromptPath(sessionID string, ordinal int) (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cacheDir, "agentsview", "claude-message-points")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	prefix := pathutil.SanitizeFilename(
		fmt.Sprintf("%s-ordinal-%d-", sessionID, ordinal),
	)
	f, err := os.CreateTemp(dir, prefix+"*.txt")
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// MessagesBeforeFork returns the conversation that a session cut from the middle
// of a Claude transcript shares with the sessions it branched from. Its own rows
// start after the branch, so they do not hold it. complete is false when the
// archive cannot show where a session joins its parent, such as for a parent
// that was deleted.
func MessagesBeforeFork(
	ctx context.Context, store archivedb.Store, session *db.Session, msgs []db.Message,
) (before []db.Message, complete bool, err error) {
	seen := map[string]bool{}
	for first := true; ; first = false {
		// A run that another session launched has the launcher as its parent and
		// names the conversation it continues separately.
		source := session.ForkedFromSessionID
		if source == "" && session.ParentSessionID != nil {
			source = *session.ParentSessionID
		}
		var parent *db.Session
		if source != "" && !seen[source] {
			seen[source] = true
			if parent, err = store.GetSessionFull(ctx, source); err != nil {
				return nil, false, err
			}
			if parent != nil && parent.DeletedAt != nil {
				parent = nil
			}
		}
		startsLate := startsAtBranch(session)
		if first && !startsLate {
			return nil, true, nil
		}
		// A session that continues another one can lack its start too. The
		// parser drops the history that a background run copied and clears the
		// link to it.
		startsLate = startsLate || session.ForkedFromSessionID != "" ||
			session.RelationshipType == string(parser.RelContinuation)
		if parent == nil || len(msgs) == 0 {
			return before, !startsLate, nil
		}
		parentMsgs, err := store.GetAllMessages(ctx, parent.ID)
		if err != nil {
			return nil, false, err
		}
		end := forkPointIndex(parentMsgs, msgs[0].SourceParentUUID)
		if end < 0 {
			return before, !startsLate, nil
		}
		before = append(slices.Clone(parentMsgs[:end]), before...)
		session, msgs = parent, parentMsgs
	}
}

// startsAtBranch reports whether a session was cut from the middle of its
// transcript file. Claude names a file after its main session, and a branch
// adds its first entry's ID to that name. The relationship alone does not tell,
// because a branch inside a run that another session launched is a subagent.
func startsAtBranch(session *db.Session) bool {
	if session.RelationshipType == string(parser.RelFork) {
		return true
	}
	if session.FilePath == nil {
		return false
	}
	_, rawID := parser.StripHostPrefix(session.ID)
	// A hub also serves sessions that were recorded on Windows.
	name := (*session.FilePath)[strings.LastIndexAny(*session.FilePath, `/\`)+1:]
	return strings.HasPrefix(rawID, strings.TrimSuffix(name, ".jsonl")+"-")
}

// forkPointIndex returns how many of the parent's messages come before the
// branch at the transcript entry branchUUID, or -1 when no message shows it.
// Claude splits one reply over several entries and the archive keeps the ID of
// the first, so the branch can also show as the entry that the parent's next
// message follows.
func forkPointIndex(parentMsgs []db.Message, branchUUID string) int {
	if branchUUID == "" {
		return -1
	}
	for i := range parentMsgs {
		if parentMsgs[i].SourceUUID == branchUUID {
			return i + 1
		}
	}
	return slices.IndexFunc(parentMsgs, func(m db.Message) bool {
		return m.SourceParentUUID == branchUUID
	})
}

func renderClaudeMessagePointPrompt(
	session *db.Session, before, msgs []db.Message, complete bool, ordinal int,
) string {
	var b strings.Builder
	b.WriteString("You are continuing a Claude Code conversation forked from AgentsView.\n")
	if complete {
		b.WriteString("Treat the transcript below as the full context through the selected message ordinal.\n")
	} else {
		b.WriteString("The transcript below starts partway through the conversation. The messages before it could not be found.\n")
	}
	b.WriteString("Continue the conversation from the next turn.\n\n")
	b.WriteString("Session: ")
	b.WriteString(session.ID)
	b.WriteString("\n")
	if session.Project != "" {
		b.WriteString("Project: ")
		b.WriteString(session.Project)
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "Fork point ordinal: %d\n\n", ordinal)
	b.WriteString("Transcript:\n")
	for i, msg := range slices.Concat(before, msgs) {
		heading := "Message"
		if i < len(before) {
			// These ordinals count from another session's start.
			heading = "Message before the branch,"
		}
		fmt.Fprintf(&b, "\n## %s %d\n", heading, msg.Ordinal)
		b.WriteString("Role: ")
		b.WriteString(msg.Role)
		b.WriteString("\n")
		if msg.Timestamp != "" {
			b.WriteString("Timestamp: ")
			b.WriteString(msg.Timestamp)
			b.WriteString("\n")
		}
		if msg.Model != "" {
			b.WriteString("Model: ")
			b.WriteString(msg.Model)
			b.WriteString("\n")
		}
		if body := renderClaudeMessagePointMessage(msg); body != "" {
			b.WriteString("\n")
			b.WriteString(body)
			b.WriteString("\n")
		}
	}
	return b.String()
}

func renderClaudeMessagePointMessage(msg db.Message) string {
	var parts []string
	if msg.Content != "" {
		parts = append(parts, msg.Content)
	}
	for _, tc := range msg.ToolCalls {
		header := tc.ToolName
		if header == "" {
			header = "Tool"
		}
		parts = append(parts, "["+header+"]")
		if tc.InputJSON != "" {
			parts = append(parts, tc.InputJSON)
		}
		if tc.ResultContent != "" {
			parts = append(parts, tc.ResultContent)
		}
	}
	return strings.Join(parts, "\n\n")
}

func WriteClaudeMessagePointPrompt(
	session *db.Session, before, msgs []db.Message, complete bool, ordinal int,
) (string, error) {
	path, err := claudeMessagePointPromptPath(session.ID, ordinal)
	if err != nil {
		return "", err
	}
	prompt := renderClaudeMessagePointPrompt(session, before, msgs, complete, ordinal)
	if err := os.WriteFile(path, []byte(prompt), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// readSessionCwd reads the first few lines of a session JSONL file
// and extracts the initial "cwd" field. Claude Code stores the working
// directory in early conversation entries; some agents (e.g. Codex)
// store it under payload.cwd. Returns "" if not found.
func readSessionCwd(path string) string {
	// Kiro CLI stores cwd in a companion .json metadata file
	// alongside the .jsonl session file.
	if before, ok := strings.CutSuffix(path, ".jsonl"); ok {
		metaPath := before + ".json"
		if data, err := os.ReadFile(metaPath); err == nil {
			if cwd := gjson.GetBytes(data, "cwd").Str; cwd != "" {
				return cwd
			}
		}
	}

	var cwd string
	scanJSONLLines(path, 20, func(line []byte) bool {
		for _, jsonPath := range []string{
			"cwd",
			"payload.cwd",
			// Copilot stores cwd under data.context.cwd on the
			// session.start event.
			"data.context.cwd",
		} {
			if value := gjson.GetBytes(line, jsonPath).Str; value != "" {
				cwd = value
				return false
			}
		}
		return true
	})
	return cwd
}

// readCursorLastWorkingDir scans a Cursor transcript for the most
// recent tool invocation that recorded a working_directory. Returns
// the latest existing absolute directory, or "" if not found.
func readCursorLastWorkingDir(path string) string {
	last := ""
	scanJSONLLines(path, 0, func(line []byte) bool {
		content := gjson.GetBytes(line, "message.content")
		if content.IsArray() {
			content.ForEach(func(_, item gjson.Result) bool {
				if item.Get("type").Str != "tool_use" {
					return true
				}
				for _, jsonPath := range []string{
					"input.working_directory",
					"parameters.working_directory",
				} {
					wd := normalizeCursorDir(item.Get(jsonPath).Str)
					if wd != "" {
						last = wd
					}
				}
				return true
			})
		}
		return true
	})
	return last
}

func scanJSONLLines(
	path string, maxLines int, visit func([]byte) bool,
) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	reader := bufio.NewReader(f)
	for lineNum := 0; maxLines <= 0 || lineNum < maxLines; lineNum++ {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 && !visit(line) {
			return
		}
		if err != nil {
			return
		}
	}
}

func cursorLastWorkingDir(session *db.Session) string {
	if session.Agent != "cursor" || session.FilePath == nil {
		return ""
	}
	return readCursorLastWorkingDir(*session.FilePath)
}

func resolveCursorResumePaths(
	session *db.Session, lastCwd string,
) (launchDir, workspaceDir string) {
	workspaceDir = normalizeCursorDir(session.Cwd)
	if workspaceDir == "" {
		workspaceDir = resolveCursorWorkspaceDirWithHint(session, func() string { return lastCwd })
	}
	if lastCwd != "" {
		return lastCwd, workspaceDir
	}
	return workspaceDir, workspaceDir
}

func ResolveResumePaths(session *db.Session) (launchDir, workspaceDir string) {
	if session.Agent == "antigravity-cli" {
		return session.Cwd, ""
	}
	if session.Agent != "cursor" {
		return ResolveSessionDir(session), ""
	}
	return resolveCursorResumePaths(
		session, cursorLastWorkingDir(session),
	)
}

func resolveCursorWorkspaceDirFromTranscriptPath(
	session *db.Session,
) (string, bool) {
	if session.FilePath == nil {
		return "", false
	}
	dir, ambiguous := resolveCursorProjectDirFromSessionFile(
		*session.FilePath,
	)
	if ambiguous {
		return "", true
	}
	if canonical := normalizeCursorDir(dir); canonical != "" {
		return canonical, false
	}
	return "", false
}

func resolveCursorWorkspaceDirWithHint(
	session *db.Session, hintFn func() string,
) string {
	projectDir := normalizeCursorDir(session.Project)
	hint := projectDir
	if hintFn != nil {
		if value := hintFn(); value != "" {
			hint = value
		}
	}
	if session.FilePath == nil {
		return projectDir
	}
	if dir := resolveCursorProjectDirFromSessionFileHint(
		*session.FilePath, hint,
	); dir != "" {
		return normalizeCursorDir(dir)
	}
	return projectDir
}

// resolveResumeDir determines the terminal launch directory for a
// session resume. Cursor sessions prefer the latest recorded
// working_directory so resumed chats reopen in the same shell cwd
// they last used instead of a generic workspace root.
func resolveResumeDir(session *db.Session) string {
	launchDir, _ := ResolveResumePaths(session)
	return launchDir
}

func isVirtualSessionPath(path string) bool {
	if _, _, ok := parser.ParseVirtualSourcePathForBase(path, "data.sqlite3"); ok {
		return true
	}
	if _, _, ok := parser.ParseOpenCodeSQLiteVirtualPath(path); ok {
		return true
	}
	return false
}

// ResolveSessionDir returns an existing directory for launch operations.
func ResolveSessionDir(session *db.Session) string {
	return ResolveSessionPath(session, IsDir)
}

// ResolveSessionPath selects the first accepted candidate in metadata order:
// embedded cwd, cached cwd, Cursor's resolved workspace, then project. Virtual
// DB-backed file paths skip source-file reads. Cursor reconstruction still
// returns only an existing resolved workspace.
func ResolveSessionPath(session *db.Session, accept func(string) bool) string {
	if session.FilePath != nil && !isVirtualSessionPath(*session.FilePath) {
		if cwd := readSessionCwd(*session.FilePath); accept(cwd) {
			return cwd
		}
	}
	if accept(session.Cwd) {
		return session.Cwd
	}
	if session.Agent == "cursor" {
		if dir := resolveCursorWorkspaceDir(session); dir != "" {
			return dir
		}
	}
	if accept(session.Project) {
		return session.Project
	}
	return ""
}

// resolveCursorWorkspaceDir returns the real workspace root for a
// Cursor session, preferring the transcript path and falling back to
// an absolute project field when available. It only scans transcript
// contents when the transcript path maps to multiple plausible
// workspace roots.
func resolveCursorWorkspaceDir(session *db.Session) string {
	if dir, ambiguous := resolveCursorWorkspaceDirFromTranscriptPath(session); !ambiguous {
		return dir
	}
	return ""
}

func normalizeCursorDir(path string) string {
	if !IsDir(path) {
		return ""
	}
	clean := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil || !IsDir(resolved) {
		return clean
	}
	resolved = filepath.Clean(resolved)
	if runtime.GOOS == "darwin" &&
		strings.HasPrefix(resolved, "/private/") {
		publicPath := filepath.Clean(
			strings.TrimPrefix(resolved, "/private"),
		)
		if IsDir(publicPath) {
			return publicPath
		}
	}
	return resolved
}

func IsDir(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info == nil {
		return false
	}
	return info.IsDir()
}

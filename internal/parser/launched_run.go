// ABOUTME: Finds the codex exec or claude -p run a shell call started, from the
// ABOUTME: run's own session ID in that call's command or output.
package parser

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"go.kenn.io/agentsview/internal/shellquote"
)

// OneShotRunArgs reports whether argv starts a one-shot agent run
// (claude -p, claude --print, codex exec) rather than an interactive session.
func OneShotRunArgs(agent string, args []string) bool {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		if agent == "codex" && (arg == "exec" || arg == "e") || agent == "claude" && (arg == "-p" || arg == "--print") {
			return true
		}
		if !strings.HasPrefix(arg, "-") {
			if agent == "codex" {
				return false
			}
			continue
		}
		if !strings.Contains(arg, "=") && launchedFlagTakesValue(agent, arg) {
			i++
		}
	}
	return false
}

func launchedFlagTakesValue(agent, flag string) bool {
	if agent == "codex" {
		switch flag {
		case "-C", "--cd", "-c", "--config", "-m", "--model", "-p", "--profile", "-s", "--sandbox", "-a", "--ask-for-approval", "-i", "--image", "--add-dir", "--enable", "--disable", "--remote", "--remote-auth-token-env", "--local-provider", "--output-schema", "-o", "--output-last-message", "--color", "--thread-source", "--cyber-access-program":
			return true
		}
		return false
	}
	switch flag {
	case "--model", "--add-dir", "--append-system-prompt", "--append-system-prompt-file", "--system-prompt", "--system-prompt-file", "--agent", "--agents", "--settings", "--setting-sources", "--session-id", "--permission-mode", "--output-format", "--input-format", "--json-schema", "--effort", "--fallback-model", "--name", "-n", "--max-budget-usd", "--mcp-config", "--plugin-dir", "--tools", "--allowedTools", "--allowed-tools", "--disallowedTools", "--disallowed-tools":
		return true
	}
	return false
}

var (
	launchedValidID = regexp.MustCompile(`^` + codexUUIDPattern + `$`)
	// codexBanner matches the header codex exec prints before it starts work.
	codexBanner = regexp.MustCompile(`(?im)^OpenAI Codex v[^\r\n]*\r?\n--------\r?\n(?:[^\r\n]*\r?\n)*?session id:[ \t]*(` + codexUUIDPattern + `)[ \t]*\r?\n--------(?:\r?\n|$)`)
)

// mentionsLauncher skips shell calls that cannot start a run.
func mentionsLauncher(input string) bool {
	lower := strings.ToLower(input)
	return strings.Contains(lower, "codex") || strings.Contains(lower, "claude")
}

// LaunchedRunID returns the stored session ID of the one run a shell call
// started, when the call's command or output shows that run's own ID. A call
// with no launch, several launches, or conflicting IDs returns "".
func LaunchedRunID(input, output string) string {
	if !mentionsLauncher(input) {
		return ""
	}
	commands, ok := ShellInputCommands(input)
	if !ok {
		return ""
	}
	agent, launches, resumed := "", 0, false
	ids := map[string]bool{}
	var scan func(command string, depth int)
	scan = func(command string, depth int) {
		// PowerShell starts a quoted executable path with the call operator.
		command = strings.TrimPrefix(strings.TrimSpace(command), "& ")
		file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
		if err != nil || depth > 8 {
			return
		}
		syntax.Walk(file, func(node syntax.Node) bool {
			if _, ok := node.(*syntax.FuncDecl); ok {
				return false
			}
			call, ok := node.(*syntax.CallExpr)
			if !ok {
				return true
			}
			args := unwrapPRCommand(call.Args, nil)
			if inner, ok := shellCommand(args); ok {
				scan(inner, depth+1)
				return false
			}
			words, literal := shellWords(args)
			if len(words) == 0 || !literal[0] {
				return true
			}
			name := strings.ToLower(strings.ReplaceAll(words[0], `\`, "/"))
			name = strings.TrimSuffix(strings.TrimSuffix(path.Base(name), ".exe"), ".cmd")
			if name != "codex" && name != "claude" || !OneShotRunArgs(name, words) {
				return true
			}
			agent = name
			launches++
			positional := 0
			for i := 1; i < len(words) && words[i] != "--"; i++ {
				flag, value, attached := strings.Cut(words[i], "=")
				fixed := literal[i]
				if !strings.HasPrefix(flag, "-") {
					// The hook links only new runs, so a resume links nothing.
					positional++
					resumed = resumed || name == "codex" && positional == 2 && fixed && words[i] == "resume"
					continue
				}
				if !attached && launchedFlagTakesValue(name, flag) && i+1 < len(words) {
					i++
					value, fixed = words[i], fixed && literal[i]
				}
				switch {
				case name == "claude" && fixed && (flag == "-r" || flag == "--resume" || flag == "-c" || flag == "--continue"):
					resumed = true
				case name == "claude" && flag == "--session-id" && fixed && launchedValidID.MatchString(value):
					ids[strings.ToLower(value)] = true
				}
			}
			return false
		})
	}
	for _, command := range commands {
		scan(command, 0)
	}
	if launches != 1 || resumed {
		return ""
	}
	for _, id := range launchedOutputIDs(agent, output) {
		ids[id] = true
	}
	if len(ids) != 1 {
		return ""
	}
	for id := range ids {
		return id
	}
	return ""
}

// launchedOutputIDs reads the run IDs an agent prints: Codex's startup banner
// and thread.started event, or the session_id in Claude's JSON output.
func launchedOutputIDs(agent, output string) []string {
	var ids []string
	if agent == "codex" {
		for _, match := range codexBanner.FindAllStringSubmatch(output, -1) {
			ids = append(ids, "codex:"+strings.ToLower(match[1]))
		}
	}
	if !strings.Contains(output, `_id"`) {
		return ids
	}
	var events []jsontext.Value
	for line := range strings.Lines(output) {
		line = strings.TrimSpace(line)
		var batch []jsontext.Value
		if strings.HasPrefix(line, "[") && jsonv2.Unmarshal([]byte(line), &batch) == nil {
			events = append(events, batch...)
		} else if strings.HasPrefix(line, "{") {
			events = append(events, jsontext.Value(line))
		}
	}
	for _, raw := range events {
		var event struct {
			Type      string `json:"type"`
			SessionID string `json:"session_id"`
			ThreadID  string `json:"thread_id"`
		}
		if jsonv2.Unmarshal(raw, &event) != nil {
			continue
		}
		if agent == "codex" && event.Type == "thread.started" && launchedValidID.MatchString(event.ThreadID) {
			ids = append(ids, "codex:"+strings.ToLower(event.ThreadID))
		}
		if agent == "claude" && (event.Type == "system" || event.Type == "result") && launchedValidID.MatchString(event.SessionID) {
			ids = append(ids, strings.ToLower(event.SessionID))
		}
	}
	return ids
}

// hasLaunchedOutputID reports whether text shows a run ID either agent prints.
func hasLaunchedOutputID(text string) bool {
	if !strings.Contains(text, "session id:") && !strings.Contains(text, `_id"`) {
		return false
	}
	return len(launchedOutputIDs("codex", text)) > 0 || len(launchedOutputIDs("claude", text)) > 0
}

// claudeAppendShowsLaunch reports whether appended messages start a run or
// show a run ID for an earlier call, which only a full parse records.
func claudeAppendShowsLaunch(messages []ParsedMessage) bool {
	if len(launchedRuns(messages)) > 0 {
		return true
	}
	for _, message := range messages {
		for _, result := range message.ToolResults {
			if hasLaunchedOutputID(result.DecodedContent()) {
				return true
			}
		}
	}
	return false
}

// launchedRuns lists the runs a transcript's shell calls started, pairing each
// call with its result events and the results later messages carry.
func launchedRuns(messages []ParsedMessage) []string {
	var calls []*ParsedToolCall
	outputs := map[string]string{}
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if call.Category == "Bash" && call.ToolUseID != "" {
				calls = append(calls, call)
				outputs[call.ToolUseID] = ""
			}
		}
		for _, result := range messages[i].ToolResults {
			if _, ok := outputs[result.ToolUseID]; ok {
				outputs[result.ToolUseID] += result.DecodedContent() + "\n"
			}
		}
	}
	var runs []string
	for _, call := range calls {
		output := outputs[call.ToolUseID]
		var outputSb235 strings.Builder
		for _, event := range call.ResultEvents {
			outputSb235.WriteString(event.Content + "\n")
		}
		output += outputSb235.String()
		if run := LaunchedRunID(call.InputJSON, output); run != "" && !slices.Contains(runs, run) {
			runs = append(runs, run)
		}
	}
	slices.Sort(runs)
	return runs
}

var (
	// CodeModeToolCallRE finds a tool call in a Codex code-mode script.
	CodeModeToolCallRE = regexp.MustCompile(`\btools\.\w+\s*\(`)
	// CodeModeCommandRE finds a cmd or command field holding a string literal.
	CodeModeCommandRE = regexp.MustCompile(`["']?(?:cmd|command)["']?\s*:\s*("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|\x60(?:\\.|[^\x60\\])*\x60)`)
)

// LiteralCommands decodes the literal cmd or command strings a code-mode
// script passes to its tool calls.
func LiteralCommands(input string) []string {
	var commands []string
	for _, match := range CodeModeCommandRE.FindAllStringSubmatchIndex(input, -1) {
		after := strings.TrimLeft(input[match[1]:], " \t\r\n")
		literal := input[match[2]:match[3]]
		if len(after) == 0 || (after[0] != ',' && after[0] != '}') || strings.Contains(literal, "${") {
			continue
		}
		var decoded strings.Builder
		valid := true
		for rest := literal[1 : len(literal)-1]; rest != ""; {
			r, _, tail, err := strconv.UnquoteChar(rest, literal[0])
			if err != nil {
				valid = false
				break
			}
			decoded.WriteRune(r)
			rest = tail
		}
		if valid {
			commands = append(commands, decoded.String())
		}
	}
	return commands
}

// ShellInputCommands decodes shell text, code-mode scripts, and argv-list
// tool inputs.
func ShellInputCommands(input string) ([]string, bool) {
	if !jsontext.Value(input).IsValid() {
		if CodeModeToolCallRE.MatchString(input) {
			return LiteralCommands(input), true
		}
		return []string{input}, strings.TrimSpace(input) != ""
	}
	var payload struct {
		Command     jsontext.Value `json:"command"`
		CommandLine string         `json:"CommandLine"`
		Cmd         string         `json:"cmd"`
		Commands    []string       `json:"commands"`
	}
	if jsonv2.Unmarshal([]byte(input), &payload) != nil {
		return nil, false
	}
	if len(payload.Command) > 0 && string(payload.Command) != "null" {
		var command string
		if jsonv2.Unmarshal(payload.Command, &command) == nil {
			return []string{command}, true
		}
		var argv []string
		if jsonv2.Unmarshal(payload.Command, &argv) != nil || len(argv) == 0 {
			return nil, false
		}
		for i, arg := range argv {
			argv[i] = shellquote.POSIX(arg)
		}
		return []string{strings.Join(argv, " ")}, true
	}
	if payload.CommandLine != "" {
		return []string{payload.CommandLine}, true
	}
	if payload.Commands != nil {
		return payload.Commands, true
	}
	return []string{payload.Cmd}, true
}

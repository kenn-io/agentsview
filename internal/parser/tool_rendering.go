package parser

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

func AgyToolDetail(call ParsedToolCall) string {
	name, inputJSON := call.ToolName, call.InputJSON
	if name == "read_file" && call.FilePath != "" {
		return PiPersistedPathBase(call.FilePath)
	}
	if !strings.HasPrefix(strings.TrimSpace(inputJSON), "{") {
		return name
	}
	var input map[string]jsontext.Value
	if err := json.Unmarshal([]byte(inputJSON), &input, jsontext.AllowInvalidUTF8(true)); err != nil {
		return name
	}
	getString := func(keys ...string) string {
		for _, k := range keys {
			v, ok := input[k]
			if !ok {
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s, jsontext.AllowInvalidUTF8(true)); err == nil {
				if t := strings.TrimSpace(s); t != "" {
					return t
				}
			}
		}
		return ""
	}
	switch name {
	case "view_file":
		if p := getString("AbsolutePathURI", "AbsolutePath", "path"); p != "" {
			p = strings.TrimPrefix(p, "file://")
			return filepath.Base(p)
		}
	case "write_to_file", "replace_file_content", "multi_replace_file_content":
		if p := getString("TargetFile", "file_path", "path"); p != "" {
			return filepath.Base(p)
		}
	case "invoke_subagent", "define_subagent":
		if p := getString("name", "TypeName"); p != "" {
			return p
		}
	case "send_message":
		if p := getString("Recipient"); p != "" {
			return "to " + p
		}
	case "manage_task":
		if action := getString("Action"); action != "" {
			if id := getString("TaskId"); id != "" {
				return action + " " + id
			}
			return action
		}
	case "search_web":
		if q := getString("query"); q != "" {
			return q
		}
	case "read_url_content":
		if u := getString("Url"); u != "" {
			return u
		}
	case "generate_image":
		if n := getString("ImageName"); n != "" {
			return n
		}
	case "ask_question":
		if s := getString("toolSummary"); s != "" {
			return s
		}
	case "schedule":
		if p := getString("Prompt"); p != "" {
			return p
		}
	}
	return name
}

// CodexToolMarker puts detail on the line after a tool marker header.
func CodexToolMarker(header, detail string) string {
	if strings.TrimSpace(detail) == "" {
		return header
	}
	return header + "\n" + detail
}

func CodexHostedRendering(name, inputJSON string) string {
	var detail string
	switch name {
	case "web_search":
		action := gjson.Parse(inputJSON)
		query := action.Get("query").Str
		var queries []string
		if query != "" {
			queries = append(queries, query)
		}
		for _, item := range action.Get("queries").Array() {
			if item.Str != query {
				queries = append(queries, item.Str)
			}
		}
		detail = strings.Join(queries, "\n")
	case "local_shell":
		return formatCodexBashCall("", gjson.Parse(inputJSON), "")
	case "tool_search":
		detail = gjson.Get(inputJSON, "query").Str
	default:
		return ""
	}
	return CodexToolMarker(FormatToolHeader("Tool", name), cmp.Or(detail, inputJSON))
}

func FormatCodexFunctionCall(
	name string, payload gjson.Result,
) string {
	summary := sanitizeToolLabel(payload.Get("summary").Str)
	args, rawArgs := ParseCodexFunctionArgs(payload)

	switch name {
	case "exec_command", "shell_command", "shell":
		return formatCodexBashCall(summary, args, rawArgs)
	case "write_stdin":
		return formatCodexWriteStdinCall(summary, args, rawArgs)
	case "apply_patch":
		return formatCodexApplyPatchCall(summary, args, rawArgs)
	case "spawn_agent":
		return formatCodexSpawnAgentCall(summary, args, rawArgs)
	}

	category := NormalizeToolCategory(name)
	if category == "Other" {
		header := FormatToolHeader("Tool", name)
		if summary != "" {
			return header + "\n" + summary
		}
		if preview := codexArgPreview(args, rawArgs); preview != "" {
			return header + "\n" + preview
		}
		return header
	}

	detail := FirstNonEmpty(summary,
		codexCategoryDetail(category, args))
	header := FormatToolHeader(category, detail)
	if preview := codexArgPreview(args, rawArgs); preview != "" {
		return header + "\n" + preview
	}
	return header
}

func ParseCodexFunctionArgs(
	payload gjson.Result,
) (gjson.Result, string) {
	for _, key := range []string{"arguments", "input"} {
		arg := payload.Get(key)
		if !arg.Exists() {
			continue
		}

		switch arg.Type {
		case gjson.String:
			s := strings.TrimSpace(arg.Str)
			if s == "" {
				continue
			}
			if ValidJSONText(s) {
				return gjson.Parse(s), ""
			}
			return gjson.Result{}, s
		default:
			if arg.IsObject() {
				if len(arg.Map()) == 0 {
					continue
				}
				return arg, ""
			}
			if arg.IsArray() {
				if len(arg.Array()) == 0 {
					continue
				}
				return arg, ""
			}
			raw := strings.TrimSpace(arg.Raw)
			if raw == "" {
				continue
			}
			if ValidJSONText(raw) {
				return gjson.Parse(raw), ""
			}
			return gjson.Result{}, raw
		}
	}
	return gjson.Result{}, ""
}

func formatCodexBashCall(
	summary string, args gjson.Result, rawArgs string,
) string {
	cmd := codexArgValue(args, "cmd", "command")
	if cmd == "" && rawArgs != "" {
		cmd = rawArgs
	}
	if cmd == "" && args.Type == gjson.String {
		cmd = strings.TrimSpace(args.Str)
	}

	header := FormatToolHeader("Bash", summary)
	if cmd != "" {
		firstLine, _, hasMore := strings.Cut(cmd, "\n")
		if hasMore {
			return header + "\n$ " + firstLine
		}
		return header + "\n$ " + cmd
	}
	if preview := codexArgPreview(args, rawArgs); preview != "" {
		return header + "\n" + preview
	}
	return header
}

func formatCodexWriteStdinCall(
	summary string, args gjson.Result, rawArgs string,
) string {
	if summary == "" {
		if sid := codexArgValue(args, "session_id"); sid != "" {
			summary = "stdin -> " + sid
		} else {
			summary = "stdin"
		}
	}

	header := FormatToolHeader("Bash", summary)
	chars := codexArgString(args, "chars")
	if chars != "" {
		quoted := strings.Trim(
			strconv.QuoteToASCII(chars), "\"",
		)
		return header + "\n" + Truncate(quoted, 220)
	}

	if preview := codexArgPreview(args, rawArgs); preview != "" {
		return header + "\n" + preview
	}
	return header
}

func formatCodexApplyPatchCall(
	summary string, args gjson.Result, rawArgs string,
) string {
	files := ExtractPatchedFiles(CodexApplyPatchText(args, rawArgs))
	if summary == "" {
		summary = summarizePatchedFiles(files)
	}

	header := FormatToolHeader("Edit", summary)
	if len(files) > 1 {
		limit := min(len(files), 6)
		body := strings.Join(files[:limit], "\n")
		if len(files) > limit {
			body += fmt.Sprintf("\n+%d more files", len(files)-limit)
		}
		return header + "\n" + body
	}
	if preview := codexArgPreview(args, rawArgs); preview != "" &&
		len(files) == 0 {
		return header + "\n" + preview
	}
	return header
}

func formatCodexSpawnAgentCall(
	summary string, args gjson.Result, rawArgs string,
) string {
	if summary == "" {
		summary = FirstNonEmpty(
			codexArgValue(args, "agent_type"),
			codexArgValue(args, "subagent_type"),
			"spawn_agent",
		)
	}

	header := FormatToolHeader("Task", summary)
	prompt := FirstNonEmpty(
		codexArgValue(args, "description"),
		codexArgValue(args, "message"),
		codexArgValue(args, "prompt"),
	)
	if prompt != "" {
		firstLine, _, _ := strings.Cut(prompt, "\n")
		return header + "\n" + Truncate(firstLine, 220)
	}
	if preview := codexArgPreview(args, rawArgs); preview != "" {
		return header + "\n" + preview
	}
	return header
}

func summarizePatchedFiles(files []string) string {
	switch len(files) {
	case 0:
		return ""
	case 1:
		return files[0]
	default:
		return fmt.Sprintf(
			"%s (+%d more)",
			files[0], len(files)-1,
		)
	}
}

func codexCategoryDetail(
	category string, args gjson.Result,
) string {
	switch category {
	case "Read", "Write", "Edit":
		return codexArgValue(args, "file_path", "path")
	case "Grep":
		return codexArgValue(args, "pattern")
	case "Glob":
		pattern := codexArgValue(args, "pattern")
		path := codexArgValue(args, "path")
		if pattern != "" && path != "" {
			return fmt.Sprintf("%s in %s", pattern, path)
		}
		return FirstNonEmpty(pattern, path)
	case "Task", "Agent":
		desc := codexArgValue(args, "description")
		agent := codexArgValue(args, "subagent_type")
		if desc != "" && agent != "" {
			return fmt.Sprintf("%s (%s)", desc, agent)
		}
		return FirstNonEmpty(desc, agent)
	default:
		return ""
	}
}

func codexArgString(
	args gjson.Result, path string,
) string {
	v := args.Get(path)
	if !v.Exists() {
		return ""
	}
	if v.Type == gjson.String {
		return v.Str
	}
	raw := strings.TrimSpace(v.Raw)
	if raw == "" || raw == "null" {
		return ""
	}
	return raw
}

func codexArgValue(
	args gjson.Result, paths ...string,
) string {
	for _, path := range paths {
		v := strings.TrimSpace(codexArgString(args, path))
		if v != "" {
			return v
		}
	}
	return ""
}

func codexArgPreview(
	args gjson.Result, rawArgs string,
) string {
	if rawArgs != "" {
		flat := strings.Join(
			strings.Fields(rawArgs), " ",
		)
		return Truncate(flat, 220)
	}
	if args.Exists() {
		flat := strings.Join(
			strings.Fields(args.Raw), " ",
		)
		if flat != "" {
			return Truncate(flat, 220)
		}
	}
	return ""
}

func FormatToolHeader(
	label, detail string,
) string {
	label = sanitizeToolLabel(label)
	if label == "" {
		label = "Tool"
	}
	detail = sanitizeToolLabel(detail)
	if detail != "" {
		return fmt.Sprintf("[%s: %s]", label, detail)
	}
	return fmt.Sprintf("[%s]", label)
}

func sanitizeToolLabel(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "]", ")")
	return strings.Join(strings.Fields(s), " ")
}

// FormatCortexToolHeader renders a one-line label for a tool call,
// mirroring the style used by the Claude and Codex parsers.
func FormatCortexToolHeader(tc ParsedToolCall) string {
	if tc.InputJSON == "" {
		return FormatToolHeader(tc.Category, tc.ToolName)
	}
	detail := CortexToolDetail(tc.ToolName, tc.InputJSON)
	return FormatToolHeader(tc.Category, detail)
}

// CortexToolDetail extracts a concise label from a tool's input JSON.
func CortexToolDetail(name, inputJSON string) string {
	if !strings.HasPrefix(strings.TrimSpace(inputJSON), "{") {
		return name
	}
	input := make(map[string]jsontext.Value)
	if err := json.Unmarshal([]byte(inputJSON), &input, jsontext.AllowInvalidUTF8(true)); err != nil {
		return name
	}
	getString := func(keys ...string) string {
		for _, k := range keys {
			v, ok := input[k]
			if !ok {
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s, jsontext.AllowInvalidUTF8(true)); err == nil {
				if t := strings.TrimSpace(s); t != "" {
					return t
				}
			}
		}
		return ""
	}
	switch name {
	case "bash":
		if cmd := getString("command", "cmd"); cmd != "" {
			first, _, _ := strings.Cut(cmd, "\n")
			return Truncate("$ "+strings.TrimSpace(first), 200)
		}
	case "read":
		if p := getString("file_path", "path"); p != "" {
			return p
		}
	case "write":
		if p := getString("file_path", "path"); p != "" {
			return p
		}
	case "edit":
		if p := getString("file_path", "path"); p != "" {
			return p
		}
	case "grep":
		if pat := getString("pattern"); pat != "" {
			return pat
		}
	case "glob":
		if pat := getString("pattern"); pat != "" {
			if path := getString("path"); path != "" {
				return pat + " in " + path
			}
			return pat
		}
	case "web_fetch":
		if url := getString("url"); url != "" {
			return url
		}
	case "snowflake_sql_execute":
		if q := getString("query", "sql"); q != "" {
			first, _, _ := strings.Cut(q, "\n")
			return Truncate(strings.TrimSpace(first), 200)
		}
	}
	return name
}

// CortexToolUseRendering returns the header Cortex inlines into assistant
// text for a tool call, which folds the call's main argument into the label.
func CortexToolUseRendering(category, name, inputJSON string) string {
	return FormatCortexToolHeader(ParsedToolCall{
		Category: category, ToolName: name, InputJSON: inputJSON,
	})
}

// CortexRedactedToolUseRendering is the same header without the argument.
func CortexRedactedToolUseRendering(category, name string) string {
	return FormatToolHeader(category, name)
}

func FormatGeminiToolCall(tc gjson.Result) string {
	name := tc.Get("name").Str
	displayName := tc.Get("displayName").Str
	args := tc.Get("args")

	switch name {
	case "read_file":
		return fmt.Sprintf(
			"[Read: %s]", args.Get("file_path").Str,
		)
	case "write_file":
		return fmt.Sprintf(
			"[Write: %s]", args.Get("file_path").Str,
		)
	case "edit_file", "replace":
		return fmt.Sprintf(
			"[Edit: %s]", args.Get("file_path").Str,
		)
	case "run_command", "execute_command", "run_shell_command":
		cmd := args.Get("command").Str
		return "[Bash]\n$ " + cmd
	case "list_directory":
		return fmt.Sprintf(
			"[List: %s]", args.Get("dir_path").Str,
		)
	case "search_files", "grep", "grep_search":
		query := args.Get("query").Str
		if query == "" {
			query = args.Get("pattern").Str
		}
		return fmt.Sprintf("[Grep: %s]", query)
	case "glob":
		return fmt.Sprintf(
			"[Glob: %s]", args.Get("pattern").Str,
		)
	default:
		label := displayName
		if label == "" {
			label = name
		}
		return fmt.Sprintf("[Tool: %s]", label)
	}
}

func GrokBackendToolSummary(toolName string, payload gjson.Result) string {
	action := payload.Get("action")
	switch toolName {
	case "web_search":
		switch action.Get("type").Str {
		case "search":
			return "[backend web_search] search: " +
				Truncate(strings.TrimSpace(action.Get("query").Str), 300)
		case "open", "open_page":
			return "[backend web_search] open: " +
				Truncate(strings.TrimSpace(action.Get("url").Str), 300)
		case "find", "find_in_page":
			return "[backend web_search] find: " +
				Truncate(strings.TrimSpace(action.Get("pattern").Str), 300)
		default:
			return "[backend web_search]"
		}
	case "x_search":
		return "[backend x_search] " +
			Truncate(strings.TrimSpace(payload.Get("input").Str), 300)
	case "code_interpreter":
		return "[backend code_interpreter] " +
			Truncate(strings.TrimSpace(payload.Get("code").Str), 300)
	default:
		return "[backend " + toolName + "]"
	}
}

// GrokNativeToolRendering renders the Grok Build tools whose arguments the
// shared formats do not read directly.
func GrokNativeToolRendering(name, inputJSON string) (string, bool) {
	input := gjson.Parse(inputJSON)
	switch name {
	case "read_file":
		return FormatToolHeader("Read", FirstNonEmptyJSONLString(
			input.Get("target_file").Str, resolveFilePath(input),
		)), true
	case "run_terminal_command":
		return FormatToolUseInput("bash", input), true
	case "search_replace":
		return FormatToolUseInput("str_replace", input), true
	case "grep":
		return FormatToolUseInput("Grep", input), true
	case "list_dir":
		return FormatToolHeader("List", input.Get("target_directory").Str), true
	case "web_fetch":
		return FormatToolUseInput("read_web_page", input), true
	case "todo_write":
		return FormatToolUseInput("TodoWrite", input), true
	}
	return "", false
}

// FormatKimiToolUse formats a Kimi tool call for display.
func FormatKimiToolUse(name string, input gjson.Result) string {
	switch name {
	case "Read":
		path := input.Get("file_path").Str
		if path == "" {
			path = input.Get("path").Str
		}
		return fmt.Sprintf("[Read: %s]", path)
	case "Edit":
		return fmt.Sprintf("[Edit: %s]", input.Get("file_path").Str)
	case "Write":
		return fmt.Sprintf("[Write: %s]", input.Get("file_path").Str)
	case "Bash":
		cmd := input.Get("command").Str
		desc := input.Get("description").Str
		if desc != "" {
			return fmt.Sprintf("[Bash: %s]\n$ %s", desc, cmd)
		}
		return "[Bash]\n$ " + cmd
	case "Grep":
		return fmt.Sprintf("[Grep: %s]", input.Get("pattern").Str)
	case "Glob":
		return fmt.Sprintf("[Glob: %s]", input.Get("pattern").Str)
	case "Task", "Agent":
		desc := input.Get("description").Str
		return fmt.Sprintf("[Task: %s]", desc)
	default:
		return fmt.Sprintf("[Tool: %s]", name)
	}
}

func FormatOpenHandsAction(
	toolName string,
	action gjson.Result,
	summary string,
) string {
	switch toolName {
	case "terminal":
		cmd := action.Get("command").Str
		if summary != "" {
			return fmt.Sprintf(
				"[Bash: %s]\n$ %s", summary, cmd,
			)
		}
		return "[Bash]\n$ " + cmd
	case "file_editor":
		path := action.Get("path").Str
		switch action.Get("command").Str {
		case "view":
			return fmt.Sprintf("[Read: %s]", path)
		case "create", "write":
			return fmt.Sprintf("[Write: %s]", path)
		case "str_replace", "insert", "append", "edit":
			return fmt.Sprintf("[Edit: %s]", path)
		default:
			return fmt.Sprintf(
				"[FileEditor: %s %s]",
				action.Get("command").Str, path,
			)
		}
	case "delegate":
		cmd := action.Get("command").Str
		ids := openHandsStringArray(action.Get("ids"))
		if len(ids) > 0 {
			return fmt.Sprintf(
				"[Task: %s %s]",
				cmd, strings.Join(ids, ", "),
			)
		}
		if cmd != "" {
			return fmt.Sprintf("[Task: %s]", cmd)
		}
		return "[Task]"
	case "task_tracker":
		if cmd := action.Get("command").Str; cmd != "" {
			return fmt.Sprintf(
				"[TaskTracker: %s]",
				cmd,
			)
		}
		return "[TaskTracker]"
	default:
		if summary != "" {
			return fmt.Sprintf(
				"[%s: %s]",
				toolName, summary,
			)
		}
		return fmt.Sprintf("[%s]", toolName)
	}
}

func openHandsStringArray(value gjson.Result) []string {
	if !value.IsArray() {
		return nil
	}
	var out []string
	value.ForEach(func(_, item gjson.Result) bool {
		if item.Type == gjson.String && item.Str != "" {
			out = append(out, item.Str)
		}
		return true
	})
	return out
}

// FormatVSCodeCopilotToolCalls renders each call and records the exact text
// on the call so storage policies that drop tool inputs can replace it.
func FormatVSCodeCopilotToolCalls(
	calls []ParsedToolCall,
) string {
	var parts []string
	for i, tc := range calls {
		header := FormatToolHeader(tc.Category, tc.ToolName)
		body := extractVSCopilotToolBody(tc)
		rendering := header
		if body != "" {
			rendering = header + "\n" + body
		}
		calls[i].Rendering = rendering
		parts = append(parts, rendering)
	}
	return strings.Join(parts, "\n\n")
}

// extractVSCopilotToolBody returns a human-readable body
// line for the tool block, derived from InputJSON.
func extractVSCopilotToolBody(tc ParsedToolCall) string {
	if tc.InputJSON == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(
		[]byte(tc.InputJSON), &m, jsontext.AllowInvalidUTF8(true),
	); err != nil {
		return ""
	}
	if cmd, ok := m["command"].(string); ok && cmd != "" {
		return "$ " + cmd
	}
	if msg, ok := m["message"].(string); ok && msg != "" {
		return msg
	}
	return ""
}

// Antigravity can encode a path as a JSON string inside a string.
func AgyUnquotePath(path string) string {
	if decoded, ok := decodeJSONString(path); ok {
		return decoded
	}
	return path
}

// ResolveReadPath removes extra JSON quoting from Antigravity tool paths.
// A file_path argument is recorded as-is, so its quotes belong to the name.
func ResolveReadPath(agent, input string) string {
	path := ResolveFilePathFromJSON(input)
	antigravity := AgentType(agent) == AgentAntigravity || AgentType(agent) == AgentAntigravityCLI
	if antigravity && gjson.Get(input, "file_path").Str == "" {
		return AgyUnquotePath(path)
	}
	return path
}

func AntigravityToolCall(id, name, input string) ParsedToolCall {
	call := ParsedToolCall{ToolUseID: id, ToolName: name, Category: NormalizeToolCategory(name), InputJSON: input}
	call.FilePath = ResolveReadPath(string(AgentAntigravity), input)
	return call
}

// FileURIPath converts a file:// URI to a local filesystem path, or returns ""
// when uri is not a file URI naming a local path.
func FileURIPath(uri string) string {
	return antigravityWorkspacePath(uri)
}

// antigravityWorkspacePath converts a recorded workspace URI to a local
// folder path, or returns "" when the URI does not name a local folder.
// Windows drive folders come back with backslashes, as Windows tools report
// them; a URI with a host names a UNC share.
func antigravityWorkspacePath(uri string) string {
	u, err := url.Parse(strings.TrimSpace(uri))
	if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Path == "" {
		return ""
	}
	path := u.Path
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}
	if host := u.Host; host != "" && !strings.EqualFold(host, "localhost") {
		return `\\` + host + strings.ReplaceAll(path, "/", `\`)
	}
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' && IsASCIILetter(path[1]) {
		drive := path[1:]
		if len(drive) == 2 {
			drive += "/"
		}
		return strings.ReplaceAll(drive, "/", `\`)
	}
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	return path
}

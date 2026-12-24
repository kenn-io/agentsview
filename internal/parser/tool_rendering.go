package parser

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

func agyToolDetail(name, inputJSON string) string {
	if !strings.HasPrefix(strings.TrimSpace(inputJSON), "{") {
		return name
	}
	var input map[string]jsontext.Value
	if err := json.Unmarshal([]byte(inputJSON), &input); err != nil {
		return name
	}
	getString := func(keys ...string) string {
		for _, k := range keys {
			v, ok := input[k]
			if !ok {
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s); err == nil {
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

// codexToolMarker puts detail on the line after a tool marker header.
func codexToolMarker(header, detail string) string {
	if strings.TrimSpace(detail) == "" {
		return header
	}
	return header + "\n" + detail
}

func codexHostedRendering(name, inputJSON string) string {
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
	return codexToolMarker(formatToolHeader("Tool", name), cmp.Or(detail, inputJSON))
}

func formatCodexFunctionCall(
	name string, payload gjson.Result,
) string {
	summary := sanitizeToolLabel(payload.Get("summary").Str)
	args, rawArgs := parseCodexFunctionArgs(payload)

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
		header := formatToolHeader("Tool", name)
		if summary != "" {
			return header + "\n" + summary
		}
		if preview := codexArgPreview(args, rawArgs); preview != "" {
			return header + "\n" + preview
		}
		return header
	}

	detail := firstNonEmpty(summary,
		codexCategoryDetail(category, args))
	header := formatToolHeader(category, detail)
	if preview := codexArgPreview(args, rawArgs); preview != "" {
		return header + "\n" + preview
	}
	return header
}

func parseCodexFunctionArgs(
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
			if gjson.Valid(s) {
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
			if gjson.Valid(raw) {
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
	if cmd == "" && rawArgs != "" && !gjson.Valid(rawArgs) {
		cmd = rawArgs
	}
	if cmd == "" && args.Type == gjson.String {
		cmd = strings.TrimSpace(args.Str)
	}

	header := formatToolHeader("Bash", summary)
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

	header := formatToolHeader("Bash", summary)
	chars := codexArgString(args, "chars")
	if chars != "" {
		quoted := strings.Trim(
			strconv.QuoteToASCII(chars), "\"",
		)
		return header + "\n" + truncate(quoted, 220)
	}

	if preview := codexArgPreview(args, rawArgs); preview != "" {
		return header + "\n" + preview
	}
	return header
}

func formatCodexApplyPatchCall(
	summary string, args gjson.Result, rawArgs string,
) string {
	files := extractPatchedFiles(codexApplyPatchText(args, rawArgs))
	if summary == "" {
		summary = summarizePatchedFiles(files)
	}

	header := formatToolHeader("Edit", summary)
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
		summary = firstNonEmpty(
			codexArgValue(args, "agent_type"),
			codexArgValue(args, "subagent_type"),
			"spawn_agent",
		)
	}

	header := formatToolHeader("Task", summary)
	prompt := firstNonEmpty(
		codexArgValue(args, "description"),
		codexArgValue(args, "message"),
		codexArgValue(args, "prompt"),
	)
	if prompt != "" {
		firstLine, _, _ := strings.Cut(prompt, "\n")
		return header + "\n" + truncate(firstLine, 220)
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
		return firstNonEmpty(pattern, path)
	case "Task", "Agent":
		desc := codexArgValue(args, "description")
		agent := codexArgValue(args, "subagent_type")
		if desc != "" && agent != "" {
			return fmt.Sprintf("%s (%s)", desc, agent)
		}
		return firstNonEmpty(desc, agent)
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
		return truncate(flat, 220)
	}
	if args.Exists() {
		flat := strings.Join(
			strings.Fields(args.Raw), " ",
		)
		if flat != "" {
			return truncate(flat, 220)
		}
	}
	return ""
}

func formatToolHeader(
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

// formatCortexToolHeader renders a one-line label for a tool call,
// mirroring the style used by the Claude and Codex parsers.
func formatCortexToolHeader(tc ParsedToolCall) string {
	if tc.InputJSON == "" {
		return formatToolHeader(tc.Category, tc.ToolName)
	}
	detail := cortexToolDetail(tc.ToolName, tc.InputJSON)
	return formatToolHeader(tc.Category, detail)
}

// cortexToolDetail extracts a concise label from a tool's input JSON.
func cortexToolDetail(name, inputJSON string) string {
	if !strings.HasPrefix(strings.TrimSpace(inputJSON), "{") {
		return name
	}
	input := make(map[string]jsontext.Value)
	if err := json.Unmarshal([]byte(inputJSON), &input); err != nil {
		return name
	}
	getString := func(keys ...string) string {
		for _, k := range keys {
			v, ok := input[k]
			if !ok {
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s); err == nil {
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
			return truncate("$ "+strings.TrimSpace(first), 200)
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
			return truncate(strings.TrimSpace(first), 200)
		}
	}
	return name
}

// CortexToolUseRendering returns the header Cortex inlines into assistant
// text for a tool call, which folds the call's main argument into the label.
func CortexToolUseRendering(category, name, inputJSON string) string {
	return formatCortexToolHeader(ParsedToolCall{
		Category: category, ToolName: name, InputJSON: inputJSON,
	})
}

// CortexRedactedToolUseRendering is the same header without the argument.
func CortexRedactedToolUseRendering(category, name string) string {
	return formatToolHeader(category, name)
}

func formatGeminiToolCall(tc gjson.Result) string {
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

func grokBackendToolSummary(toolName string, payload gjson.Result) string {
	action := payload.Get("action")
	switch toolName {
	case "web_search":
		switch action.Get("type").Str {
		case "search":
			return "[backend web_search] search: " +
				truncate(strings.TrimSpace(action.Get("query").Str), 300)
		case "open", "open_page":
			return "[backend web_search] open: " +
				truncate(strings.TrimSpace(action.Get("url").Str), 300)
		case "find", "find_in_page":
			return "[backend web_search] find: " +
				truncate(strings.TrimSpace(action.Get("pattern").Str), 300)
		default:
			return "[backend web_search]"
		}
	case "x_search":
		return "[backend x_search] " +
			truncate(strings.TrimSpace(payload.Get("input").Str), 300)
	case "code_interpreter":
		return "[backend code_interpreter] " +
			truncate(strings.TrimSpace(payload.Get("code").Str), 300)
	default:
		return "[backend " + toolName + "]"
	}
}

// grokNativeToolRendering renders the Grok Build tools whose arguments the
// shared formats do not read directly.
func grokNativeToolRendering(name, inputJSON string) (string, bool) {
	input := gjson.Parse(inputJSON)
	switch name {
	case "read_file":
		return formatToolHeader("Read", firstNonEmptyJSONLString(
			input.Get("target_file").Str, resolveFilePath(input),
		)), true
	case "run_terminal_command":
		return formatToolUseInput("bash", input), true
	case "search_replace":
		return formatToolUseInput("str_replace", input), true
	case "grep":
		return formatToolUseInput("Grep", input), true
	case "list_dir":
		return formatToolHeader("List", input.Get("target_directory").Str), true
	case "web_fetch":
		return formatToolUseInput("read_web_page", input), true
	case "todo_write":
		return formatToolUseInput("TodoWrite", input), true
	}
	return "", false
}

// formatKimiToolUse formats a Kimi tool call for display.
func formatKimiToolUse(name string, input gjson.Result) string {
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

func formatOpenHandsAction(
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

// formatVSCodeCopilotToolCalls renders each call and records the exact text
// on the call so storage policies that drop tool inputs can replace it.
func formatVSCodeCopilotToolCalls(
	calls []ParsedToolCall,
) string {
	var parts []string
	for i, tc := range calls {
		header := formatToolHeader(tc.Category, tc.ToolName)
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
		[]byte(tc.InputJSON), &m,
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

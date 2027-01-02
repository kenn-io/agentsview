package parser

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime"
	"strings"

	"github.com/tidwall/gjson"
)

// ExtractTextContent extracts readable text from message content.
// content can be a string or a JSON array of blocks.
// Returns: flattened text (with inline [Thinking] markers for UI
// compatibility), concatenated thinking-block text (no markers),
// dialogue text, hasThinking, hasToolUse, tool calls, and tool results.
// Thinking blocks are joined with "\n\n" to give an unambiguous
// block boundary in the concatenated thinking text.
func ExtractTextContent(
	ctx context.Context, content gjson.Result,
) (string, string, string, bool, bool, []ParsedToolCall, []ParsedToolResult) {
	return ExtractTextContentWith(ctx, content, ParseToolResult)
}

// ExtractTextContentWith is ExtractTextContent with the caller's reader for
// tool_result blocks.
func ExtractTextContentWith(
	ctx context.Context, content gjson.Result,
	toolResult func(gjson.Result) (ParsedToolResult, bool),
) (string, string, string, bool, bool, []ParsedToolCall, []ParsedToolResult) {
	if content.Type == gjson.String {
		s := strings.Clone(content.Str)
		return s, "", s, false, false, nil, nil
	}

	if !content.IsArray() {
		return "", "", "", false, false, nil, nil
	}

	var (
		parts         []string
		dialogueParts []string
		thinkingParts []string
		toolCalls     []ParsedToolCall
		toolResults   []ParsedToolResult
		hasThinking   bool
		hasToolUse    bool
	)
	content.ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "text":
			text := block.Get("text").Str
			if text != "" {
				parts = append(parts, text)
				dialogueParts = append(dialogueParts, text)
			}
		case "thinking":
			thinking := block.Get("thinking").Str
			if thinking != "" {
				hasThinking = true
				thinkingParts = append(thinkingParts, thinking)
				parts = append(parts,
					"[Thinking]\n"+thinking+"\n[/Thinking]")
			}
		case "tool_use", "toolCall":
			// "tool_use" is the Anthropic block type; "toolCall" is
			// the camelCase variant emitted by OpenClaw. OpenClaw
			// usually carries the call arguments under "input", but
			// some tools populate only "arguments", so fall back to
			// it when "input" is missing or empty.
			hasToolUse = true
			rendering := FormatToolUse(block)
			if tc, ok := ParseToolCall(ctx, block); ok {
				tc.Rendering = rendering
				toolCalls = append(toolCalls, tc)
			}
			parts = append(parts, rendering)
		case "tool_result":
			if tr, ok := toolResult(block); ok {
				toolResults = append(toolResults, tr)
			}
		}
		return true
	})

	return joinCloned(parts, "\n"),
		joinCloned(thinkingParts, "\n\n"), joinCloned(dialogueParts, "\n"),
		hasThinking, hasToolUse, toolCalls, toolResults
}

func joinCloned(parts []string, sep string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return strings.Clone(parts[0])
	default:
		return strings.Join(parts, sep)
	}
}

func ParseToolCall(ctx context.Context, block gjson.Result) (ParsedToolCall, bool) {
	name := block.Get("name").Str
	if name == "" {
		return ParsedToolCall{}, false
	}
	input := ToolCallInput(block)
	tc := ParsedToolCall{
		ToolUseID: strings.Clone(block.Get("id").Str),
		ToolName:  strings.Clone(name),
		Category:  NormalizeToolCategory(name),
		InputJSON: strings.Clone(input.Raw),
	}
	switch name {
	case "Skill":
		tc.SkillName = strings.Clone(input.Get("skill").Str)
	case "skill":
		tc.SkillName = strings.Clone(input.Get("skill").Str)
		if tc.SkillName == "" {
			tc.SkillName = strings.Clone(input.Get("name").Str)
		}
	default:
		tc.SkillName = strings.Clone(InferToolSkillName(ctx, name, tc.InputJSON))
	}
	return tc, true
}

func ToolCallInput(block gjson.Result) gjson.Result {
	input := block.Get("input")
	if input.Raw == "" || input.Raw == "{}" {
		if args := block.Get("arguments"); args.Exists() {
			input = args
		}
	}
	return input
}

func ParseToolResult(block gjson.Result) (ParsedToolResult, bool) {
	tuid := block.Get("tool_use_id").Str
	if tuid == "" {
		return ParsedToolResult{}, false
	}
	contentRaw, ok := objectMemberRaw(block.Raw, "content")
	if !ok {
		contentRaw = block.Get("content").Raw
	}
	status := ""
	if block.Get("is_error").Type == gjson.True {
		status = "errored"
	}
	return ParsedToolResult{
		ToolUseID:                 strings.Clone(tuid),
		Source:                    "tool_result",
		Status:                    status,
		ContentLength:             rawToolResultContentLength(contentRaw),
		ContentRaw:                contentRaw,
		PersistedOutputUnresolved: block.Get(PersistedOutputUnresolvedKey).Bool(),
	}, true
}

// rawToolResultContentLength is ToolResultContentLength for a raw content
// value. It measures a string without decoding it.
func rawToolResultContentLength(raw string) int {
	if body, ok := jsonStringBody(raw); ok {
		if n, ok := decodeJSONStringBody(body, nil); ok {
			return n
		}
	}
	return ToolResultContentLength(gjson.Parse(raw))
}

func ToolResultContentLength(content gjson.Result) int {
	if content.Type == gjson.String {
		return len(content.Str)
	}
	if content.IsArray() {
		if normalized, ok := DecodeImageBearingContentArray(content); ok {
			return len(normalized)
		}
		total := 0
		content.ForEach(func(_, block gjson.Result) bool {
			if t := block.Get("text").Str; t != "" {
				total += len(t)
			} else if r := block.Get("result").Str; r != "" {
				total += len(r)
			}
			return true
		})
		return total
	}
	// iFlow tool results use an object with nested output at
	// responseParts.functionResponse.response.output.
	if content.IsObject() {
		return len(content.Get(
			"responseParts.functionResponse.response.output",
		).Str)
	}
	return 0
}

// DecodeContent extracts the display payload from a raw JSON tool result
// content value (the ContentRaw field of ParsedToolResult). It handles plain
// strings, text arrays, base64 image-bearing arrays (Anthropic nested source
// blocks and Pi/OpenClaw native image blocks, normalizing images into
// canonical input_image blocks alongside text), and iFlow nested response
// objects.
func DecodeContent(raw string) string {
	if decoded, ok := decodeJSONString(raw); ok {
		return decoded
	}
	return DecodeContentValue(gjson.Parse(raw))
}

func DecodeContentValue(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.Str
	}
	if content.IsArray() {
		if normalized, ok := DecodeImageBearingContentArray(content); ok {
			return normalized
		}
		return decodeToolResultTextArray(content)
	}
	// iFlow tool results use an object with nested output.
	if content.IsObject() {
		return content.Get(
			"responseParts.functionResponse.response.output",
		).Str
	}
	return ""
}

func decodeToolResultTextArray(content gjson.Result) string {
	var parts []string
	content.ForEach(func(_, block gjson.Result) bool {
		if t := block.Get("text").Str; t != "" {
			parts = append(parts, t)
		} else if r := block.Get("result").Str; r != "" {
			parts = append(parts, r)
		}
		return true
	})
	return strings.Join(parts, "")
}

func toolResultBlockImageURL(block gjson.Result) (string, bool) {
	if block.Get("type").Str != "image" {
		return "", false
	}
	if source := block.Get("source"); source.Exists() {
		if source.Get("type").Str != "base64" {
			return "", false
		}
		return inlineBase64ImageURL(source.Get("media_type").Str, source.Get("data").Str)
	}
	return nativeToolResultImageURL(block)
}

func nativeToolResultImageURL(block gjson.Result) (string, bool) {
	media, data := block.Get("mimeType").Str, strings.TrimSpace(block.Get("data").Str)
	if media == "" || data == "" {
		return "", false
	}
	// Drop and offload use the same strict decoder. Never retain a native
	// payload that those policies would leave inline.
	decoder := base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(data))
	if _, err := io.Copy(io.Discard, decoder); err != nil {
		return "", false
	}
	return inlineBase64ImageURL(media, data)
}

func inlineBase64ImageURL(mediaType, data string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(mediaType))
	if err != nil || !strings.HasPrefix(strings.ToLower(mediaType), "image/") {
		return "", false
	}
	data = strings.TrimSpace(data)
	if data == "" {
		return "", false
	}
	return "data:" + strings.ToLower(mediaType) + ";base64," + data, true
}

// DecodeImageBearingContentArray normalizes an array containing at least one inline image.
func DecodeImageBearingContentArray(content gjson.Result) (string, bool) {
	hasImages := false
	var blocks []map[string]string
	content.ForEach(func(_, block gjson.Result) bool {
		if imageURL, ok := toolResultBlockImageURL(block); ok {
			hasImages = true
			blocks = append(blocks, map[string]string{
				"type":      "input_image",
				"image_url": imageURL,
			})
			return true
		}
		if t := block.Get("text").Str; t != "" {
			blocks = append(blocks, map[string]string{
				"type": "text",
				"text": t,
			})
		} else if r := block.Get("result").Str; r != "" {
			blocks = append(blocks, map[string]string{
				"type": "text",
				"text": r,
			})
		}
		return true
	})
	if !hasImages {
		return "", false
	}
	encoded, err := json.Marshal(blocks, json.Deterministic(true))
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

var todoIcons = map[string]string{
	"completed":   "✓",
	"in_progress": "→",
	"pending":     "○",
}

func FormatToolUse(block gjson.Result) string {
	name := block.Get("name").Str
	input := block.Get("input")
	if input.Raw == "" || input.Raw == "{}" {
		// OpenClaw emits some tool calls with args only under
		// "arguments" rather than "input".
		if args := block.Get("arguments"); args.Exists() {
			input = args
		}
	}

	return FormatToolUseInput(name, input)
}

func FormatToolUseInput(name string, input gjson.Result) string {
	switch name {
	case "AskUserQuestion":
		return formatAskUserQuestion(name, input)
	case "TodoWrite":
		return formatTodoWrite(input)
	case "EnterPlanMode":
		return "[Entering Plan Mode]"
	case "ExitPlanMode":
		return "[Exiting Plan Mode]"
	case "Read":
		return fmt.Sprintf("[Read: %s]", resolveFilePath(input))
	case "Glob":
		return formatGlob(input)
	case "Grep":
		return fmt.Sprintf("[Grep: %s]", input.Get("pattern").Str)
	case "Edit":
		return fmt.Sprintf("[Edit: %s]", input.Get("file_path").Str)
	case "Write":
		return fmt.Sprintf("[Write: %s]", input.Get("file_path").Str)
	case "Bash":
		// Claude Code uses "command"; Amp uses "cmd"
		if input.Get("command").Str == "" && input.Get("cmd").Str != "" {
			return "[Bash]\n$ " + input.Get("cmd").Str
		}
		return formatBash(input)
	// Amp tools
	case "edit_file":
		return fmt.Sprintf("[Edit: %s]", input.Get("path").Str)
	// Amp names the target "path"; Rovo CLI names it "file_path".
	case "create_file":
		return fmt.Sprintf("[Write: %s]", resolveFilePath(input))
	case "shell_command":
		return "[Bash]\n$ " + input.Get("command").Str
	case "glob":
		return fmt.Sprintf("[Glob: %s]", input.Get("filePattern").Str)
	case "look_at":
		return fmt.Sprintf("[Read: %s]", input.Get("path").Str)
	case "apply_patch":
		return formatPatch(input)
	case "ApplyPatch":
		return formatPatch(input)
	case "undo_edit":
		return fmt.Sprintf("[Undo: %s]", input.Get("path").Str)
	case "finder":
		return fmt.Sprintf("[Find: %s]", input.Get("query").Str)
	case "read_web_page":
		return fmt.Sprintf("[Web: %s]", input.Get("url").Str)
	// Rovo CLI tools
	case "open_files":
		var paths []string
		input.Get("file_paths").ForEach(func(_, path gjson.Result) bool {
			paths = append(paths, path.Str)
			return true
		})
		return fmt.Sprintf("[Read: %s]", strings.Join(paths, ", "))
	case "expand_code_chunks":
		return fmt.Sprintf("[Read: %s]", input.Get("file_path").Str)
	case "find_and_replace_code":
		return fmt.Sprintf("[Edit: %s]", input.Get("file_path").Str)
	case "delete_file":
		return fmt.Sprintf("[Delete: %s]", input.Get("file_path").Str)
	case "move_file":
		return fmt.Sprintf("[Move: %s]", input.Get("file_path").Str)
	// Pi tools (lowercase variants)
	case "read":
		return fmt.Sprintf("[Read: %s]", resolveFilePath(input))
	case "read_file":
		return fmt.Sprintf("[Read: %s]", resolveFilePath(input))
	case "write":
		return fmt.Sprintf("[Write: %s]", resolveFilePath(input))
	case "edit":
		return fmt.Sprintf("[Edit: %s]", resolveFilePath(input))
	case "str_replace":
		return fmt.Sprintf("[Edit: %s]", resolveFilePath(input))
	case "bash":
		cmd := input.Get("command").Str
		if cmd == "" {
			cmd = input.Get("cmd").Str
		}
		desc := input.Get("description").Str
		if desc != "" {
			return fmt.Sprintf("[Bash: %s]\n$ %s", desc, cmd)
		}
		return "[Bash]\n$ " + cmd
	case "run_command":
		return "[Bash]\n$ " + input.Get("command").Str
	case "find":
		pattern := input.Get("pattern").Str
		if pattern == "" {
			pattern = input.Get("query").Str
		}
		return fmt.Sprintf("[Find: %s]", pattern)
	case "skill":
		skill := input.Get("skill").Str
		if skill == "" {
			skill = input.Get("name").Str
		}
		return fmt.Sprintf("[Skill: %s]", skill)
	case "Task", "Agent":
		return formatTask(input)
	case "Skill":
		return fmt.Sprintf("[Skill: %s]", input.Get("skill").Str)
	case "TaskCreate":
		subject := input.Get("subject").Str
		if subject != "" {
			return fmt.Sprintf("[TaskCreate: %s]", subject)
		}
		return "[TaskCreate]"
	case "TaskUpdate":
		taskID := input.Get("taskId").Str
		status := input.Get("status").Str
		if status != "" {
			return fmt.Sprintf("[TaskUpdate: #%s %s]", taskID, status)
		}
		return fmt.Sprintf("[TaskUpdate: #%s]", taskID)
	case "TaskGet":
		return fmt.Sprintf("[TaskGet: #%s]", input.Get("taskId").Str)
	case "TaskList":
		return "[TaskList]"
	case "SendMessage":
		msgType := input.Get("type").Str
		recipient := input.Get("recipient").Str
		if recipient != "" {
			return fmt.Sprintf("[SendMessage: %s to %s]", msgType, recipient)
		}
		return fmt.Sprintf("[SendMessage: %s]", msgType)
	default:
		// MCP tools may have a server prefix (e.g.
		// "Zencoder_subagent__ZencoderSubagent").
		if strings.Contains(name, "subagent") {
			return formatTask(input)
		}
		return fmt.Sprintf("[Tool: %s]", name)
	}
}

func formatAskUserQuestion(
	name string, input gjson.Result,
) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("[Question: %s]", name))
	input.Get("questions").ForEach(func(_, q gjson.Result) bool {
		lines = append(lines, "  "+q.Get("question").Str)
		q.Get("options").ForEach(func(_, opt gjson.Result) bool {
			lines = append(lines, fmt.Sprintf(
				"    - %s: %s",
				opt.Get("label").Str,
				opt.Get("description").Str,
			))
			return true
		})
		return true
	})
	return strings.Join(lines, "\n")
}

func formatTodoWrite(input gjson.Result) string {
	var lines []string
	lines = append(lines, "[Todo List]")
	input.Get("todos").ForEach(func(_, todo gjson.Result) bool {
		status := todo.Get("status").Str
		icon := todoIcons[status]
		if icon == "" {
			icon = "○"
		}
		lines = append(lines, fmt.Sprintf(
			"  %s %s", icon, todo.Get("content").Str,
		))
		return true
	})
	return strings.Join(lines, "\n")
}

func formatGlob(input gjson.Result) string {
	return fmt.Sprintf("[Glob: %s in %s]",
		input.Get("pattern").Str,
		OrDefault(input.Get("path").Str, "."))
}

func formatBash(input gjson.Result) string {
	cmd := input.Get("command").Str
	desc := input.Get("description").Str
	if desc != "" {
		return fmt.Sprintf("[Bash: %s]\n$ %s", desc, cmd)
	}
	return "[Bash]\n$ " + cmd
}

// Expand after pairing so every file carries the result.
func ExpandPatchCalls(calls []ParsedToolCall, field string) []ParsedToolCall {
	if calls == nil {
		return nil
	}
	var expanded []ParsedToolCall
	start := 0
	for i, call := range calls {
		if call.ToolName != "apply_patch" && (field != "patchText" || call.ToolName != "patch") {
			continue
		}
		files := ExtractPatchedFiles(gjson.Get(call.InputJSON, field).Str)
		if len(files) == 0 {
			continue
		}
		expanded = append(expanded, calls[start:i]...)
		expanded = appendPatchFiles(expanded, call, files)
		start = i + 1
	}
	if start == 0 {
		return calls
	}
	return append(expanded, calls[start:]...)
}

func appendPatchFiles(dst []ParsedToolCall, call ParsedToolCall, files []string) []ParsedToolCall {
	for _, file := range files {
		call.FilePath = file
		dst = append(dst, call)
	}
	return dst
}

func formatPatch(input gjson.Result) string {
	path := resolveFilePath(input)
	if path == "" {
		return "[Patch]"
	}
	return fmt.Sprintf("[Patch: %s]", path)
}

func formatTask(input gjson.Result) string {
	desc := input.Get("description").Str
	if desc == "" {
		desc = input.Get("prompt").Str
	}
	agentType := input.Get("subagent_type").Str
	if agentType == "" {
		agentType = input.Get("agent").Str
	}
	if desc == "" && agentType == "" {
		return "[Task]"
	}
	if agentType == "" {
		return fmt.Sprintf("[Task: %s]", desc)
	}
	return fmt.Sprintf("[Task: %s (%s)]", desc, agentType)
}

// resolveFilePath prefers file paths over Gemini list_directory's dir_path.
func resolveFilePath(input gjson.Result) string {
	for _, key := range []string{"file_path", "path", "filePath", "file", "notebook_path", "absolute_path", "AbsolutePath", "Path"} {
		if p := input.Get(key).Str; p != "" {
			return p
		}
	}
	if uri := input.Get("AbsolutePathURI").Str; uri != "" {
		if path := FileURIPath(AgyUnquotePath(uri)); path != "" {
			return path
		}
	}
	return input.Get("dir_path").Str
}

// ResolveFilePathFromJSON returns the first nonempty string in file_path,
// path, filePath, file, notebook_path, absolute_path, AbsolutePath, Path, AbsolutePathURI, then dir_path. Invalid JSON or no path returns "".
func ResolveFilePathFromJSON(inputJSON string) string {
	if inputJSON == "" || !ValidJSONText(inputJSON) {
		return ""
	}
	return resolveFilePath(gjson.Parse(inputJSON))
}

func OrDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// ToolUseRendering returns the text FormatToolUse inlines into message
// content for a tool call with the given name and raw input JSON, or "" when
// the input is not an object.
func ToolUseRendering(name, inputJSON string) string {
	input := strings.TrimSpace(inputJSON)
	if input == "" {
		input = "{}"
	}
	if name == "" || !ValidJSONText(input) {
		return ""
	}
	return FormatToolUseInput(name, gjson.Parse(input))
}

// RedactedToolUseRendering is ToolUseRendering with every argument except
// the call's target path removed. Storage policies that keep tool metadata
// but drop tool inputs replace the full rendering inside message text with
// it, so a transcript still shows which tool ran and on which file while
// commands, patterns, prompts, and other arguments leave the archive.
func RedactedToolUseRendering(name, inputJSON string) string {
	input := strings.TrimSpace(inputJSON)
	if input == "" {
		input = "{}"
	}
	if name == "" || !ValidJSONText(input) {
		return ""
	}
	return collapseEmptyRenderingDetail(FormatToolUseInput(
		name, gjson.Parse(reduceToolInputToPaths(input)),
	))
}

func toolUseBlock(name, inputJSON string) (gjson.Result, bool) {
	if name == "" {
		return gjson.Result{}, false
	}
	input := strings.TrimSpace(inputJSON)
	if input == "" {
		input = "{}"
	}
	if !ValidJSONText(input) {
		return gjson.Result{}, false
	}
	nameJSON, err := json.Marshal(name)
	if err != nil {
		return gjson.Result{}, false
	}
	return gjson.Parse(
		`{"name":` + string(nameJSON) + `,"input":` + input + `}`,
	), true
}

// ToolUseRenderingPair is one text a parser may inline for a tool call and
// the form that keeps only the tool label and target path.
type ToolUseRenderingPair struct {
	Full     string
	Redacted string
}

// ToolUseRenderingCandidates regenerates every rendering a parser could have
// inlined for a call from its stored name and input. An empty agent keeps
// all candidates for copied rows whose renderer is unknown.
func ToolUseRenderingCandidates(
	agent AgentType, category, name, inputJSON string,
) []ToolUseRenderingPair {
	// These archives identify their renderer. Rebuilding unrelated providers'
	// renderings repeatedly parses and copies arguments that may be megabytes.
	switch agent {
	case AgentClaude, AgentOpenClaude, AgentCowork, AgentClaudeAI:
		return []ToolUseRenderingPair{{
			Full:     ToolUseRendering(name, inputJSON),
			Redacted: RedactedToolUseRendering(name, inputJSON),
		}}
	case AgentCodex:
		full := codexToolUseRendering(name, inputJSON)
		pairs := []ToolUseRenderingPair{{Full: full, Redacted: collapseToolHeader(full)}}
		return appendCodexRenderings(pairs, name, inputJSON)
	default:
		// Keep the existing search for providers without a selected renderer.
	}

	candidates := []ToolUseRenderingPair{
		{
			Full:     ToolUseRendering(name, inputJSON),
			Redacted: RedactedToolUseRendering(name, inputJSON),
		},
		{
			Full:     CortexToolUseRendering(category, name, inputJSON),
			Redacted: CortexRedactedToolUseRendering(category, name),
		},
		{
			Full:     geminiToolUseRendering(name, inputJSON),
			Redacted: geminiRedactedToolUseRendering(name, inputJSON),
		},
		{
			Full:     FormatToolHeader(category, AgyToolDetail(AntigravityToolCall("", name, inputJSON))),
			Redacted: FormatToolHeader(category, name),
		},
		{
			Full:     codexToolUseRendering(name, inputJSON),
			Redacted: collapseToolHeader(codexToolUseRendering(name, inputJSON)),
		},
		{
			Full:     GrokToolUseRendering(name, inputJSON),
			Redacted: collapseToolHeader(GrokToolUseRendering(name, inputJSON)),
		},
		{
			Full: FormatVSCodeCopilotToolCalls([]ParsedToolCall{{
				Category: category, ToolName: name, InputJSON: inputJSON,
			}}),
			Redacted: FormatToolHeader(category, name),
		},
		{
			Full: FormatKimiToolUse(name, gjson.Parse(inputJSON)),
			Redacted: collapseEmptyRenderingDetail(FormatKimiToolUse(
				name, gjson.Parse(reduceToolInputToPaths(inputJSON)),
			)),
		},
		{
			Full:     openHandsToolUseRendering(name, inputJSON),
			Redacted: collapseToolHeader(openHandsToolUseRendering(name, inputJSON)),
		},
	}
	// A pair whose redacted form equals its full form still matters: it
	// tells the caller the rendering carried nothing to remove.
	kept := candidates[:0]
	for _, pair := range candidates {
		if pair.Full != "" {
			kept = append(kept, pair)
		}
	}
	return appendCodexRenderings(kept, name, inputJSON)
}

func appendCodexRenderings(pairs []ToolUseRenderingPair, name, inputJSON string) []ToolUseRenderingPair {
	if name == "apply_patch" {
		input := gjson.Parse(inputJSON)
		if path := input.Get("path").Str; path != "" && input.Get("kind").Exists() && input.Get("diff").Exists() {
			full := FormatToolHeader("Edit", path)
			pairs = append(pairs, ToolUseRenderingPair{Full: full, Redacted: collapseToolHeader(full)})
		}
	}
	if full := CodexHostedRendering(name, inputJSON); full != "" {
		pairs = append(pairs, ToolUseRenderingPair{Full: full, Redacted: collapseToolHeader(full)})
	}
	return pairs
}

// RedactToolUseRendering returns the redacted form of full, the exact text a
// parser inlined for a call. It prefers the renderer that produced full and
// otherwise keeps only the first header line with its detail removed, so a
// rendering from any provider loses its arguments even when it cannot be
// regenerated.
func RedactToolUseRendering(full, category, name, inputJSON string) string {
	for _, pair := range ToolUseRenderingCandidates("", category, name, inputJSON) {
		if pair.Full == full {
			return pair.Redacted
		}
	}
	return collapseToolHeader(full)
}

// collapseToolHeader keeps the bracketed tool label that opens a rendering
// and drops everything else: the detail after a colon inside the brackets,
// any text after the closing bracket, and every later line.
func collapseToolHeader(rendering string) string {
	first, _, _ := strings.Cut(rendering, "\n")
	first = strings.TrimSpace(first)
	if !strings.HasPrefix(first, "[") {
		return ""
	}
	inside, _, found := strings.Cut(first[1:], "]")
	if !found {
		return ""
	}
	label, _, _ := strings.Cut(inside, ":")
	label = strings.TrimSpace(label)
	if label == "" {
		return ""
	}
	return "[" + label + "]"
}

func geminiToolUseRendering(name, inputJSON string) string {
	call, ok := geminiToolCallBlock(name, inputJSON)
	if !ok {
		return ""
	}
	return FormatGeminiToolCall(call)
}

func geminiRedactedToolUseRendering(name, inputJSON string) string {
	call, ok := geminiToolCallBlock(name, reduceToolInputToPaths(inputJSON))
	if !ok {
		return ""
	}
	return collapseEmptyRenderingDetail(FormatGeminiToolCall(call))
}

func geminiToolCallBlock(name, inputJSON string) (gjson.Result, bool) {
	block, ok := toolUseBlock(name, inputJSON)
	if !ok {
		return gjson.Result{}, false
	}
	return gjson.Parse(
		`{"name":` + block.Get("name").Raw + `,"args":` + block.Get("input").Raw + `}`,
	), true
}

func codexToolUseRendering(name, inputJSON string) string {
	if name == "" {
		return ""
	}
	args := strings.TrimSpace(inputJSON)
	if args == "" {
		args = "{}"
	} else if !ValidJSONText(args) {
		raw, err := json.Marshal(inputJSON)
		if err != nil {
			return ""
		}
		args = string(raw)
	}
	return FormatCodexFunctionCall(name, gjson.Parse(`{"arguments":`+args+`}`))
}

// reduceToolInputToPaths keeps only the path-like arguments of a tool input.
func reduceToolInputToPaths(inputJSON string) string {
	input := gjson.Parse(strings.TrimSpace(inputJSON))
	kept := map[string]string{}
	input.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "file_path", "path", "notebook_path", "absolute_path", "AbsolutePath", "Path", "AbsolutePathURI", "dir_path":
			// Get used the first occurrence, including an empty value.
			if _, seen := kept[key.Str]; !seen {
				kept[key.Str] = value.Str
			}
		}
		return true
	})
	for key, value := range kept {
		if value == "" {
			delete(kept, key)
		}
	}
	reduced, err := json.Marshal(kept, json.Deterministic(true))
	if err != nil {
		return "{}"
	}
	return string(reduced)
}

// collapseEmptyRenderingDetail drops the empty detail or command line a
// rendering built around a removed argument leaves behind.
func collapseEmptyRenderingDetail(rendering string) string {
	lines := strings.Split(rendering, "\n")
	collapsed := lines[:0]
	for _, line := range lines {
		if line == "$ " || line == "$" {
			continue
		}
		collapsed = append(collapsed, strings.Replace(line, ": ]", "]", 1))
	}
	return strings.Join(collapsed, "\n")
}

// GrokToolUseRendering rebuilds the summary the Grok parser inlines for a
// backend tool call from the input it stored for that call.
func GrokToolUseRendering(name, inputJSON string) string {
	input := strings.TrimSpace(inputJSON)
	if input == "" {
		return ""
	}
	var payload gjson.Result
	switch name {
	case "web_search":
		if !ValidJSONText(input) {
			return ""
		}
		payload = gjson.Parse(`{"action":` + input + `}`)
	case "x_search":
		quoted, err := json.Marshal(input)
		if err != nil {
			return ""
		}
		payload = gjson.Parse(`{"input":` + string(quoted) + `}`)
	case "code_interpreter":
		if !ValidJSONText(input) {
			return ""
		}
		payload = gjson.Parse(input)
	default:
		// Native Grok Build tools render from their own arguments.
		rendering, _ := GrokNativeToolRendering(name, input)
		return rendering
	}
	return GrokBackendToolSummary(name, payload)
}

// openHandsToolUseRendering rebuilds the action text the OpenHands parser
// inlines for a call from its stored arguments. An event summary folded into
// the header cannot be rebuilt, so that case relies on the recorded
// rendering at write time.
func openHandsToolUseRendering(name, inputJSON string) string {
	input := strings.TrimSpace(inputJSON)
	if input == "" || !ValidJSONText(input) {
		return ""
	}
	return strings.TrimSpace(FormatOpenHandsAction(name, gjson.Parse(input), ""))
}

const ImageMarker = "[image]"

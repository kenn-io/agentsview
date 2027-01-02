package deepseektui

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

const deepSeekTUIPrefix = "deepseek-tui:"

// CodeWhaleCheckpointMark is the second text block of the message that
// CodeWhale, formerly DeepSeek TUI, saves in place of compacted messages.
const CodeWhaleCheckpointMark = "<!-- codewhale.compaction-checkpoint.v1 -->"

func parseDeepSeekTUISession(
	ctx context.Context, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if !gjson.ValidBytes(data) {
		return nil, nil, fmt.Errorf("invalid JSON in %s", path)
	}

	root := gjson.ParseBytes(data)
	rawID := root.Get("metadata.id").Str
	if !parser.IsValidSessionID(rawID) {
		rawID = deepSeekTUISessionIDFromPath(path)
	}
	if rawID == "" {
		return nil, nil, fmt.Errorf("missing or invalid id in %s", path)
	}

	metadata := root.Get("metadata")
	workspace := metadata.Get("workspace").Str
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, workspace, "")
	if project == "" {
		project = "deepseek_tui"
	}
	model := metadata.Get("model").Str

	startedAt := parser.ParseTimestamp(metadata.Get("created_at").Str)
	endedAt := parser.ParseTimestamp(metadata.Get("updated_at").Str)

	var (
		messages       []parser.ParsedMessage
		firstMessage   string
		ordinal        int
		malformedLines int
	)
	messagesField := root.Get("messages")
	if messagesField.Exists() && !messagesField.IsArray() {
		malformedLines++
	}
	messagesField.ForEach(func(_, msg gjson.Result) bool {
		if !msg.IsObject() {
			malformedLines++
			return true
		}
		roleField := msg.Get("role")
		if !roleField.Exists() || roleField.Type != gjson.String {
			malformedLines++
			return true
		}
		roleStr := roleField.Str
		role, ok := deepSeekTUIRole(roleStr)
		if !ok {
			if !isDeepSeekTUISkippedRole(roleStr) {
				malformedLines++
				return true
			}
			// Validate non-display role payloads before skipping so malformed
			// blocks cannot silently replace an archived reply.
			contentField := msg.Get("content")
			if !contentField.Exists() || (contentField.Type != gjson.String && !contentField.IsArray()) {
				malformedLines++
				return true
			}
			if _, _, _, _, _, _, contentMalformed := extractDeepSeekTUIContent(contentField); contentMalformed {
				malformedLines++
			}
			return true
		}

		ts := parser.ParseTimestamp(msg.Get("timestamp").Str)
		if !ts.IsZero() {
			if startedAt.IsZero() || ts.Before(startedAt) {
				startedAt = ts
			}
			if ts.After(endedAt) {
				endedAt = ts
			}
		}

		if summary, ok := codeWhaleCheckpoint(msg); ok {
			boundary := parser.CompactBoundary(summary, ts)
			boundary.Ordinal = ordinal
			boundary.Role = parser.RoleSystem
			messages = append(messages, boundary)
			ordinal++
			return true
		}

		contentField := msg.Get("content")
		if !contentField.Exists() || (contentField.Type != gjson.String && !contentField.IsArray()) {
			malformedLines++
			return true
		}
		content, thinking, hasThinking, hasToolUse, calls, results, contentMalformed := extractDeepSeekTUIContent(contentField)
		if contentMalformed {
			malformedLines++
		}
		if strings.TrimSpace(content) == "" && len(calls) == 0 &&
			len(results) == 0 {
			return true
		}
		if role == parser.RoleUser && firstMessage == "" &&
			strings.TrimSpace(content) != "" {
			firstMessage = parser.Truncate(
				strings.ReplaceAll(content, "\n", " "),
				300,
			)
		}

		msgModel := msg.Get("model").Str
		if msgModel == "" {
			msgModel = model
		}
		messages = append(messages, parser.ParsedMessage{
			Ordinal:       ordinal,
			Role:          role,
			Content:       content,
			ThinkingText:  thinking,
			Timestamp:     ts,
			HasThinking:   hasThinking,
			HasToolUse:    hasToolUse,
			ContentLength: len(content),
			ToolCalls:     calls,
			ToolResults:   results,
			Model:         msgModel,
		})
		ordinal++
		return true
	})

	if len(messages) == 0 {
		return nil, nil, nil
	}

	sessionName := metadata.Get("title").Str
	if firstMessage == "" {
		firstMessage = sessionName
	}
	userCount := 0
	for _, msg := range messages {
		if msg.Role == parser.RoleUser && strings.TrimSpace(msg.Content) != "" {
			userCount++
		}
	}

	sess := &parser.ParsedSession{
		ID:               deepSeekTUIPrefix + rawID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentDeepSeekTUI,
		Cwd:              workspace,
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		MalformedLines:   malformedLines,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	return sess, messages, nil
}

func isDeepSeekTUISessionFile(name string) bool {
	if name == "latest.json" || name == "offline_queue.json" {
		return false
	}
	stem, ok := strings.CutSuffix(name, ".json")
	return ok && parser.IsValidSessionID(stem)
}

func deepSeekTUISessionIDFromPath(path string) string {
	name := filepath.Base(path)
	stem, ok := strings.CutSuffix(name, ".json")
	if !ok || !parser.IsValidSessionID(stem) {
		return ""
	}
	return stem
}

// codeWhaleCheckpoint returns the summary of a compaction checkpoint. Like
// CodeWhale, it requires the exact message shape, so a prompt that quotes a
// summary stays a prompt.
// Checked in the source, not in a real session:
// https://github.com/codewhale-hq/Codewhale/blob/fbfb04730783a5ba2242b3307939c3cda58a951e/crates/models/src/turn_classify.rs#L3-L42
func codeWhaleCheckpoint(msg gjson.Result) (string, bool) {
	blocks := msg.Get("content").Array()
	if msg.Get("role").Str != "user" || len(blocks) != 2 ||
		blocks[0].Get("type").Str != "text" || blocks[1].Get("type").Str != "text" ||
		blocks[1].Get("text").Str != CodeWhaleCheckpointMark {
		return "", false
	}
	summary := blocks[0].Get("text").Str
	return summary, strings.HasPrefix(summary, "Codewhale handoff note") ||
		strings.HasPrefix(summary, "Another language model started to solve this problem")
}

func deepSeekTUIRole(role string) (parser.RoleType, bool) {
	switch role {
	case "user":
		return parser.RoleUser, true
	case "assistant", "assistant_interrupted":
		return parser.RoleAssistant, true
	default:
		return "", false
	}
}

func isDeepSeekTUISkippedRole(role string) bool {
	switch role {
	case "system", "developer", "latest_reminder":
		return true
	default:
		return false
	}
}

func extractDeepSeekTUIContent(
	content gjson.Result,
) (string, string, bool, bool, []parser.ParsedToolCall, []parser.ParsedToolResult, bool) {
	if content.Type == gjson.String {
		return content.Str, "", false, false, nil, nil, false
	}
	if !content.IsArray() {
		return "", "", false, false, nil, nil, true
	}

	var (
		parts         []string
		thinkingParts []string
		calls         []parser.ParsedToolCall
		results       []parser.ParsedToolResult
		hasThinking   bool
		hasToolUse    bool
		malformed     bool
	)
	content.ForEach(func(_, block gjson.Result) bool {
		if !block.IsObject() {
			malformed = true
			return true
		}
		typeField := block.Get("type")
		if !typeField.Exists() || typeField.Type != gjson.String || typeField.Str == "" {
			malformed = true
			return true
		}
		switch typeField.Str {
		case "text":
			textField := block.Get("text")
			if !textField.Exists() || textField.Type != gjson.String {
				malformed = true
				return true
			}
			if textField.Str != "" {
				parts = append(parts, textField.Str)
			}
		case "thinking":
			thinkingField := block.Get("thinking")
			if !thinkingField.Exists() || thinkingField.Type != gjson.String {
				malformed = true
				return true
			}
			thinking := thinkingField.Str
			if thinking != "" {
				hasThinking = true
				thinkingParts = append(thinkingParts, thinking)
				parts = append(parts,
					"[Thinking]\n"+thinking+"\n[/Thinking]")
			}
		case "image_url":
			imgField := block.Get("image_url")
			urlField := imgField.Get("url")
			if !imgField.IsObject() || !urlField.Exists() || urlField.Type != gjson.String || urlField.Str == "" {
				malformed = true
				return true
			}
			if detail := imgField.Get("detail"); detail.Exists() && detail.Type != gjson.Null && detail.Type != gjson.String {
				malformed = true
				return true
			}
		case "file":
			fileID := block.Get("file_id")
			if !fileID.Exists() || fileID.Type != gjson.String || fileID.Str == "" {
				malformed = true
				return true
			}
		case "web_search_call":
			idField := block.Get("id")
			statusField := block.Get("status")
			if !idField.Exists() || idField.Type != gjson.String || idField.Str == "" ||
				!statusField.Exists() || statusField.Type != gjson.String || statusField.Str == "" {
				malformed = true
				return true
			}
		case "server_tool_calls":
			steps := block.Get("steps")
			if !steps.Exists() || !steps.IsArray() {
				malformed = true
				return true
			}
		case "tool_use", "server_tool_use":
			if call, ok := deepSeekTUIToolCall(block); ok {
				hasToolUse = true
				call.Rendering = parser.FormatToolUse(block)
				calls = append(calls, call)
				parts = append(parts, call.Rendering)
			} else {
				malformed = true
			}
		case "tool_result":
			if result, ok := deepSeekTUIToolResult(block, true); ok {
				results = append(results, result)
			} else {
				malformed = true
			}
		case "tool_search_tool_result", "code_execution_tool_result",
			"web_search_tool_result", "web_fetch_tool_result":
			if result, ok := deepSeekTUIToolResult(block, false); ok {
				results = append(results, result)
			} else {
				malformed = true
			}
		default:
			malformed = true
		}
		return true
	})

	return strings.Join(parts, "\n"),
		strings.Join(thinkingParts, "\n\n"),
		hasThinking, hasToolUse, calls, results, malformed
}

func deepSeekTUIToolCall(block gjson.Result) (parser.ParsedToolCall, bool) {
	idField := block.Get("id")
	if !idField.Exists() || idField.Type != gjson.String || idField.Str == "" {
		return parser.ParsedToolCall{}, false
	}
	nameField := block.Get("name")
	if !nameField.Exists() || nameField.Type != gjson.String || nameField.Str == "" {
		return parser.ParsedToolCall{}, false
	}
	name := nameField.Str
	input := block.Get("input")
	if !input.Exists() || input.Type == gjson.Null {
		return parser.ParsedToolCall{}, false
	}
	return parser.ParsedToolCall{
		ToolUseID: idField.Str,
		ToolName:  name,
		Category:  parser.NormalizeToolCategory(name),
		InputJSON: input.Raw,
	}, true
}

func deepSeekTUIToolResult(block gjson.Result, requireTextContent bool) (parser.ParsedToolResult, bool) {
	idField := block.Get("tool_use_id")
	if !idField.Exists() || idField.Type != gjson.String || idField.Str == "" {
		return parser.ParsedToolResult{}, false
	}
	toolUseID := idField.Str

	content := block.Get("content")
	if !content.Exists() || content.Type == gjson.Null {
		return parser.ParsedToolResult{}, false
	}
	if requireTextContent && content.Type != gjson.String {
		if !content.IsObject() {
			return parser.ParsedToolResult{}, false
		}
		if _, ok := deepSeekTUIObjectText(content); !ok {
			return parser.ParsedToolResult{}, false
		}
	}
	return parser.ParsedToolResult{
		ToolUseID:     toolUseID,
		ContentLength: deepSeekTUIContentLength(content),
		ContentRaw:    deepSeekTUIResultRaw(content),
	}, true
}

// deepSeekTUIObjectText extracts the string content from an object-shaped
// tool result such as {"output":"..."}. It reports whether a known field
// holds a string value, treating an empty string as present so a valid
// no-output result is not mistaken for a missing field.
func deepSeekTUIObjectText(content gjson.Result) (string, bool) {
	for _, key := range []string{"output", "text", "content"} {
		if field := content.Get(key); field.Exists() &&
			field.Type == gjson.String {
			return field.Str, true
		}
	}
	return "", false
}

func deepSeekTUIResultRaw(content gjson.Result) string {
	// Object results such as {"output":"..."} are not recognized by
	// DecodeContent's object branch (which handles only the iFlow shape),
	// so extract the known string field and store it as a plain string.
	if content.IsObject() {
		if text, ok := deepSeekTUIObjectText(content); ok {
			return stringutil.QuoteJSON(text)
		}
	}
	if content.Raw == "" {
		return `""`
	}
	return content.Raw
}

func deepSeekTUIContentLength(content gjson.Result) int {
	if content.Type == gjson.String {
		return len(content.Str)
	}
	if content.IsArray() {
		total := 0
		content.ForEach(func(_, block gjson.Result) bool {
			total += len(block.Get("text").Str)
			return true
		})
		return total
	}
	if content.IsObject() {
		if text, ok := deepSeekTUIObjectText(content); ok {
			return len(text)
		}
	}
	if content.Raw == "" {
		return 0
	}
	var decoded any
	if err := json.Unmarshal([]byte(content.Raw), &decoded); err == nil {
		if text, ok := decoded.(string); ok {
			return len(text)
		}
	}
	return len(content.Raw)
}

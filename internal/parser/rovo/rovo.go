package rovo

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
)

// rovoSessionFile is the document Rovo CLI, and the Rovo Dev CLI before it,
// writes in each <sessions>/<id>/ folder. It holds the pydantic-ai message
// history the agent replays on --restore and is rewritten whole every turn.
const rovoSessionFile = "session_context.json"

// parseRovoSession parses one session_context.json. A document without a
// message_history array is not a Rovo session and yields no session.
func parseRovoSession(
	ctx context.Context, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	data, err := io.ReadAll(ctxio.Reader{Context: ctx, Reader: f})
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if !gjson.ValidBytes(data) {
		return nil, nil, fmt.Errorf("rovo session %s is not valid JSON", path)
	}
	doc := gjson.ParseBytes(data)
	history := doc.Get("message_history")
	if !doc.IsObject() || !history.IsArray() {
		return nil, nil, nil
	}

	cwd := doc.Get("workspace_path").Str
	session := &parser.ParsedSession{
		ID:      "rovo:" + rovoSessionIDFromPath("", path),
		Project: parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, ""),
		Machine: machine,
		Agent:   parser.AgentRovo,
		Cwd:     cwd,
		// Current releases embed a copy of the folder's metadata.json in
		// the document; older Rovo Dev sessions have no embedded title.
		SessionName: doc.Get(`deps.artifacts.metadata\.json.title`).Str,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	// The top-level timestamp is the session's creation time in Unix
	// seconds; it precedes the first message.
	if created := doc.Get("timestamp"); created.Type == gjson.Number && created.Int() > 0 {
		session.StartedAt = time.Unix(created.Int(), 0).UTC()
	}

	messages, err := decodeRovoMessages(ctx, history, rovoTypedPrompts(doc.Get("prompts")))
	if err != nil {
		return nil, nil, err
	}
	firstMessage, userCount, err := parser.FirstMessageAndUserCountContext(ctx, messages)
	if err != nil {
		return nil, nil, err
	}
	session.FirstMessage = firstMessage
	session.UserMessageCount = userCount
	session.MessageCount = len(messages)
	for _, message := range messages {
		if message.Timestamp.IsZero() {
			continue
		}
		if session.StartedAt.IsZero() || message.Timestamp.Before(session.StartedAt) {
			session.StartedAt = message.Timestamp
		}
		if message.Timestamp.After(session.EndedAt) {
			session.EndedAt = message.Timestamp
		}
	}
	if err := parser.AccumulateMessageTokenUsageContext(ctx, session, messages); err != nil {
		return nil, nil, err
	}
	return session, messages, nil
}

// rovoTypedPrompts returns the prompts the user typed. Rovo also sends
// harness text as user-prompt parts (system reminders, iteration counters in
// older releases, images a tool returned), and only the prompts list tells
// them apart.
func rovoTypedPrompts(prompts gjson.Result) map[string]struct{} {
	typed := make(map[string]struct{})
	prompts.ForEach(func(_, prompt gjson.Result) bool {
		if prompt.Type == gjson.String && prompt.Str != "" {
			typed[prompt.Str] = struct{}{}
		}
		return true
	})
	return typed
}

func decodeRovoMessages(
	ctx context.Context, history gjson.Result, typed map[string]struct{},
) ([]parser.ParsedMessage, error) {
	messages := make([]parser.ParsedMessage, 0)
	var err error
	index := 0
	history.ForEach(func(_, message gjson.Result) bool {
		if err = parser.ContextErrEvery(ctx, index); err != nil {
			return false
		}
		index++
		switch message.Get("kind").Str {
		case "request":
			messages = appendRovoRequest(messages, message, typed)
		case "response":
			messages = appendRovoResponse(messages, message)
		}
		return true
	})
	return messages, err
}

// appendRovoRequest emits the parts of one model request in order. Tool
// returns and tool retries become tool results; system prompts are skipped.
func appendRovoRequest(
	messages []parser.ParsedMessage, request gjson.Result, typed map[string]struct{},
) []parser.ParsedMessage {
	timestamp := rovoMessageTimestamp(request)
	var results []parser.ParsedToolResult
	flushResults := func() {
		if len(results) == 0 {
			return
		}
		messages = append(messages, parser.ParsedMessage{
			Ordinal:     len(messages),
			Role:        parser.RoleUser,
			Timestamp:   timestamp,
			ToolResults: results,
		})
		results = nil
	}
	request.Get("parts").ForEach(func(_, part gjson.Result) bool {
		switch part.Get("part_kind").Str {
		case "user-prompt":
			flushResults()
			content := part.Get("content")
			text := rovoUserPromptText(content)
			if text == "" {
				return true
			}
			_, isTyped := typed[text]
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       len(messages),
				Role:          parser.RoleUser,
				Content:       text,
				Timestamp:     timestamp,
				IsSystem:      content.Type != gjson.String || !isTyped,
				ContentLength: len(text),
			})
		case "tool-return":
			results = append(results, rovoToolResult(part, rovoReturnStatus(part)))
		case "retry-prompt":
			// A retry prompt with a tool name answers a tool call whose
			// arguments failed validation, so it is that call's failed
			// result. Without one it retries the final output, not a call.
			if part.Get("tool_name").Str != "" {
				results = append(results, rovoToolResult(part, "errored"))
			}
		}
		return true
	})
	flushResults()
	return messages
}

// appendRovoResponse emits one assistant message per model response. A
// compaction part becomes its own boundary before the response.
func appendRovoResponse(messages []parser.ParsedMessage, response gjson.Result) []parser.ParsedMessage {
	timestamp := rovoMessageTimestamp(response)
	var parts, thinking []string
	var calls []parser.ParsedToolCall
	var results []parser.ParsedToolResult
	response.Get("parts").ForEach(func(_, part gjson.Result) bool {
		switch part.Get("part_kind").Str {
		case "text":
			if text := part.Get("content").Str; text != "" {
				parts = append(parts, text)
			}
		case "thinking":
			if text := part.Get("content").Str; text != "" {
				thinking = append(thinking, text)
				parts = append(parts, "[Thinking]\n"+text+"\n[/Thinking]")
			}
		case "tool-call", "builtin-tool-call":
			call := rovoToolCall(part)
			if call.ToolName == "" {
				return true
			}
			calls = append(calls, call)
			if call.Rendering != "" {
				parts = append(parts, call.Rendering)
			}
		case "builtin-tool-return":
			results = append(results, rovoToolResult(part, rovoReturnStatus(part)))
		case "compaction":
			if summary := part.Get("content").Str; summary != "" {
				boundary := parser.CompactBoundary(summary, timestamp)
				boundary.Ordinal = len(messages)
				messages = append(messages, boundary)
			}
		}
		return true
	})
	content := strings.Join(parts, "\n")
	message := parser.ParsedMessage{
		Ordinal:       len(messages),
		Role:          parser.RoleAssistant,
		Content:       content,
		ThinkingText:  strings.Join(thinking, "\n\n"),
		Timestamp:     timestamp,
		HasThinking:   len(thinking) > 0,
		HasToolUse:    len(calls) > 0,
		ContentLength: len(content),
		ToolCalls:     calls,
		ToolResults:   results,
		Model:         response.Get("model_name").Str,
		StopReason:    response.Get("finish_reason").Str,
	}
	applyRovoUsage(&message, response.Get("usage"))
	return append(messages, message)
}

// rovoMessageTimestamp reads the message timestamp. Requests from older
// releases carry none, so their first part timestamp stands in.
func rovoMessageTimestamp(message gjson.Result) time.Time {
	if ts := parser.ParseTimestamp(message.Get("timestamp").Str); !ts.IsZero() {
		return ts
	}
	var ts time.Time
	message.Get("parts").ForEach(func(_, part gjson.Result) bool {
		ts = parser.ParseTimestamp(part.Get("timestamp").Str)
		return ts.IsZero()
	})
	return ts
}

// rovoUserPromptText flattens user-prompt content. A list holds text items
// and binary attachments; each attachment becomes a marker.
func rovoUserPromptText(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.Str
	}
	var lines []string
	content.ForEach(func(_, item gjson.Result) bool {
		switch {
		case item.Type == gjson.String:
			if item.Str != "" {
				lines = append(lines, item.Str)
			}
		case item.Get("kind").Str == "binary":
			if strings.HasPrefix(item.Get("media_type").Str, "image/") {
				lines = append(lines, "[image]")
			} else {
				lines = append(lines, "[attachment]")
			}
		}
		return true
	})
	return strings.Join(lines, "\n")
}

// rovoToolCall reads a tool-call part. Arguments are an object or, for some
// model providers, a JSON-encoded string holding the object.
func rovoToolCall(part gjson.Result) parser.ParsedToolCall {
	name := part.Get("tool_name").Str
	args := part.Get("args")
	input := args.Raw
	if args.Type == gjson.String && gjson.Valid(args.Str) {
		input = args.Str
	}
	return parser.ParsedToolCall{
		ToolUseID: part.Get("tool_call_id").Str,
		ToolName:  name,
		Category:  parser.NormalizeToolCategory(name),
		InputJSON: input,
		Rendering: parser.ToolUseRendering(name, input),
	}
}

// rovoToolResult reads a tool return or retry prompt. Its content is a
// string or, for some tools and for argument validation errors, a JSON object
// or list, which is kept as JSON text.
func rovoToolResult(part gjson.Result, status string) parser.ParsedToolResult {
	result := parser.ParsedToolResult{
		ToolUseID: part.Get("tool_call_id").Str,
		Source:    "tool_result",
		Status:    status,
	}
	switch content := part.Get("content"); {
	case content.Type == gjson.String:
		result.ContentRaw = content.Raw
		result.ContentLength = len(content.Str)
	case content.IsObject() || content.IsArray():
		result.ContentText = content.Raw
		result.ContentLength = len(content.Raw)
	}
	return result
}

// rovoReturnStatus maps a tool return's pydantic-ai outcome. Releases before
// the outcome field write none.
func rovoReturnStatus(part gjson.Result) string {
	switch part.Get("outcome").Str {
	case "success":
		return "completed"
	case "failed":
		return "errored"
	case "denied":
		return "denied"
	}
	return ""
}

// applyRovoUsage normalizes one response's token usage. Current releases
// write pydantic-ai RequestUsage, whose input_tokens already includes cache
// reads and writes. Rovo Dev releases before pydantic-ai 1.0 wrote
// request_tokens and response_tokens with no cache breakdown.
func applyRovoUsage(pm *parser.ParsedMessage, usage gjson.Result) {
	var input, output int
	normalized := make(map[string]int)
	switch {
	case usage.Get("input_tokens").Exists():
		input = int(usage.Get("input_tokens").Int())
		output = int(usage.Get("output_tokens").Int())
		cacheRead := int(usage.Get("cache_read_tokens").Int())
		cacheWrite := int(usage.Get("cache_write_tokens").Int())
		normalized["input_tokens"] = input - cacheRead - cacheWrite
		normalized["cache_read_input_tokens"] = cacheRead
		normalized["cache_creation_input_tokens"] = cacheWrite
		normalized["output_tokens"] = output
	case usage.Get("request_tokens").Exists():
		input = int(usage.Get("request_tokens").Int())
		output = int(usage.Get("response_tokens").Int())
		normalized["input_tokens"] = input
		normalized["output_tokens"] = output
	default:
		return
	}
	encoded, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return
	}
	pm.TokenUsage = encoded
	pm.ContextTokens, pm.HasContextTokens = input, true
	pm.OutputTokens, pm.HasOutputTokens = output, true
}

func rovoSessionIDFromPath(_, path string) string {
	if filepath.Base(path) != rovoSessionFile {
		return ""
	}
	id := filepath.Base(filepath.Dir(path))
	if !parser.IsValidSessionID(id) {
		return ""
	}
	return id
}

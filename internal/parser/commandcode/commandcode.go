package commandcode

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

type commandCodeMeta struct {
	Title           string                `json:"title"`
	UserRenamed     bool                  `json:"userRenamed"`
	ProjectPath     string                `json:"projectPath"`
	Cwd             string                `json:"cwd"`
	ParentSessionID jsonutil.StrictString `json:"parentSessionId"`
	ForkedAt        string                `json:"forkedAt"`
}

// parseSessionContext parses a Command Code JSONL transcript.
func (p *commandCodeProvider) parseSessionContext(
	ctx context.Context, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	meta, err := loadCommandCodeMeta(path)
	if err != nil {
		return nil, nil, err
	}
	var (
		sessionID      string
		cwd            string
		gitBranch      string
		firstMessage   string
		startedAt      time.Time
		endedAt        time.Time
		ordinal        int
		userCount      int
		malformedLines int
		messages       []parser.ParsedMessage
		version        = "2"
		sessionName    string
		parentSession  = string(meta.ParentSessionID)
		forkTime       = parser.ParseTimestamp(meta.ForkedAt)
		model          string
	)

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			malformedLines++
			continue
		}

		root := gjson.Parse(line)
		if sessionID == "" {
			sid, err := commandCodeStrictString(root.Get("sessionId"))
			if err != nil {
				return nil, nil, fmt.Errorf("command-code %s sessionId: %w", path, err)
			}
			sessionID = sid
		}
		if cwd == "" {
			cwd = commandCodeCwd(root)
		}
		if gitBranch == "" {
			gitBranch = root.Get("gitBranch").Str
		}

		ts := parser.ParseTimestamp(root.Get("timestamp").Str)

		message := root
		switch root.Get("type").Str {
		case "session":
			version = root.Get("version").String()
			if root.Get("version").Int() > 3 {
				return nil, nil, fmt.Errorf("unsupported Command Code session format version %s", version)
			}
			if parentSession == "" {
				rawParent, err := commandCodeStrictString(root.Get("parentSession"))
				if err != nil {
					return nil, nil, fmt.Errorf("command-code %s parentSession: %w", path, err)
				}
				parentSession = parser.PiPersistedPathSessionID(rawParent)
			}
			if ts.After(forkTime) {
				forkTime = ts
			}
			continue
		case "session_info":
			sessionName = root.Get("name").Str
			continue
		case "model_change":
			model = root.Get("model").Str
			continue
		case "message":
			message = root.Get("message")
		}
		role := message.Get("role").Str
		content := message.Get("content")
		text, thinking, hasThinking, hasToolUse, toolCalls, toolResults, err := extractCommandCodeContent(content)
		if err != nil {
			return nil, nil, fmt.Errorf("command-code %s: %w", path, err)
		}
		text = strings.TrimSpace(text)

		inherited := parentSession != "" && !ts.IsZero() && !ts.After(forkTime)
		switch role {
		case "user":
			if text == "" && len(toolResults) == 0 {
				continue
			}
			if firstMessage == "" && text != "" {
				firstMessage = parser.Truncate(
					strings.ReplaceAll(text, "\n", " "),
					300,
				)
			}
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       text,
				ThinkingText:  thinking,
				Timestamp:     ts,
				HasThinking:   hasThinking,
				HasToolUse:    hasToolUse,
				ContentLength: len(text),
				ToolCalls:     toolCalls,
				ToolResults:   toolResults,
			})
			ordinal++
			if text != "" {
				userCount++
			}

		case "assistant":
			hasUsage := !inherited && root.Get("usage").Exists()
			if text == "" && !hasThinking &&
				len(toolCalls) == 0 && len(toolResults) == 0 && !hasUsage {
				continue
			}
			pm := parser.ParsedMessage{
				Ordinal:         ordinal,
				Role:            parser.RoleAssistant,
				Content:         text,
				ThinkingText:    thinking,
				Timestamp:       ts,
				HasThinking:     hasThinking,
				HasToolUse:      hasToolUse,
				ContentLength:   len(text),
				ToolCalls:       toolCalls,
				ToolResults:     toolResults,
				Model:           commandCodeFirstNonEmpty(root.Get("model").Str, model),
				ReasoningEffort: root.Get("effort").Str,
			}
			if hasUsage {
				applyCommandCodeUsage(&pm, root.Get("usage"))
			}
			messages = append(messages, pm)
			ordinal++

		case "tool":
			if len(toolResults) == 0 {
				continue
			}
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Timestamp:     ts,
				ContentLength: 0,
				ToolResults:   toolResults,
			})
			ordinal++
		default:
			continue
		}
		if inherited {
			messages[len(messages)-1].MarkInherited()
		} else if !ts.IsZero() {
			if startedAt.IsZero() || ts.Before(startedAt) {
				startedAt = ts
			}
			if endedAt.IsZero() || ts.After(endedAt) {
				endedAt = ts
			}
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading command-code %s: %w", path, err)
	}
	if len(messages) == 0 {
		return nil, nil, nil
	}

	if startedAt.IsZero() && parentSession != "" {
		startedAt, endedAt = forkTime, forkTime
	}
	if cwd == "" {
		cwd = commandCodeFirstNonEmpty(meta.Cwd, meta.ProjectPath)
	}
	if firstMessage == "" {
		firstMessage = meta.Title
	}
	sessionName = commandCodeFirstNonEmpty(sessionName, meta.Title)
	if sessionID == "" || version == "3" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}

	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	if project == "" {
		project = parser.NormalizeName(filepath.Base(filepath.Dir(path)))
	}

	sess := &parser.ParsedSession{
		ID:               "commandcode:" + sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentCommandCode,
		Cwd:              cwd,
		GitBranch:        gitBranch,
		SourceVersion:    version,
		MalformedLines:   malformedLines + lr.SkippedLines(),
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	if parentSession != "" {
		sess.ParentSessionID = "commandcode:" + parentSession
		sess.RelationshipType = parser.RelFork
	}
	parser.AccumulateMessageTokenUsage(sess, messages)
	return sess, messages, nil
}

func applyCommandCodeUsage(pm *parser.ParsedMessage, usage gjson.Result) {
	if !usage.Exists() {
		return
	}
	input := usage.Get("inputTokens")
	output := usage.Get("outputTokens")
	read := usage.Get("cacheReadTokens")
	write := usage.Get("cacheWriteTokens")
	write1h := usage.Get("cacheWriteTokens1h").Int()
	uncached := max(input.Int()-read.Int()-write.Int(), 0)
	pm.TokenUsage = []byte(fmt.Sprintf(`{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_1h_input_tokens":%d}}`, uncached, output.Int(), read.Int(), write.Int(), write1h))
	pm.OutputTokens = int(output.Int())
	pm.HasOutputTokens = output.Exists()
	pm.ContextTokens = int(uncached + read.Int() + write.Int())
	pm.HasContextTokens = input.Exists() || read.Exists() || write.Exists()
}

func loadCommandCodeMeta(path string) (commandCodeMeta, error) {
	metaPath := strings.TrimSuffix(path, ".jsonl") + ".meta.json"
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return commandCodeMeta{}, nil //nolint:nilerr // optional sidecar metadata
	}
	var meta commandCodeMeta
	if err := jsonutil.Unmarshal(data, &meta); err != nil {
		if errors.Is(err, jsonutil.ErrInvalidStrictString) {
			return commandCodeMeta{}, fmt.Errorf("command-code metadata %s: %w", metaPath, err)
		}
		return commandCodeMeta{}, nil
	}
	return meta, nil
}

func commandCodeStrictString(res gjson.Result) (string, error) {
	if !res.Exists() || res.Type != gjson.String {
		return "", nil
	}
	var s jsonutil.StrictString
	if err := jsonutil.Unmarshal([]byte(res.Raw), &s); err != nil {
		return "", err
	}
	return string(s), nil
}

func commandCodeCwd(root gjson.Result) string {
	for _, key := range []string{
		"metadata.cwd",
		"metadata.projectPath",
		"metadata.context.cwd",
		"cwd",
	} {
		if v := root.Get(key).Str; v != "" {
			return v
		}
	}
	return ""
}

func extractCommandCodeContent(
	content gjson.Result,
) (string, string, bool, bool, []parser.ParsedToolCall, []parser.ParsedToolResult, error) {
	if content.Type == gjson.String {
		return content.Str, "", false, false, nil, nil, nil
	}
	if !content.IsArray() {
		return "", "", false, false, nil, nil, nil
	}

	var (
		textParts     []string
		thinkingParts []string
		toolCalls     []parser.ParsedToolCall
		toolResults   []parser.ParsedToolResult
		hasThinking   bool
		hasToolUse    bool
		idErr         error
	)

	content.ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "text":
			if text := block.Get("text").Str; text != "" {
				textParts = append(textParts, text)
			}
		case "reasoning", "thinking":
			thinking := commandCodeFirstNonEmpty(
				block.Get("text").Str,
				block.Get("thinking").Str,
			)
			if thinking != "" {
				hasThinking = true
				thinkingParts = append(thinkingParts, thinking)
			}
		case "tool-call", "tool_use":
			toolName := commandCodeFirstNonEmpty(
				block.Get("toolName").Str,
				block.Get("name").Str,
			)
			if toolName == "" {
				return true
			}
			toolUseID, err := blockID(block, "toolCallId", "id")
			if err != nil {
				idErr = err
				return false
			}
			hasToolUse = true
			input := block.Get("input")
			inputJSON := jsonutil.SanitizeRawJSON(jsontext.Value(input.Raw))
			if inputJSON == "" {
				inputJSON = "{}"
			}
			toolCalls = append(toolCalls, parser.ParsedToolCall{
				ToolUseID: toolUseID,
				ToolName:  toolName,
				Category:  parser.NormalizeToolCategory(toolName),
				InputJSON: inputJSON,
			})
		case "tool-result", "tool_result":
			toolUseID, err := blockID(block, "toolCallId", "tool_use_id")
			if err != nil {
				idErr = err
				return false
			}
			contentRaw, contentLen := commandCodeToolResultContent(block)
			if toolUseID == "" || contentRaw == "" {
				return true
			}
			toolResults = append(toolResults, parser.ParsedToolResult{
				ToolUseID:     toolUseID,
				ContentLength: contentLen,
				ContentRaw:    contentRaw,
			})
		}
		return true
	})
	if idErr != nil {
		return "", "", false, false, nil, nil, idErr
	}

	return strings.Join(textParts, "\n"),
		strings.Join(thinkingParts, "\n\n"),
		hasThinking, hasToolUse, toolCalls, toolResults, nil
}

func commandCodeToolResultContent(block gjson.Result) (string, int) {
	output := block.Get("output")
	if !output.Exists() {
		output = block.Get("content")
	}
	if output.Exists() {
		if output.IsObject() {
			if value := output.Get("value"); value.Exists() &&
				value.Type == gjson.String {
				return strconv.Quote(value.Str), len(value.Str)
			}
		}
		return output.Raw, parser.ToolResultContentLength(output)
	}

	for _, key := range []string{"text", "error", "value"} {
		if text := block.Get(key).Str; text != "" {
			return strconv.Quote(text), len(text)
		}
	}
	return "", 0
}

func blockID(block gjson.Result, keys ...string) (string, error) {
	for _, key := range keys {
		res := block.Get(key)
		value, err := commandCodeStrictString(res)
		if err != nil {
			return "", fmt.Errorf("%s: %w", key, err)
		}
		if value != "" {
			return value, nil
		}
	}
	return "", nil
}

func commandCodeFirstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// ABOUTME: Parses Gemini CLI session JSON files into structured session data.
// ABOUTME: Extracts messages, tool calls, thinking blocks, and token usage.
package gemini

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

var errGeminiMissingSessionID = errors.New("missing sessionId")

// geminiTokens holds token usage counts from a Gemini message.
type geminiTokens struct {
	Input    int
	Output   int
	Cached   int
	Thoughts int
}

// extractGeminiTokens reads the tokens object from a Gemini
// message and returns the parsed counts.
func extractGeminiTokens(msg gjson.Result) geminiTokens {
	tok := msg.Get("tokens")
	if !tok.Exists() {
		return geminiTokens{}
	}
	return geminiTokens{
		Input:    int(tok.Get("input").Int()),
		Output:   int(tok.Get("output").Int()),
		Cached:   int(tok.Get("cached").Int()),
		Thoughts: int(tok.Get("thoughts").Int()),
	}
}

// normalizedGeminiTokenUsage maps Gemini's token counts onto the
// Anthropic-style shape used by usage and cost queries. Thoughts
// tokens are billed at the output rate, so they fold into
// output_tokens here.
func normalizedGeminiTokenUsage(tok geminiTokens) jsontext.Value {
	payload := map[string]int{
		"input_tokens":            tok.Input,
		"output_tokens":           tok.Output + tok.Thoughts,
		"cache_read_input_tokens": tok.Cached,
	}
	raw, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return nil
	}
	return raw
}

// parseSession parses a Gemini CLI session JSON file into the session and
// messages the provider consumes. Unlike Claude/Codex JSONL, each Gemini file
// is a single JSON document containing all messages. This is the provider-owned
// parse entrypoint; the package-level free function was folded onto the
// provider.
func (p *geminiProvider) parseSession(
	path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}

	valid := parser.ValidJSONBytes(data)
	var root gjson.Result
	if valid {
		root = gjson.ParseBytes(data)
		if root.Get("messages").IsArray() ||
			root.Get("sessionId").Exists() {
			return parseGeminiJSONObject(
				path, project, machine, info, root,
			)
		}
	}
	if strings.EqualFold(filepath.Ext(path), ".jsonl") ||
		bytes.IndexByte(data, '\n') >= 0 {
		return parseGeminiJSONL(
			path, project, machine, info, data,
		)
	}
	return nil, nil, fmt.Errorf("invalid Gemini session in %s", path)
}

func parseGeminiJSONObject(
	path, project, machine string,
	info os.FileInfo,
	root gjson.Result,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	sessionID := root.Get("sessionId").Str
	if sessionID == "" {
		return nil, nil, fmt.Errorf(
			"%w in %s", errGeminiMissingSessionID, path,
		)
	}

	startTime := parser.ParseTimestamp(root.Get("startTime").Str)
	lastUpdated := parser.ParseTimestamp(root.Get("lastUpdated").Str)

	var messages []parser.ParsedMessage
	appendMessage := func(msg gjson.Result) {
		messages = append(messages, parseGeminiMessage(msg, len(messages))...)
	}

	root.Get("messages").ForEach(
		func(_, msg gjson.Result) bool {
			appendMessage(msg)
			return true
		},
	)
	return buildGeminiSession(
		path, project, machine, info,
		sessionID, startTime, lastUpdated,
		root.Get("summary").Str, messages,
	), messages, nil
}

func parseGeminiJSONL(
	path, project, machine string,
	info os.FileInfo,
	data []byte,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	var (
		sessionID   string
		startTime   time.Time
		lastUpdated time.Time
		summary     string
		records     = make([]gjson.Result, 0)
		recordIDs   = make(map[string]int)
		withdrawn   = make(map[int]bool)
	)
	var skipped int
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		line = bytes.TrimSpace(line)
		if parser.NestsTooDeep(line) {
			skipped++
			continue
		}
		if len(line) == 0 {
			continue
		}
		if !gjson.ValidBytes(line) {
			// Tolerate malformed lines: Gemini appends to this
			// file while the session is live, so a watcher scan
			// can race a partial trailing write. Matches the
			// Claude JSONL parser's skip-invalid behavior.
			continue
		}
		rec := gjson.ParseBytes(line)
		if id := rec.Get("sessionId").Str; id != "" {
			if sessionID == "" {
				sessionID = id
			}
			if startTime.IsZero() {
				startTime = parser.ParseTimestamp(
					rec.Get("startTime").Str,
				)
			}
			if ts := parser.ParseTimestamp(
				rec.Get("lastUpdated").Str,
			); ts.After(lastUpdated) {
				lastUpdated = ts
			}
			if value := rec.Get("summary"); value.Exists() {
				summary = value.Str
			}
		}
		if ts := parser.ParseTimestamp(
			rec.Get("$set.lastUpdated").Str,
		); ts.After(lastUpdated) {
			lastUpdated = ts
		}
		// saveSummary appends {"$set":{"summary":...}}; the latest wins.
		if value := rec.Get("$set.summary"); value.Exists() {
			summary = value.Str
		}

		if target := rec.Get("$rewindTo"); target.Exists() {
			if start, ok := recordIDs[target.Str]; ok {
				for i := start; i < len(records); i++ {
					delete(recordIDs, records[i].Get("id").Str)
					withdrawn[i] = true
				}
			}
			continue
		}
		msgID := rec.Get("id").Str
		if msgID != "" {
			// Later record with same id replaces the earlier one in
			// place. Assumes Gemini does not reuse ids across roles
			// (user vs gemini); collisions would silently flip the
			// slot's role while keeping its chronological position.
			if idx, ok := recordIDs[msgID]; ok {
				records[idx] = rec
				continue
			}
			recordIDs[msgID] = len(records)
		}
		records = append(records, rec)
	}
	if sessionID == "" {
		return nil, nil, fmt.Errorf(
			"%w in %s", errGeminiMissingSessionID, path,
		)
	}

	messages := make([]parser.ParsedMessage, 0, len(records))
	for i, rec := range records {
		parsed := parseGeminiMessage(rec, len(messages))
		if withdrawn[i] {
			for j := range parsed {
				parsed[j].Withdraw()
			}
		}
		messages = append(messages, parsed...)
	}
	session := buildGeminiSession(
		path, project, machine, info,
		sessionID, startTime, lastUpdated,
		summary, messages,
	)
	session.MalformedLines = skipped
	return session, messages, nil
}

func parseGeminiMessage(
	msg gjson.Result, ordinal int,
) []parser.ParsedMessage {
	msgType := msg.Get("type").Str
	if msgType != "user" && msgType != "gemini" {
		return nil
	}

	role := parser.RoleUser
	if msgType == "gemini" {
		role = parser.RoleAssistant
	}
	content, hasThinking, hasToolUse, tcs, trs := extractGeminiContent(msg)
	if strings.TrimSpace(content) == "" && role != parser.RoleAssistant {
		return nil
	}

	tok := extractGeminiTokens(msg)
	var tokenUsage jsontext.Value
	tokResult := msg.Get("tokens")
	if tokResult.Exists() {
		tokenUsage = normalizedGeminiTokenUsage(tok)
	}
	parsed := parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          role,
		Content:       content,
		Timestamp:     parser.ParseTimestamp(msg.Get("timestamp").Str),
		HasThinking:   hasThinking,
		HasToolUse:    hasToolUse,
		ContentLength: len(content),
		ToolCalls:     tcs,
		ToolResults:   trs,
		Model:         msg.Get("model").String(),
		TokenUsage:    tokenUsage,
		ContextTokens: tok.Input + tok.Cached,
		OutputTokens:  tok.Output + tok.Thoughts,
		HasContextTokens: tokResult.Get("input").Exists() ||
			tokResult.Get("cached").Exists(),
		HasOutputTokens: tokResult.Get("output").Exists() ||
			tokResult.Get("thoughts").Exists(),
		TokenPresenceKnown: true,
	}
	if strings.TrimSpace(content) == "" {
		if usage, ok := parser.UsageOnlyMessage(parsed); ok {
			return []parser.ParsedMessage{usage}
		}
		return nil
	}
	if role == parser.RoleUser {
		text := strings.TrimSpace(content)
		_, session := parser.WrappedText(text, "session_context")
		_, hook := parser.WrappedText(text, "hook_context")
		parsed.IsSystem = session || hook
		display := strings.Join(geminiTextParts(msg.Get("displayContent"), false), "\n\n")
		if !parsed.IsSystem && display != "" && display != content && strings.Contains(content, "--- Content from referenced files ---") {
			parts := geminiTextParts(msg.Get("content"), true)
			if len(parts) > 1 {
				parts = parts[1:]
			}
			parsed.Content, parsed.ContentLength = display, len(display)
			if len(parts) > 0 {
				return []parser.ParsedMessage{parsed, parser.AttachedText(parsed, strings.Join(parts, "\n\n"))}
			}
		}
	}
	return []parser.ParsedMessage{parsed}
}

func applyGeminiCumulativeDeltas(messages []parser.ParsedMessage) {
	var prevInput, prevCached int
	for i := range messages {
		if !messages[i].HasContextTokens {
			continue
		}

		var usage struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
			Cached int `json:"cache_read_input_tokens"`
		}
		if messages[i].TokenUsage != nil {
			_ = json.Unmarshal(messages[i].TokenUsage, &usage)
		}

		inputDelta := usage.Input - prevInput
		cachedDelta := usage.Cached - prevCached
		if inputDelta < 0 {
			inputDelta = usage.Input
		}
		if cachedDelta < 0 {
			cachedDelta = usage.Cached
		}

		messages[i].ContextTokens = inputDelta + cachedDelta

		if messages[i].TokenUsage != nil {
			payload := map[string]int{
				"input_tokens":            inputDelta,
				"output_tokens":           usage.Output,
				"cache_read_input_tokens": cachedDelta,
			}
			if raw, err := json.Marshal(payload, json.Deterministic(true)); err == nil {
				messages[i].TokenUsage = raw
			}
		}

		prevInput = usage.Input
		prevCached = usage.Cached
	}
}

func buildGeminiSession(
	path, project, machine string,
	info os.FileInfo,
	sessionID string,
	startTime, lastUpdated time.Time,
	summary string,
	messages []parser.ParsedMessage,
) *parser.ParsedSession {
	applyGeminiCumulativeDeltas(messages)
	// Gemini CLI shows its generated summary as the session's name.
	sessionName := strings.TrimSpace(summary)
	var firstMessage string
	var userCount int
	for _, m := range messages {
		if m.Role == parser.RoleUser && !m.IsSystem && m.Content != "" {
			if userCount == 0 {
				firstMessage = parser.Truncate(strings.ReplaceAll(m.Content, "\n", " "), 300)
			}
			userCount++
		}
	}
	if firstMessage == "" {
		firstMessage = parser.Truncate(sessionName, 300)
	}

	sess := &parser.ParsedSession{
		ID:               "gemini:" + sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentGemini,
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startTime,
		EndedAt:          lastUpdated,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	parser.AccumulateMessageTokenUsage(sess, messages)
	return sess
}

func geminiTextParts(content gjson.Result, showImages bool) []string {
	var parts []string

	if content.Type == gjson.String {
		if t := content.Str; t != "" {
			parts = append(parts, t)
		}
	} else if content.IsArray() {
		content.ForEach(func(_, part gjson.Result) bool {
			if showImages && parser.GeminiImagePart(part) {
				parts = append(parts, parser.ImageMarker)
			}
			if t := part.Get("text").Str; t != "" {
				parts = append(parts, t)
			}
			return true
		})
	}

	return parts
}

// extractGeminiContent builds readable text from a Gemini
// message, including its content, thoughts, and tool calls.
func extractGeminiContent(
	msg gjson.Result,
) (string, bool, bool, []parser.ParsedToolCall, []parser.ParsedToolResult) {
	var (
		parts       []string
		parsed      []parser.ParsedToolCall
		results     []parser.ParsedToolResult
		hasThinking bool
		hasToolUse  bool
	)

	// Extract thoughts (appear before content chronologically)
	thoughts := msg.Get("thoughts")
	if thoughts.IsArray() {
		thoughts.ForEach(func(_, thought gjson.Result) bool {
			desc := thought.Get("description").Str
			if desc != "" {
				hasThinking = true
				subj := thought.Get("subject").Str
				if subj != "" {
					parts = append(parts,
						fmt.Sprintf(
							"[Thinking]\n%s\n%s\n[/Thinking]",
							subj, desc,
						),
					)
				} else {
					parts = append(parts,
						"[Thinking]\n"+desc+"\n[/Thinking]",
					)
				}
			}
			return true
		})
	}

	// Extract main content (string or Part[] array)
	content := msg.Get("content")
	showImages := msg.Get("type").Str == "user" && !content.Get("#(functionResponse)").Exists()
	parts = append(parts, geminiTextParts(content, showImages)...)

	// Extract tool calls and inline results
	toolCalls := msg.Get("toolCalls")
	if toolCalls.IsArray() {
		toolCalls.ForEach(func(_, tc gjson.Result) bool {
			hasToolUse = true
			name := tc.Get("name").Str
			tcID := tc.Get("id").Str
			rendering := parser.FormatGeminiToolCall(tc)
			if name != "" {
				args := tc.Get("args")
				var skillName string
				if name == "activate_skill" {
					skillName = args.Get("name").Str
				}
				parsed = append(parsed, parser.ParsedToolCall{
					SkillName: skillName,
					ToolName:  name,
					Category:  parser.NormalizeToolCategory(name),
					ToolUseID: tcID,
					InputJSON: args.Raw,
					Rendering: rendering,
				})
				tc.Get("result").ForEach(
					func(_, r gjson.Result) bool {
						response := r.Get("functionResponse.response")
						output := response.Get("output")
						failure := response.Get("error")
						if !output.Exists() && !failure.Exists() {
							return true
						}
						result := parser.ParsedToolResult{ToolUseID: r.Get("functionResponse.id").Str}
						if result.ToolUseID == "" {
							result.ToolUseID = tcID
						}
						if failure.Exists() {
							result.Status = "errored"
							result.Source = "functionResponse"
						}
						if output.Exists() && failure.Exists() {
							result.ContentText = parser.DecodeContentValue(output) + "\n" + parser.DecodeContentValue(failure)
							result.ContentLength = len(result.ContentText)
						} else {
							if !output.Exists() {
								output = failure
							}
							result.ContentRaw = output.Raw
							result.ContentLength = parser.ToolResultContentLength(output)
						}
						results = append(results, result)
						return true
					},
				)
			}
			parts = append(parts, rendering)
			return true
		})
	}

	return strings.Join(parts, "\n\n"),
		hasThinking, hasToolUse, parsed, results
}

// GeminiSessionID extracts the sessionId field from raw
// Gemini session JSON data without fully parsing.
func GeminiSessionID(data []byte) string {
	if id := gjson.GetBytes(data, "sessionId").Str; id != "" {
		return id
	}
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		line = bytes.TrimSpace(line)
		if len(line) == 0 || !parser.ValidJSONBytes(line) {
			continue
		}
		if id := gjson.GetBytes(line, "sessionId").Str; id != "" {
			return id
		}
	}
	return ""
}

package evener

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

type evenerHeader struct {
	Kind             string                `json:"kind"`
	FormatVersion    int                   `json:"format_version"`
	SessionID        jsonutil.StrictString `json:"session_id"`
	ParentSessionID  jsonutil.StrictString `json:"parent_session_id"`
	ParentToolCallID jsonutil.StrictString `json:"parent_tool_call_id"`
	CreatedAt        time.Time             `json:"created_at"`
	ProfileID        string                `json:"profile_id"`
	Model            string                `json:"model"`
	WorkingDir       string                `json:"working_dir"`
	BuildVersion     string                `json:"build_version"`
	Depth            int                   `json:"depth"`
	SystemPrompt     string                `json:"system_prompt"`
	Task             string                `json:"task"`
	AgentTasks       jsontext.Value        `json:"agent_tasks"`
}

type evenerMeta struct {
	ID              jsonutil.StrictString `json:"id"`
	Name            string                `json:"name"`
	ParentSessionID jsonutil.StrictString `json:"parent_session_id"`
	DivergenceTurn  int                   `json:"divergence_turn"`
	IsSubagent      bool                  `json:"is_subagent"`
}

type evenerTurn struct {
	Kind      string    `json:"kind"`
	Timestamp time.Time `json:"timestamp"`
	Message   struct {
		Content []evenerContent `json:"content"`
	} `json:"message"`
	SteeringSource   string                `json:"steering_source"`
	Usage            *evenerUsage          `json:"usage"`
	ResponseModel    string                `json:"response_model"`
	ResponseProvider string                `json:"response_provider"`
	StableTurnID     jsonutil.StrictString `json:"stable_turn_id"`
	ModelSwitch      *struct {
		NewProvider string `json:"new_provider"`
		NewModel    string `json:"new_model"`
	} `json:"model_switch"`
	Error               jsontext.Value `json:"error"`
	Hook                jsontext.Value `json:"hook"`
	AttentionResolution jsontext.Value `json:"attention_resolution"`
}

type evenerContent struct {
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Thinking *struct {
		Text    string   `json:"text"`
		Summary []string `json:"summary"`
	} `json:"thinking"`
	Image    jsontext.Value `json:"image"`
	Audio    jsontext.Value `json:"audio"`
	Document *struct {
		FileName string `json:"file_name"`
	} `json:"document"`
	WebSearch *struct {
		Query string `json:"query"`
	} `json:"web_search"`
	ToolCall *struct {
		ID              jsonutil.StrictString `json:"id"`
		Name            string                `json:"name"`
		Arguments       jsontext.Value        `json:"arguments"`
		ParsedArguments jsontext.Value        `json:"parsed_arguments"`
	} `json:"tool_call"`
	ToolResult *struct {
		ToolCallID jsonutil.StrictString `json:"tool_call_id"`
		Content    jsontext.Value        `json:"content"`
		IsError    bool                  `json:"is_error"`
		ImageData  string                `json:"image_data"`
		ToolState  jsontext.Value        `json:"tool_state"`
	} `json:"tool_result"`
}

type evenerUsage struct {
	Input        *int `json:"input_tokens"`
	Output       *int `json:"output_tokens"`
	Reasoning    *int `json:"reasoning_tokens"`
	CacheRead    *int `json:"cache_read_tokens"`
	CacheWrite   *int `json:"cache_write_tokens"`
	CacheWrite1h *int `json:"cache_write_1h_tokens"`
}

type evenerEntry struct {
	turn evenerTurn
	raw  jsontext.Value
}
type evenerTranscript struct {
	header    evenerHeader
	entries   []evenerEntry
	file      parser.FileInfo
	truncated bool
}

func parseEvenerSession(ctx context.Context, path, machine string) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	transcript, meta, metaPresent, err := readEvenerSource(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	h := transcript.header
	parentID := string(h.ParentSessionID)
	if meta.ParentSessionID != "" {
		parentID = string(meta.ParentSessionID)
	}
	sess := &parser.ParsedSession{ID: "evener:" + string(h.SessionID), Agent: parser.AgentEvener, Machine: machine, Cwd: h.WorkingDir, SourceVersion: h.BuildVersion, StartedAt: h.CreatedAt, File: transcript.file, IsTruncated: transcript.truncated, SessionName: meta.Name, SessionNamePresent: metaPresent}
	sess.Project = parser.ExtractProjectFromCwdWithBranchContext(ctx, h.WorkingDir, "")
	if parentID != "" {
		sess.ParentSessionID = "evener:" + parentID
		if meta.DivergenceTurn > 0 {
			sess.RelationshipType = parser.RelFork
		} else if meta.IsSubagent {
			sess.RelationshipType = parser.RelSubagent
		}
	}
	skip := 0
	// Forks copy source turns, including diagnostics and model changes. Verify
	// that exact semantic prefix before removing any of the child's history.
	if parentPath := evenerForkParentPath(path, meta); parentPath != "" {
		count := meta.DivergenceTurn - 1
		parentInfo, statErr := os.Lstat(parentPath)
		if count <= len(transcript.entries) && statErr == nil && parentInfo.Mode().IsRegular() {
			parent, _, _, readErr := readEvenerSource(ctx, parentPath)
			if readErr == nil && !parent.truncated && len(parent.entries) >= count {
				equal := true
				for i := range count {
					if !bytes.Equal(transcript.entries[i].raw, parent.entries[i].raw) {
						equal = false
						break
					}
				}
				if equal {
					skip = count
				}
			}
		}
	}
	model, provider := h.Model, h.ProfileID
	var messages []parser.ParsedMessage
	// Initial instructions are system context, never the first human prompt
	// or an additional usage-bearing response.
	for _, initial := range []struct{ kind, content string }{
		{"system_prompt", h.SystemPrompt},
		{"initial_task", h.Task},
		{"agent_tasks", string(h.AgentTasks)},
	} {
		content := strings.TrimSpace(initial.content)
		if content == "" || (initial.kind == "agent_tasks" && (content == "null" || content == "[]")) {
			continue
		}
		messages = append(messages, parser.ParsedMessage{
			Ordinal: len(messages), Role: parser.RoleSystem, IsSystem: true,
			Content: content, ContentLength: len(content), Timestamp: h.CreatedAt,
			SourceType: "header", SourceSubtype: initial.kind,
		})
	}
	type callLocation struct{ message, call int }
	calls := map[string]callLocation{}
	for i, entry := range transcript.entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		turn := entry.turn
		if turn.Kind == "MODEL_SWITCH" {
			model, provider = "", ""
			if turn.ModelSwitch != nil {
				model, provider = turn.ModelSwitch.NewModel, turn.ModelSwitch.NewProvider
			}
		}
		if i < skip {
			continue
		}
		msg := evenerMessage(entry, len(messages))
		if turn.Kind == "ASSISTANT" {
			msg.Model, msg.ProviderID = model, provider
			if turn.ResponseModel != "" {
				msg.Model = turn.ResponseModel
			}
			if turn.ResponseProvider != "" {
				msg.ProviderID = turn.ResponseProvider
			}
			if err := applyEvenerUsage(&msg, turn.Usage); err != nil {
				return nil, nil, err
			}
		}
		for j, call := range msg.ToolCalls {
			if call.ToolUseID != "" {
				calls[call.ToolUseID] = callLocation{len(messages), j}
			}
		}
		messages = append(messages, msg)
		for _, part := range turn.Message.Content {
			if part.ToolResult == nil {
				continue
			}
			result := part.ToolResult
			callID := string(result.ToolCallID)
			if location, ok := calls[callID]; ok {
				status := "completed"
				if result.IsError {
					status = "error"
				}
				event := parser.ParsedToolResultEvent{ToolUseID: callID, Source: "tool_result", Status: status, Content: evenerResultText(part), Timestamp: turn.Timestamp}
				tc := &messages[location.message].ToolCalls[location.call]
				if tc.ToolName == "delegate" || tc.ToolName == "delegate_send" || tc.ToolName == "job_status" {
					var state struct {
						Type          string                `json:"type"`
						TranscriptRef jsonutil.StrictString `json:"transcript_ref"`
						DelegateID    jsonutil.StrictString `json:"delegate_id"`
						Status        string                `json:"status"`
					}
					if err := jsonutil.Unmarshal(result.ToolState, &state); errors.Is(err, jsonutil.ErrInvalidStrictString) {
						return nil, nil, fmt.Errorf("evener tool state: %w", err)
					} else if err == nil && state.Type == "delegate" {
						if id, ok := strings.CutPrefix(string(state.TranscriptRef), "local:"); ok && id != "" && !strings.ContainsAny(id, "/\\:") {
							tc.Category = "Task"
							tc.SubagentSessionID = "evener:" + id
							event.SubagentSessionID = tc.SubagentSessionID
						}
						event.AgentID = string(state.DelegateID)
						if !result.IsError && state.Status != "" {
							event.Status = state.Status
						}
					}
				}
				tc.ResultEvents = append(tc.ResultEvents, event)
			}
		}
		if msg.Role == parser.RoleUser && msg.Content != "" {
			sess.UserMessageCount++
			if sess.FirstMessage == "" {
				sess.FirstMessage = stringutil.TruncateRunes(msg.Content, 300, "")
			}
		}
		if msg.Timestamp.After(sess.EndedAt) {
			sess.EndedAt = msg.Timestamp
		}
	}
	sess.MessageCount = len(messages)
	if err := parser.AccumulateMessageTokenUsageContext(ctx, sess, messages); err != nil {
		return nil, nil, err
	}
	return sess, messages, ctx.Err()
}

// Fork verification uses the same source validation as the parent's import,
// without recursively parsing its ancestry or normalized messages.
func readEvenerSource(ctx context.Context, path string) (evenerTranscript, evenerMeta, bool, error) {
	transcript, err := readEvenerTranscript(ctx, path)
	if err != nil {
		return transcript, evenerMeta{}, false, err
	}
	meta, present, err := readEvenerMeta(path)
	if err != nil {
		return transcript, meta, present, err
	}
	if meta.ParentSessionID != "" && transcript.header.ParentSessionID != "" && meta.ParentSessionID != transcript.header.ParentSessionID {
		return transcript, meta, present, errors.New("evener parent identities disagree")
	}
	return transcript, meta, present, nil
}

// readEvenerTranscript accepts only newline-framed v2 records. A valid JSON
// value without its final newline is still an uncommitted writer tail.
func readEvenerTranscript(ctx context.Context, path string) (evenerTranscript, error) {
	var out evenerTranscript
	if err := ctx.Err(); err != nil {
		return out, err
	}
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return out, err
	}
	out.file = parser.FileInfo{Path: path, Size: info.Size(), Mtime: info.ModTime().UnixNano()}
	reader := bufio.NewReader(&parser.CountingReader{Ctx: ctx, R: f})
	headerSeen := false
	for lineNo := 1; ; lineNo++ {
		line, complete, readErr := readEvenerLine(reader)
		if readErr != nil {
			return out, fmt.Errorf("evener line %d: %w", lineNo, readErr)
		}
		if !complete {
			out.truncated = len(line) > 0
			break
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !headerSeen {
			if err := jsonutil.Unmarshal(line, &out.header); err != nil {
				return out, fmt.Errorf("decode Evener header: %w", err)
			}
			if out.header.Kind != "header" || out.header.FormatVersion != 2 {
				return out, errors.New("unsupported Evener transcript: require semantic format_version 2")
			}
			if out.header.SessionID == "" || filepath.Base(path) != string(out.header.SessionID)+".transcript.jsonl" {
				return out, errors.New("evener filename and header identity disagree")
			}
			headerSeen = true
			continue
		}
		var envelope struct {
			Kind string         `json:"kind"`
			Seq  int            `json:"seq"`
			Turn jsontext.Value `json:"turn"`
		}
		if err := jsonutil.Unmarshal(line, &envelope); err != nil {
			return out, fmt.Errorf("decode Evener line %d: %w", lineNo, err)
		}
		if envelope.Kind != "entry" {
			return out, fmt.Errorf("invalid Evener record kind %q", envelope.Kind)
		}
		var turn evenerTurn
		if err := jsonutil.Unmarshal(envelope.Turn, &turn); err != nil {
			return out, fmt.Errorf("decode Evener turn %d: %w", lineNo, err)
		}
		if turn.Kind == "" {
			return out, fmt.Errorf("evener line %d has no semantic turn kind", lineNo)
		}
		if err := jsonutil.Canonicalize(&envelope.Turn); err != nil {
			return out, err
		}
		out.entries = append(out.entries, evenerEntry{turn: turn, raw: envelope.Turn})
	}
	if !headerSeen {
		return out, errors.New("unsupported Evener transcript: missing complete v2 header")
	}
	return out, ctx.Err()
}

func readEvenerLine(reader *bufio.Reader) ([]byte, bool, error) {
	const limit = 128 << 20
	var line []byte
	oversized := false
	for {
		chunk, err := reader.ReadSlice('\n')
		if !oversized {
			if len(line)+len(chunk) > limit+1 {
				oversized = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		if err == nil {
			if oversized {
				return nil, false, errors.New("record exceeds 128 MiB")
			}
			return line, true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if oversized {
				return []byte{0}, false, nil
			}
			return line, false, nil
		}
		return nil, false, err
	}
}

func evenerMessage(entry evenerEntry, ordinal int) parser.ParsedMessage {
	turn := entry.turn
	msg := parser.ParsedMessage{Ordinal: ordinal, Role: parser.RoleSystem, IsSystem: true, Timestamp: turn.Timestamp, SourceType: "entry", SourceSubtype: turn.Kind, SourceUUID: string(turn.StableTurnID), PromptSource: turn.SteeringSource}
	switch turn.Kind {
	case "USER_INPUT":
		msg.Role = parser.RoleUser
	case "STEERING":
		if turn.SteeringSource == "user" {
			msg.Role = parser.RoleUser
		}
	case "ASSISTANT":
		msg.Role = parser.RoleAssistant
	case "TOOL", "TOOL_RESULTS":
		msg.Role = parser.RoleTool
	case "CHECKPOINT", "SUMMARY":
		msg.IsCompactBoundary = true
	}
	msg.IsSystem = msg.Role == parser.RoleSystem
	var content, thinking []string
	for _, part := range turn.Message.Content {
		switch part.Kind {
		case "text":
			content = append(content, part.Text)
		case "thinking", "redacted_thinking":
			msg.HasThinking = true
			text := "[thinking unavailable]"
			if part.Kind == "redacted_thinking" {
				text = "[redacted thinking]"
			} else if part.Thinking != nil {
				parts := append([]string{part.Thinking.Text}, part.Thinking.Summary...)
				if readable := strings.TrimSpace(strings.Join(parts, "\n")); readable != "" {
					text = readable
				}
			}
			thinking = append(thinking, text)
			content = append(content, "[Thinking]\n"+text+"\n[/Thinking]")
		case "image", "audio":
			content = append(content, "["+part.Kind+"]")
		case "document":
			label := "document"
			if part.Document != nil && part.Document.FileName != "" {
				label += " " + part.Document.FileName
			}
			content = append(content, "["+label+"]")
		case "web_search":
			text := "[web search]"
			if part.WebSearch != nil && part.WebSearch.Query != "" {
				text += " " + part.WebSearch.Query
			}
			content = append(content, text)
		case "tool_call":
			if part.ToolCall != nil {
				call := part.ToolCall
				args := call.Arguments
				if len(args) == 0 {
					args = call.ParsedArguments
				}
				msg.ToolCalls = append(msg.ToolCalls, parser.ParsedToolCall{ToolUseID: string(call.ID), ToolName: call.Name, Category: parser.NormalizeToolCategory(call.Name), InputJSON: jsonutil.SanitizeRawJSON(args)})
				content = append(content, "[Tool: "+call.Name+"]\n")
			}
		case "tool_result":
			if part.ToolResult != nil {
				text := evenerResultText(part)
				msg.ToolResults = append(msg.ToolResults, parser.ParsedToolResult{ToolUseID: string(part.ToolResult.ToolCallID), ContentLength: len(text), ContentRaw: stringutil.QuoteJSON(text)})
				// Result bodies must pass through the tool-category storage filter.
				msg.ContentLength += len(text)
			}
		default:
			content = append(content, "["+part.Kind+"] "+part.Text)
		}
	}
	for _, detail := range []jsontext.Value{turn.Error, turn.Hook, turn.AttentionResolution} {
		if len(detail) > 0 && !bytes.Equal(detail, []byte("null")) {
			content = append(content, string(detail))
		}
	}
	switch turn.Kind {
	case "USER_INPUT", "STEERING", "ASSISTANT", "TOOL", "TOOL_RESULTS", "SYSTEM", "CHECKPOINT", "SUMMARY", "MODEL_SWITCH", "TURN_FAILURE", "HOOK_COMPLETED", "ENVIRONMENT", "ATTENTION_RESOLUTION":
	default:
		content = append(content, "["+turn.Kind+"] "+string(entry.raw))
	}
	msg.Content = strings.TrimSpace(strings.Join(content, "\n"))
	if msg.Content == "" && !msg.HasThinking && len(msg.ToolCalls) == 0 && len(msg.ToolResults) == 0 {
		msg.Content = "[" + turn.Kind + "]"
		if msg.IsCompactBoundary {
			msg.SourceType = EvenerEmptyCompactionSourceType
		}
	} else if msg.IsCompactBoundary && msg.Content == "["+turn.Kind+"]" {
		msg.SourceType = EvenerLiteralCompactionSourceType
	}
	msg.ThinkingText = strings.TrimSpace(strings.Join(thinking, "\n"))
	msg.HasToolUse = len(msg.ToolCalls) > 0
	msg.ContentLength += len(msg.Content)
	return msg
}

// EvenerEmptyCompactionSourceType identifies a generated empty boundary label.
const EvenerEmptyCompactionSourceType = "evener_empty_compaction"

// EvenerLiteralCompactionSourceType identifies literal text matching a label.
const EvenerLiteralCompactionSourceType = "evener_literal_compaction"

func evenerResultText(part evenerContent) string {
	result := part.ToolResult
	text := string(result.Content)
	if len(result.Content) > 0 && result.Content[0] == '"' {
		_ = jsonutil.Unmarshal(result.Content, &text)
	}
	if len(result.ToolState) > 0 && !bytes.Equal(result.ToolState, []byte("null")) {
		text += "\n" + string(result.ToolState)
	}
	if result.IsError {
		text = "[tool error] " + text
	}
	if result.ImageData != "" {
		text += "\n[image]"
	}
	return text
}

func applyEvenerUsage(msg *parser.ParsedMessage, usage *evenerUsage) error {
	msg.TokenPresenceKnown = true
	if usage == nil {
		return nil
	}
	normalized := map[string]any{}
	put := func(key string, value *int) {
		if value != nil {
			normalized[key] = max(*value, 0)
		}
	}
	put("input_tokens", usage.Input)
	put("output_tokens", usage.Output)
	put("reasoning_tokens", usage.Reasoning)
	put("cache_read_input_tokens", usage.CacheRead)
	value := func(v *int) int {
		if v == nil {
			return 0
		}
		return max(*v, 0)
	}
	if usage.CacheWrite != nil || usage.CacheWrite1h != nil {
		normalized["cache_creation_input_tokens"] = value(usage.CacheWrite) + value(usage.CacheWrite1h)
		normalized["cache_creation"] = map[string]int{"ephemeral_5m_input_tokens": value(usage.CacheWrite), "ephemeral_1h_input_tokens": value(usage.CacheWrite1h)}
	}
	if len(normalized) == 0 {
		return nil
	}
	tokenUsage, err := jsonutil.Marshal(normalized)
	if err != nil {
		return fmt.Errorf("encode evener token usage: %w", err)
	}
	msg.TokenUsage = tokenUsage
	msg.ContextTokens = value(usage.Input) + value(usage.CacheRead) + value(usage.CacheWrite) + value(usage.CacheWrite1h)
	msg.OutputTokens = value(usage.Output)
	msg.HasContextTokens = usage.Input != nil || usage.CacheRead != nil || usage.CacheWrite != nil || usage.CacheWrite1h != nil
	msg.HasOutputTokens = usage.Output != nil
	return nil
}

// evenerParentTranscriptPath names the optional immediate parent dependency,
// including when it is absent, so arrival can invalidate the child fingerprint.
func evenerParentTranscriptPath(path string) (string, error) {
	meta, _, err := readEvenerMeta(path)
	if err != nil {
		return "", err
	}
	return evenerForkParentPath(path, meta), nil
}

func evenerForkParentPath(path string, meta evenerMeta) string {
	id := string(meta.ParentSessionID)
	if meta.DivergenceTurn <= 1 || id == string(meta.ID) || !EvenerSafeID(id) {
		return ""
	}
	return filepath.Join(filepath.Dir(path), id+".transcript.jsonl")
}

func readEvenerMeta(path string) (evenerMeta, bool, error) {
	var meta evenerMeta
	metaPath := strings.TrimSuffix(path, ".transcript.jsonl") + ".meta.json"
	info, err := os.Lstat(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return meta, false, nil
	}
	if err != nil {
		return meta, false, fmt.Errorf("read Evener metadata: %w", err)
	}
	if !info.Mode().IsRegular() {
		return meta, true, errors.New("evener metadata is not a regular file")
	}
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return meta, true, fmt.Errorf("read Evener metadata: %w", err)
	}
	if err := jsonutil.Unmarshal(data, &meta); err != nil {
		return meta, true, fmt.Errorf("decode Evener metadata: %w", err)
	}
	if meta.ID == "" || filepath.Base(path) != string(meta.ID)+".transcript.jsonl" {
		return meta, true, errors.New("evener metadata identity does not match transcript")
	}
	return meta, true, nil
}

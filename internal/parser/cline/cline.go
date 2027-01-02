// ABOUTME: Parses Cline CLI (cline) session files from the ~/.cline/data/sessions/
// ABOUTME: directory. Each session is a directory containing <sessionId>.json
// ABOUTME: (metadata and usage) and <sessionId>.messages.json (transcript).
package cline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

type clineSessionMetadata struct {
	Version       int                   `json:"version,omitempty"`
	SessionID     jsonutil.StrictString `json:"session_id"`
	Source        string                `json:"source,omitempty"`
	StartedAt     string                `json:"started_at,omitempty"`
	EndedAt       string                `json:"ended_at,omitempty"`
	ExitCode      *int                  `json:"exit_code,omitempty"`
	Status        string                `json:"status,omitempty"`
	Interactive   bool                  `json:"interactive,omitempty"`
	Provider      string                `json:"provider,omitempty"`
	Model         string                `json:"model,omitempty"`
	Cwd           string                `json:"cwd,omitempty"`
	WorkspaceRoot string                `json:"workspace_root,omitempty"`
	Prompt        string                `json:"prompt,omitempty"`
	Metadata      clineMetadataObj      `json:"metadata,omitempty"`
}

type clineMetadataObj struct {
	Title          string          `json:"title,omitempty"`
	TotalCost      *jsontext.Value `json:"totalCost,omitempty"`
	Usage          *clineUsageObj  `json:"usage,omitempty"`
	AggregateUsage *clineUsageObj  `json:"aggregateUsage,omitempty"`
	Git            *clineGitObj    `json:"git,omitempty"`
}

type clineGitObj struct {
	URL    string `json:"url,omitempty"`
	Branch string `json:"branch,omitempty"`
}

type clineUsageObj struct {
	InputTokens      int             `json:"inputTokens,omitempty"`
	OutputTokens     int             `json:"outputTokens,omitempty"`
	CacheReadTokens  int             `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int             `json:"cacheWriteTokens,omitempty"`
	TotalCost        *jsontext.Value `json:"totalCost,omitempty"`
}

type clineMessagesFile struct {
	Version   int                   `json:"version,omitempty"`
	UpdatedAt string                `json:"updated_at,omitempty"`
	Agent     string                `json:"agent,omitempty"`
	SessionID jsonutil.StrictString `json:"sessionId,omitempty"`
	TaskType  string                `json:"taskType,omitempty"`
	Origin    *clineOriginObj       `json:"origin,omitempty"`
	Messages  []clineRawMessage     `json:"messages"`
}

type clineOriginObj struct {
	Source         string                `json:"source,omitempty"`
	Mode           string                `json:"mode,omitempty"`
	SessionID      jsonutil.StrictString `json:"sessionId,omitempty"`
	ParentThreadID jsonutil.StrictString `json:"parentThreadId,omitempty"`
	Subagent       jsonutil.StrictString `json:"subagent,omitempty"`
	Version        string                `json:"version,omitempty"`
}

type clineRawMessage struct {
	ID        jsonutil.StrictString `json:"id"`
	Role      string                `json:"role"` // "user" or "assistant"
	Content   []clineRawBlock       `json:"content"`
	Timestamp int64                 `json:"ts"` // epoch ms
	ModelInfo *clineModelInfo       `json:"modelInfo,omitempty"`
	Metrics   *clineMetrics         `json:"metrics,omitempty"`
}

type clineModelInfo struct {
	ID       string `json:"id,omitempty"`
	Provider string `json:"provider,omitempty"`
	Family   string `json:"family,omitempty"`
}

type clineMetrics struct {
	InputTokens      int `json:"inputTokens,omitempty"`
	OutputTokens     int `json:"outputTokens,omitempty"`
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
}

type clineRawBlock struct {
	Path      string                `json:"path,omitempty"`
	Type      string                `json:"type"` // "text", "thinking", "tool_use", "tool_result"
	Text      string                `json:"text,omitempty"`
	Thinking  string                `json:"thinking,omitempty"`
	ID        jsonutil.StrictString `json:"id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Input     jsontext.Value        `json:"input,omitempty"`
	ToolUseID jsonutil.StrictString `json:"tool_use_id,omitempty"`
	Content   jsontext.Value        `json:"content,omitempty"`
	IsError   bool                  `json:"is_error,omitempty"`
}

// clineUserInputRe and clineModeNoticeRe strip Cline harness envelopes and internal
// mode-switch notifications. Both require explicit closing tags (</user_input>, </mode_notice>);
// truncated or unclosed blocks from a partial write are intentionally left intact to keep
// mid-stream truncation fail-visible until fully flushed.
var (
	clineUserInputRe  = regexp.MustCompile(`(?s)^\s*<user_input(?:\s+mode="[^"]*")?\s*>(.*?)</user_input>\s*$`)
	clineModeNoticeRe = regexp.MustCompile(`(?s)<mode_notice(?:\s+[^>]*)?>.*?</mode_notice>`)
)

// cleanClinePrompt strips any outer <user_input mode="...">...</user_input> tags
// and internal <mode_notice>...</mode_notice> blocks to make session names and prompts clean for display.
func cleanClinePrompt(p string) string {
	trimmed := strings.TrimSpace(p)
	if m := clineUserInputRe.FindStringSubmatch(trimmed); len(m) > 1 {
		trimmed = m[1]
	}
	trimmed = clineModeNoticeRe.ReplaceAllString(trimmed, "")
	return strings.TrimSpace(trimmed)
}

// parseClineTimestamp parses ISO 8601 / RFC 3339 timestamps from Cline metadata.
func parseClineTimestamp(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// parseClineSession parses a single Cline session from its metadata file
// (<sessionId>.json) and transcript file (<sessionId>.messages.json).
func parseClineSession(
	ctx context.Context,
	metaPath string,
	projectHint string,
	machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	results, err := parseClineSessionWithTeammates(ctx, metaPath, projectHint, machine)
	if err != nil {
		return nil, nil, err
	}
	if len(results) == 0 {
		return nil, nil, nil
	}
	return &results[0].Session, results[0].Messages, nil
}

// parseClineSessionWithTeammates parses a Cline session and any sibling
// teammate transcripts into ParseResults. The parent is results[0]; every
// teammate file follows as its own result.
func parseClineSessionWithTeammates(
	ctx context.Context,
	metaPath string,
	projectHint string,
	machine string,
) ([]parser.ParseResult, error) {
	if _, err := clineRegularFileInfo(metaPath, false); err != nil {
		return nil, err
	}
	metaData, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, fmt.Errorf("reading cline metadata: %w", err)
	}

	var meta clineSessionMetadata
	if err := jsonutil.Unmarshal(metaData, &meta); err != nil {
		return nil, fmt.Errorf("parsing cline metadata: %w", err)
	}

	cleanMetaPath := filepath.Clean(metaPath)
	sessionDir := filepath.Dir(cleanMetaPath)
	canonicalID := filepath.Base(sessionDir)
	if !ValidClineSessionID(canonicalID) {
		return nil, fmt.Errorf("invalid cline session directory name: %q", canonicalID)
	}
	baseName := strings.TrimSuffix(filepath.Base(cleanMetaPath), ".json")
	if baseName != canonicalID {
		return nil, fmt.Errorf("cline metadata filename %q does not match directory %q", filepath.Base(cleanMetaPath), canonicalID)
	}
	if meta.SessionID != "" && string(meta.SessionID) != canonicalID {
		return nil, fmt.Errorf("cline metadata session_id %q does not match canonical id %q", meta.SessionID, canonicalID)
	}

	sessionID := string(parser.AgentCline) + ":" + canonicalID
	model := meta.Model
	provider := meta.Provider

	cwd := meta.Cwd
	if cwd == "" {
		cwd = meta.WorkspaceRoot
	}

	project := projectHint
	if cwd != "" {
		if p := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, ""); p != "" {
			project = p
		}
	}

	var startedAt time.Time
	if t, ok := parseClineTimestamp(meta.StartedAt); ok {
		startedAt = t
	}

	messagesPath := filepath.Join(sessionDir, canonicalID+".messages.json")

	var parsedMessages []parser.ParsedMessage
	var peakCtx int
	var maxTS time.Time
	messagesInfo, err := clineRegularFileInfo(messagesPath, true)
	if err != nil {
		return nil, err
	}
	if messagesInfo != nil {
		parsedMessages, peakCtx, maxTS, err = parseClineMessages(ctx, messagesPath, model, provider)
		if err != nil {
			return nil, fmt.Errorf("parsing cline messages: %w", err)
		}
	}

	endedAt := maxTS
	if t, ok := parseClineTimestamp(meta.EndedAt); ok {
		if endedAt.IsZero() || t.After(endedAt) {
			endedAt = t
		}
	}
	for _, msg := range parsedMessages {
		if msg.Timestamp.After(endedAt) {
			endedAt = msg.Timestamp
		}
	}
	if startedAt.IsZero() {
		if len(parsedMessages) > 0 {
			startedAt = parsedMessages[0].Timestamp
		} else if info, err := os.Lstat(metaPath); err == nil && info.Mode().IsRegular() {
			startedAt = info.ModTime()
		}
	}
	if endedAt.IsZero() {
		endedAt = startedAt
	}

	userMsgCount := 0
	firstMsg := ""
	for _, msg := range parsedMessages {
		if msg.Role == parser.RoleUser && !msg.IsSystem && strings.TrimSpace(msg.Content) != "" {
			userMsgCount++
			if firstMsg == "" {
				firstMsg = parser.Truncate(strings.ReplaceAll(msg.Content, "\n", " "), 300)
			}
		}
	}

	cleanedPrompt := cleanClinePrompt(meta.Prompt)
	if firstMsg == "" {
		firstMsg = parser.Truncate(strings.ReplaceAll(cleanedPrompt, "\n", " "), 300)
	}

	sessionName := cleanClinePrompt(meta.Metadata.Title)
	if sessionName == "" {
		sessionName = cleanedPrompt
	}
	if sessionName == "" {
		sessionName = firstMsg
	}
	if len(sessionName) > 80 {
		sessionName = parser.Truncate(sessionName, 77)
	}
	if sessionName == "" {
		sessionName = projectHint
	}

	info, err := os.Lstat(metaPath)
	fileInfo := parser.FileInfo{Path: metaPath}
	if err == nil && info.Mode().IsRegular() {
		fileInfo.Size = info.Size()
		fileInfo.Mtime = info.ModTime().UnixNano()
	}

	if msgInfo, err := os.Lstat(messagesPath); err == nil && msgInfo.Mode().IsRegular() {
		fileInfo.Size += msgInfo.Size()
		if msgMtime := msgInfo.ModTime().UnixNano(); msgMtime > fileInfo.Mtime {
			fileInfo.Mtime = msgMtime
		}
	}

	sess := &parser.ParsedSession{
		ID:               sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentCline,
		Cwd:              cwd,
		FirstMessage:     firstMsg,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(parsedMessages),
		UserMessageCount: userMsgCount,
		SourceSessionID:  string(meta.SessionID),
		SourceVersion:    "cline-session-v1",
		File:             fileInfo,
	}

	if meta.Metadata.Git != nil && meta.Metadata.Git.Branch != "" {
		sess.GitBranch = meta.Metadata.Git.Branch
	}

	usage := meta.Metadata.Usage
	if usage == nil {
		usage = meta.Metadata.AggregateUsage
	}

	hasMessageUsage := false
	for _, m := range parsedMessages {
		if len(m.TokenUsage) > 0 {
			hasMessageUsage = true
			break
		}
	}

	if hasMessageUsage {
		parser.AccumulateMessageTokenUsage(sess, parsedMessages)
		if usage != nil && usage.OutputTokens > sess.TotalOutputTokens {
			sess.TotalOutputTokens = usage.OutputTokens
			sess.HasTotalOutputTokens = true
		}
	} else {
		if peakCtx > 0 {
			sess.PeakContextTokens = peakCtx
			sess.HasPeakContextTokens = true
		}
		if usage != nil && usage.OutputTokens > 0 {
			sess.TotalOutputTokens = usage.OutputTokens
			sess.HasTotalOutputTokens = true
		}
		sess.AggregateTokenPresenceKnown = sess.HasTotalOutputTokens || sess.HasPeakContextTokens
	}

	sess.TerminationStatus = classifyClineTermination(meta.Status, parsedMessages)

	var costVal *jsontext.Value
	if usage != nil && usage.TotalCost != nil {
		costVal = usage.TotalCost
	} else if meta.Metadata.TotalCost != nil {
		costVal = meta.Metadata.TotalCost
	}

	var parsedCost *money.Money
	if costVal != nil {
		cost, err := money.ParseDollars(string(*costVal))
		if err != nil {
			return nil, fmt.Errorf("parsing Cline total cost: %w", err)
		}
		if cost.Microdollars < 0 {
			return nil, fmt.Errorf("parsing Cline total cost: %w", money.ErrNegative)
		}
		parsedCost = &cost
	}

	// Emit aggregate usage event for pricing:
	// - When per-message token metrics exist, emit only if an authoritative total cost is reported,
	//   omitting token counts so message tokens are not double-counted.
	// - When no per-message token metrics exist, emit whenever aggregate token usage or total cost exists.
	if (!hasMessageUsage && usage != nil) || parsedCost != nil {
		event := parser.ParsedUsageEvent{
			SessionID:  sessionID,
			Source:     "session",
			Model:      model,
			ProviderID: provider,
			OccurredAt: func() string {
				if !endedAt.IsZero() {
					return endedAt.Format(time.RFC3339Nano)
				}
				return startedAt.Format(time.RFC3339Nano)
			}(),
			DedupKey: "session:" + sessionID,
			Cost:     parsedCost,
		}
		if hasMessageUsage {
			event.CostSource = parser.CopilotReportedCostSource
		}
		if !hasMessageUsage && usage != nil {
			if usage.InputTokens > 0 {
				event.InputTokens = parser.UncachedInput(usage.InputTokens, usage.CacheReadTokens, usage.CacheWriteTokens)
			}
			if usage.OutputTokens > 0 {
				event.OutputTokens = usage.OutputTokens
			}
			if usage.CacheReadTokens > 0 {
				event.CacheReadInputTokens = usage.CacheReadTokens
			}
			if usage.CacheWriteTokens > 0 {
				event.CacheCreationInputTokens = usage.CacheWriteTokens
			}
		}
		sess.UsageEvents = []parser.ParsedUsageEvent{event}
	}

	teammates, agentMap, err := parseClineTeammates(ctx, sessionDir, canonicalID, sess, model, provider)
	if err != nil {
		return nil, fmt.Errorf("parsing cline teammates: %w", err)
	}
	annotateClineSubagentCalls(parsedMessages, agentMap)

	parentResult := parser.ParseResult{
		Session:     *sess,
		Messages:    parsedMessages,
		UsageEvents: sess.UsageEvents,
	}

	results := make([]parser.ParseResult, 0, 1+len(teammates))
	results = append(results, parentResult)
	results = append(results, teammates...)
	return results, nil
}

// parseClineMessages reads and parses <sessionId>.messages.json into ParsedMessages.
func parseClineMessages(
	ctx context.Context,
	path string,
	defaultModel string,
	defaultProvider string,
) ([]parser.ParsedMessage, int, time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, time.Time{}, err
	}

	var rawFile clineMessagesFile
	if err := jsonutil.Unmarshal(data, &rawFile); err != nil {
		// Fallback: try unmarshaling as raw slice of messages
		var slice []clineRawMessage
		if err2 := jsonutil.Unmarshal(data, &slice); err2 != nil {
			return nil, 0, time.Time{}, fmt.Errorf("parsing cline messages: %w", err)
		}
		rawFile.Messages = slice
	}

	return parseClineRawMessages(ctx, rawFile.Messages, defaultModel, defaultProvider)
}

type clineToolCallLocation struct {
	messageIndex int
	toolIndex    int
}

// parseClineRawMessages parses raw Cline messages into ParsedMessages,
// computing peak context tokens and maximum timestamp.
func parseClineRawMessages(
	ctx context.Context,
	rawMessages []clineRawMessage,
	defaultModel string,
	defaultProvider string,
) ([]parser.ParsedMessage, int, time.Time, error) {
	parsedMessages := make([]parser.ParsedMessage, 0, len(rawMessages))
	ordinal := 0
	peakCtx := 0
	var maxTS time.Time

	// Keep indexes rather than pointers into parsedMessages. Appending a later
	// message may grow the slice and invalidate pointers into its backing array.
	pendingToolCalls := make(map[string]clineToolCallLocation)

	for _, rawMsg := range rawMessages {
		ts := time.UnixMilli(rawMsg.Timestamp)
		if ts.After(maxTS) {
			maxTS = ts
		}

		model := defaultModel
		provider := defaultProvider
		if rawMsg.ModelInfo != nil {
			if rawMsg.ModelInfo.ID != "" {
				model = rawMsg.ModelInfo.ID
			}
			if rawMsg.ModelInfo.Provider != "" {
				provider = rawMsg.ModelInfo.Provider
			}
		}

		var textParts, attachments []string
		var thinkingParts []string
		var toolCalls []parser.ParsedToolCall
		var toolResults []parser.ParsedToolResult

		for _, block := range rawMsg.Content {
			switch block.Type {
			case "image":
				attachments = append(attachments, parser.ImageMarker)
			case "file":
				attachments = append(attachments, "[Attachment: "+parser.PiPersistedPathBase(block.Path)+"]")
			case "text":
				t := strings.TrimSpace(block.Text)
				if t != "" {
					textParts = append(textParts, t)
				}
			case "thinking":
				th := strings.TrimSpace(block.Thinking)
				if th != "" {
					thinkingParts = append(thinkingParts, th)
				}
			case "tool_use":
				if block.Name == "team_run_task" && len(block.Input) > 0 {
					var teamInput struct {
						AgentID jsonutil.StrictString `json:"agentId"`
					}
					if err := jsonutil.Unmarshal(block.Input, &teamInput); errors.Is(err, jsonutil.ErrInvalidStrictString) {
						return nil, 0, time.Time{}, fmt.Errorf("cline team_run_task agentId: %w", err)
					}
				}
				tc := parser.ParsedToolCall{
					ToolUseID: string(block.ID),
					ToolName:  block.Name,
					Category:  parser.NormalizeToolCategory(block.Name),
					InputJSON: jsonutil.SanitizeRawJSON(block.Input),
				}
				if block.Name == "skills" || block.Name == "skill" || block.Name == "Skill" {
					var inputMap map[string]any
					if jsonutil.Unmarshal(block.Input, &inputMap) == nil {
						if sk, ok := inputMap["skill"].(string); ok && sk != "" {
							tc.SkillName = sk
						} else if name, ok := inputMap["name"].(string); ok && name != "" {
							tc.SkillName = name
						}
					}
				} else {
					tc.SkillName = parser.InferToolSkillName(ctx, block.Name, tc.InputJSON)
				}
				toolCalls = append(toolCalls, tc)
			case "tool_result":
				textContent, hasErr := parseClineToolResultContent(block.Content)
				isErr := block.IsError || hasErr
				toolUseID := string(block.ToolUseID)

				tr := parser.ParsedToolResult{
					ToolUseID:     toolUseID,
					ContentLength: len(textContent),
					ContentRaw:    jsonutil.SanitizeRawJSON(block.Content),
				}
				toolResults = append(toolResults, tr)

				// Pair with preceding tool call
				if target, ok := pendingToolCalls[toolUseID]; ok &&
					target.messageIndex >= 0 &&
					target.messageIndex < len(parsedMessages) &&
					target.toolIndex >= 0 &&
					target.toolIndex < len(parsedMessages[target.messageIndex].ToolCalls) {
					toolCall := &parsedMessages[target.messageIndex].ToolCalls[target.toolIndex]
					if toolCall.ToolUseID == toolUseID {
						status := "completed"
						if isErr {
							status = "errored"
						}
						toolCall.ResultEvents = append(toolCall.ResultEvents, parser.ParsedToolResultEvent{
							Status:    status,
							Content:   textContent,
							Timestamp: ts,
						})
					}
				}
			}
		}

		textContent := strings.TrimSpace(strings.Join(textParts, "\n\n"))
		thinking := strings.TrimSpace(strings.Join(thinkingParts, "\n\n"))

		if rawMsg.Role == "user" && textContent != "" {
			textContent = cleanClinePrompt(textContent)
		}

		if rawMsg.Role == "user" && len(attachments) > 0 && (textContent != "" || len(toolResults) == 0) {
			if textContent != "" {
				textContent += "\n"
			}
			textContent += strings.Join(attachments, "\n")
		}
		// Skip empty messages with no content, thinking, or tool calls/results.
		// An empty assistant message with metrics stays as a hidden usage row.
		empty := textContent == "" && thinking == "" && len(toolCalls) == 0 && len(toolResults) == 0
		if empty && (rawMsg.Role != "assistant" || rawMsg.Metrics == nil) {
			continue
		}

		role := parser.RoleUser
		if rawMsg.Role == "assistant" {
			role = parser.RoleAssistant
		}

		msgProvider := ""
		if role == parser.RoleAssistant {
			msgProvider = provider
		}

		// If an assistant message contains thinking along with tool calls,
		// emit thinking as its own message first so tool grouping does not
		// hide it in the UI (matching RooCode and Codebuff).
		if role == parser.RoleAssistant && thinking != "" && len(toolCalls) > 0 {
			thinkingUUID := string(rawMsg.ID)
			if thinkingUUID != "" {
				thinkingUUID += ":thinking"
			}
			parsedMessages = append(parsedMessages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleAssistant,
				Content:       "[Thinking]\n" + thinking + "\n[/Thinking]",
				ThinkingText:  thinking,
				Timestamp:     ts,
				HasThinking:   true,
				ContentLength: len(thinking),
				Model:         model,
				ProviderID:    msgProvider,
				SourceUUID:    thinkingUUID,
			})
			ordinal++
			thinking = ""
		}

		content := textContent
		if thinking != "" {
			if content != "" {
				content = "[Thinking]\n" + thinking + "\n[/Thinking]\n\n" + content
			} else {
				content = "[Thinking]\n" + thinking + "\n[/Thinking]"
			}
		}

		msg := parser.ParsedMessage{
			Ordinal:       ordinal,
			Role:          role,
			Content:       content,
			ThinkingText:  thinking,
			Timestamp:     ts,
			HasThinking:   thinking != "",
			HasToolUse:    len(toolCalls) > 0,
			ContentLength: len(content),
			ToolCalls:     toolCalls,
			ToolResults:   toolResults,
			Model:         model,
			ProviderID:    msgProvider,
			SourceUUID:    string(rawMsg.ID),
		}

		if role == parser.RoleUser && len(toolResults) > 0 && content == "" {
			msg.IsSystem = true
			msg.SourceSubtype = parser.SourceSubtypeToolResult
		}

		if role == parser.RoleAssistant && rawMsg.Metrics != nil {
			hasTokens := rawMsg.Metrics.InputTokens > 0 ||
				rawMsg.Metrics.OutputTokens > 0 ||
				rawMsg.Metrics.CacheReadTokens > 0 ||
				rawMsg.Metrics.CacheWriteTokens > 0

			ctx := rawMsg.Metrics.InputTokens
			if ctx > 0 {
				msg.ContextTokens = ctx
				msg.HasContextTokens = true
				if ctx > peakCtx {
					peakCtx = ctx
				}
			}
			if rawMsg.Metrics.OutputTokens > 0 {
				msg.OutputTokens = rawMsg.Metrics.OutputTokens
				msg.HasOutputTokens = true
			}

			if hasTokens {
				normalized := map[string]int{
					"input_tokens":                parser.UncachedInput(ctx, rawMsg.Metrics.CacheReadTokens, rawMsg.Metrics.CacheWriteTokens),
					"output_tokens":               rawMsg.Metrics.OutputTokens,
					"cache_read_input_tokens":     rawMsg.Metrics.CacheReadTokens,
					"cache_creation_input_tokens": rawMsg.Metrics.CacheWriteTokens,
				}
				if j, err := jsonutil.Marshal(normalized, json.Deterministic(true)); err == nil {
					msg.TokenUsage = j
				}
			}
		}
		if empty {
			var ok bool
			if msg, ok = parser.UsageOnlyMessage(msg); !ok {
				continue
			}
		}

		parsedMessages = append(parsedMessages, msg)

		// Register tool calls in pending map for later pairing
		if len(toolCalls) > 0 {
			messageIndex := len(parsedMessages) - 1
			for ci := range parsedMessages[messageIndex].ToolCalls {
				tc := parsedMessages[messageIndex].ToolCalls[ci]
				if tc.ToolUseID != "" {
					pendingToolCalls[tc.ToolUseID] = clineToolCallLocation{
						messageIndex: messageIndex,
						toolIndex:    ci,
					}
				}
			}
		}

		ordinal++
	}

	for i := range parsedMessages {
		parsedMessages[i].ToolCalls = parser.ExpandPatchCalls(parsedMessages[i].ToolCalls, "input")
	}
	return parsedMessages, peakCtx, maxTS, nil
}

// isValidClineTeammateSubagentName reports whether name is a safe, valid subagent
// identifier. It must satisfy ValidClineSessionID and must not contain double
// underscores ("__") which would collide with session ID delimiters.
func isValidClineTeammateSubagentName(name string) bool {
	if name == "" {
		return false
	}
	if !ValidClineSessionID(name) {
		return false
	}
	if strings.Contains(name, "__") {
		return false
	}
	return true
}

// clineTeammateSessionID returns the provider-local session ID for one
// teammate transcript. Cline writes its own ID into the file payload as
// "<parent>__teamtask__<agent>__<nonce>". That value is used when it is
// present, belongs to this parent, and is a safe single path component.
// Otherwise the ID is derived from the filename:
// "<parent>__teamtask__<filename without .messages.json>".
func clineTeammateSessionID(
	parentSessionID, filename string, rawFile clineMessagesFile,
) string {
	fallback := parentSessionID + "__teamtask__" +
		strings.TrimSuffix(filename, ".messages.json")
	candidate := string(rawFile.SessionID)
	if candidate == "" && rawFile.Origin != nil {
		candidate = string(rawFile.Origin.SessionID)
	}
	rest, ok := strings.CutPrefix(candidate, parentSessionID+"__teamtask__")
	if !ok || rest == "" {
		return fallback
	}
	if strings.HasPrefix(rest, ".") ||
		strings.ContainsAny(candidate, "\\/:\x00") ||
		!parser.IsSafeSinglePathComponent(candidate) {
		return fallback
	}
	return candidate
}

// parseClineTeammates parses every teammate transcript under sessionDir into
// its own ParseResult. One file is one session; nothing is merged. Cline
// starts a new file for every team_run_task run, including continued runs
// that repeat earlier messages, and its own session store keeps each file as a
// separate session, so agentsview does the same.
//
// The returned map links a subagent name to its session ID only when that
// subagent has exactly one transcript. A team_run_task call carries only the
// agent ID, so with several runs it cannot be matched to one of them.
func parseClineTeammates(
	ctx context.Context,
	sessionDir string,
	parentSessionID string,
	parentSess *parser.ParsedSession,
	parentModel string,
	parentProvider string,
) ([]parser.ParseResult, map[string]string, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("reading cline session directory %s: %w", sessionDir, err)
	}
	var teammates []parser.ParseResult
	filesBySubagent := make(map[string]int)
	sessionBySubagent := make(map[string]string)
	parentFullID := string(parser.AgentCline) + ":" + parentSessionID
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		filename := entry.Name()
		if !IsClineTeammateMessagesFile(parentSessionID, filename) {
			continue
		}
		teammatePath := filepath.Join(sessionDir, filename)
		info, err := os.Lstat(teammatePath)
		if err != nil {
			return nil, nil, fmt.Errorf("stat cline teammate %s: %w", teammatePath, err)
		}
		if !info.Mode().IsRegular() {
			// Symlinks and special files are not teammate transcripts.
			continue
		}
		data, err := os.ReadFile(teammatePath)
		if err != nil {
			return nil, nil, fmt.Errorf("reading cline teammate %s: %w", teammatePath, err)
		}
		var rawFile clineMessagesFile
		if err := jsonutil.Unmarshal(data, &rawFile); err != nil {
			return nil, nil, fmt.Errorf("parsing cline teammate %s: %w", teammatePath, err)
		}
		var subagent string
		if rawFile.Origin != nil && rawFile.Origin.Subagent != "" {
			if !isValidClineTeammateSubagentName(string(rawFile.Origin.Subagent)) {
				continue
			}
			subagent = string(rawFile.Origin.Subagent)
		} else {
			parts := strings.Split(strings.TrimSuffix(filename, ".messages.json"), "__")
			if len(parts) == 0 || !isValidClineTeammateSubagentName(parts[0]) {
				continue
			}
			subagent = parts[0]
		}
		rawSessionID := clineTeammateSessionID(parentSessionID, filename, rawFile)
		fullSessionID := string(parser.AgentCline) + ":" + rawSessionID
		filesBySubagent[subagent]++
		sessionBySubagent[subagent] = fullSessionID

		parsedMessages, peakCtx, maxTS, err := parseClineRawMessages(
			ctx, rawFile.Messages, parentModel, parentProvider,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("parsing cline teammate %s: %w", teammatePath, err)
		}
		var startedAt time.Time
		if len(parsedMessages) > 0 && !parsedMessages[0].Timestamp.IsZero() {
			startedAt = parsedMessages[0].Timestamp
		} else {
			startedAt = info.ModTime()
		}
		endedAt := maxTS
		if rawFile.UpdatedAt != "" {
			if t, ok := parseClineTimestamp(rawFile.UpdatedAt); ok && t.After(endedAt) {
				endedAt = t
			}
		}
		for _, msg := range parsedMessages {
			if msg.Timestamp.After(endedAt) {
				endedAt = msg.Timestamp
			}
		}
		if endedAt.IsZero() {
			endedAt = startedAt
		}
		firstMsg := ""
		userCount := 0
		for _, msg := range parsedMessages {
			if msg.Role == parser.RoleUser && !msg.IsSystem && strings.TrimSpace(msg.Content) != "" {
				userCount++
				if firstMsg == "" {
					firstMsg = parser.Truncate(strings.ReplaceAll(msg.Content, "\n", " "), 300)
				}
			}
		}
		parentLink := parentFullID
		if rawFile.Origin != nil && rawFile.Origin.ParentThreadID != "" {
			parentLink = string(parser.AgentCline) + ":" + string(rawFile.Origin.ParentThreadID)
		}
		sourceSessionID := string(rawFile.SessionID)
		if sourceSessionID == "" && rawFile.Origin != nil {
			sourceSessionID = string(rawFile.Origin.SessionID)
		}
		if sourceSessionID == "" {
			sourceSessionID = rawSessionID
		}
		subSess := &parser.ParsedSession{
			ID:               fullSessionID,
			Project:          parentSess.Project,
			Machine:          parentSess.Machine,
			Agent:            parser.AgentCline,
			Cwd:              parentSess.Cwd,
			GitBranch:        parentSess.GitBranch,
			ParentSessionID:  parentLink,
			RelationshipType: parser.RelSubagent,
			FirstMessage:     firstMsg,
			SessionName:      "Teammate: " + subagent,
			StartedAt:        startedAt,
			EndedAt:          endedAt,
			MessageCount:     len(parsedMessages),
			UserMessageCount: userCount,
			SourceSessionID:  sourceSessionID,
			SourceVersion:    "cline-session-v1",
			File: parser.FileInfo{
				Path:  teammatePath,
				Size:  info.Size(),
				Mtime: info.ModTime().UnixNano(),
			},
			TerminationStatus: classifyClineTermination("", parsedMessages),
		}
		hasMessageUsage := false
		for _, m := range parsedMessages {
			if len(m.TokenUsage) > 0 {
				hasMessageUsage = true
				break
			}
		}
		if hasMessageUsage {
			parser.AccumulateMessageTokenUsage(subSess, parsedMessages)
		} else if peakCtx > 0 {
			subSess.PeakContextTokens = peakCtx
			subSess.HasPeakContextTokens = true
			subSess.AggregateTokenPresenceKnown = true
		}
		teammates = append(teammates, parser.ParseResult{
			Session:     *subSess,
			Messages:    parsedMessages,
			UsageEvents: subSess.UsageEvents,
		})
	}
	agentMap := make(map[string]string)
	for subagent, count := range filesBySubagent {
		if count == 1 {
			agentMap[subagent] = sessionBySubagent[subagent]
		}
	}
	return teammates, agentMap, nil
}

// extractClineAgentID extracts the agentId from a Cline tool call input JSON.
func extractClineAgentID(inputJSON string) string {
	if inputJSON == "" {
		return ""
	}
	var input struct {
		AgentID jsonutil.StrictString `json:"agentId"`
	}
	if err := jsonutil.Unmarshal([]byte(inputJSON), &input); err == nil && input.AgentID != "" {
		return string(input.AgentID)
	}
	return ""
}

// annotateClineSubagentCalls annotates tool calls representing teammate
// invocations with the child subagent's session ID. Only task execution
// tool calls (team_run_task) are linked to the subagent session; teammate
// spawn/definition calls (team_spawn_teammate) register the teammate record
// but do not represent an execution run.
func annotateClineSubagentCalls(msgs []parser.ParsedMessage, agentMap map[string]string) {
	if len(agentMap) == 0 {
		return
	}
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			tc := &msgs[i].ToolCalls[j]
			if tc.ToolName == "team_run_task" {
				agentID := extractClineAgentID(tc.InputJSON)
				if agentID != "" {
					if sid, ok := agentMap[agentID]; ok {
						tc.SubagentSessionID = sid
						for k := range tc.ResultEvents {
							tc.ResultEvents[k].SubagentSessionID = sid
							tc.ResultEvents[k].AgentID = agentID
						}
					}
				}
			}
		}
	}
}

// parseClineToolResultContent extracts text, image markers, and error indications from
// a Cline tool_result content field (which can be a JSON string, an array of content/result
// blocks, or a single object).
func parseClineToolResultContent(raw jsontext.Value) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var str string
	if err := jsonutil.Unmarshal(raw, &str); err == nil {
		return strings.TrimSpace(str), false
	}

	var items []map[string]any
	if err := jsonutil.Unmarshal(raw, &items); err == nil {
		var parts []string
		hasError := false
		for _, item := range items {
			if item["type"] == "image" {
				parts = append(parts, "[image]")
			}
			if s, ok := item["success"].(bool); ok && !s {
				hasError = true
			}
			if isErr, ok := item["is_error"].(bool); ok && isErr {
				hasError = true
			}
			if t, ok := item["type"].(string); ok && t == "error" {
				hasError = true
			}
			if errVal, ok := item["error"].(string); ok && errVal != "" {
				hasError = true
				parts = append(parts, errVal)
			}
			if res, ok := item["result"].(string); ok && res != "" {
				parts = append(parts, res)
			}
			if txt, ok := item["text"].(string); ok && txt != "" {
				parts = append(parts, txt)
			}
			if cnt, ok := item["content"].(string); ok && cnt != "" {
				parts = append(parts, cnt)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n")), hasError
	}

	var item map[string]any
	if err := jsonutil.Unmarshal(raw, &item); err == nil {
		var parts []string
		hasError := false
		if item["type"] == "image" {
			parts = append(parts, "[image]")
		}
		if s, ok := item["success"].(bool); ok && !s {
			hasError = true
		}
		if isErr, ok := item["is_error"].(bool); ok && isErr {
			hasError = true
		}
		if t, ok := item["type"].(string); ok && t == "error" {
			hasError = true
		}
		if errVal, ok := item["error"].(string); ok && errVal != "" {
			hasError = true
			parts = append(parts, errVal)
		}
		if res, ok := item["result"].(string); ok && res != "" {
			parts = append(parts, res)
		}
		if txt, ok := item["text"].(string); ok && txt != "" {
			parts = append(parts, txt)
		}
		if cnt, ok := item["content"].(string); ok && cnt != "" {
			parts = append(parts, cnt)
		}
		return strings.TrimSpace(strings.Join(parts, "\n")), hasError
	}

	return strings.TrimSpace(string(raw)), false
}

var clineTerminalTools = map[string]bool{
	"attempt_completion": true,
}

// clineLastAssistantEndsWithTerminalTool reports whether the final
// non-system assistant message ends on a terminal tool call (attempt_completion).
// Such sessions are clean completions: the trailing tool call is the agent's
// explicit completion signal, not an interrupted call awaiting a result.
func clineLastAssistantEndsWithTerminalTool(messages []parser.ParsedMessage) bool {
	for _, v := range slices.Backward(messages) {
		m := v
		if m.IsSystem {
			continue
		}
		if m.Role != parser.RoleAssistant {
			return false
		}
		if len(m.ToolCalls) == 0 {
			return false
		}
		return clineTerminalTools[m.ToolCalls[len(m.ToolCalls)-1].ToolName]
	}
	return false
}

// hasClineOrphanedToolCall reports whether the last assistant message has
// any tool_use blocks that lack a matching tool_result or completion event,
// special-casing terminal tools (such as attempt_completion) as resolved.
func hasClineOrphanedToolCall(messages []parser.ParsedMessage) bool {
	if len(messages) == 0 {
		return false
	}
	lastAssistantIdx := -1
	for i, v := range slices.Backward(messages) {
		if v.IsSystem {
			continue
		}
		if v.Role == parser.RoleAssistant {
			lastAssistantIdx = i
			break
		}
	}
	if lastAssistantIdx == -1 {
		return false
	}
	last := messages[lastAssistantIdx]
	if len(last.ToolCalls) == 0 {
		return false
	}

	resolved := make(map[string]bool)
	for _, m := range messages[lastAssistantIdx+1:] {
		for _, tr := range m.ToolResults {
			if tr.ToolUseID != "" {
				resolved[tr.ToolUseID] = true
			}
		}
	}
	for i := range last.ToolCalls {
		tc := &last.ToolCalls[i]
		if tc.ToolUseID == "" {
			continue
		}
		// Special-case Cline terminal tools (e.g. attempt_completion)
		// as resolved since they signal normal completion without
		// requiring a follow-up user tool_result.
		if clineTerminalTools[tc.ToolName] {
			resolved[tc.ToolUseID] = true
			continue
		}
		for _, ev := range tc.ResultEvents {
			if ev.Status != "running" {
				resolved[tc.ToolUseID] = true
				break
			}
		}
	}

	for _, tc := range last.ToolCalls {
		if tc.ToolUseID != "" && !resolved[tc.ToolUseID] {
			return true
		}
	}
	return false
}

// classifyClineTermination classifies session termination from the metadata status
// and transcript messages.
func classifyClineTermination(
	status string,
	messages []parser.ParsedMessage,
) parser.TerminationStatus {
	if len(messages) == 0 {
		return ""
	}
	if hasClineOrphanedToolCall(messages) {
		return parser.TerminationToolCallPending
	}
	if clineLastAssistantEndsWithTerminalTool(messages) {
		if status == "failed" || status == "error" {
			return parser.TerminationTruncated
		}
		return parser.TerminationClean
	}
	if clineLastMessageIsThinkingOnly(messages) {
		return parser.TerminationToolCallPending
	}
	switch status {
	case "failed", "error":
		return parser.TerminationTruncated
	case "completed":
		return parser.TerminationClean
	}
	return ""
}

// clineLastMessageIsThinkingOnly checks if the last assistant message contains
// only thinking text without any content or tool calls.
func clineLastMessageIsThinkingOnly(messages []parser.ParsedMessage) bool {
	for _, v := range slices.Backward(messages) {
		m := v
		if m.IsSystem {
			continue
		}
		if m.Role != parser.RoleAssistant {
			return false
		}
		if !m.HasThinking {
			return false
		}
		if len(m.ToolCalls) > 0 {
			return false
		}
		return strings.TrimSpace(m.Content) == "" || parser.IsThinkingOnlyContent(m.Content)
	}
	return false
}

// clineFingerprintSource computes a composite fingerprint from <sessionId>.json,
// <sessionId>.messages.json, and any teammate *.messages.json files for freshness detection.
func clineFingerprintSource(ctx context.Context, path string) (parser.SourceFingerprint, error) {
	info, err := clineRegularFileInfo(path, false)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if info == nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: source is missing", path)
	}
	sessionDir := filepath.Dir(filepath.Clean(path))
	dirInfo, err := os.Lstat(sessionDir)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat cline session directory %s: %w", sessionDir, err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return parser.SourceFingerprint{}, fmt.Errorf("stat cline session directory %s: source is not a real directory", sessionDir)
	}

	fp := parser.SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}

	h := sha256.New()
	if err := sourceset.AddSiblingMetadataFingerprintPart(ctx, h, "metadata", path, info); err != nil {
		return parser.SourceFingerprint{}, err
	}

	sessionID := filepath.Base(sessionDir)
	msgPath := filepath.Join(sessionDir, sessionID+".messages.json")
	msgInfo, err := clineRegularFileInfo(msgPath, true)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if msgInfo != nil {
		fp.Size += msgInfo.Size()
		if ts := msgInfo.ModTime().UnixNano(); ts > fp.MTimeNS {
			fp.MTimeNS = ts
		}
		if err := sourceset.AddSiblingMetadataFingerprintPart(ctx, h, "messages", msgPath, msgInfo); err != nil {
			return parser.SourceFingerprint{}, err
		}
	}

	entries, err := os.ReadDir(sessionDir)
	if err != nil && !os.IsNotExist(err) {
		return parser.SourceFingerprint{}, fmt.Errorf("read cline session dir %s: %w", sessionDir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !IsClineTeammateMessagesFile(sessionID, name) {
			continue
		}
		teammatePath := filepath.Join(sessionDir, name)
		teammateInfo, err := sourceset.SiblingMetadataFileInfoStrict(teammatePath)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		if teammateInfo != nil {
			fp.Size += teammateInfo.Size()
			if ts := teammateInfo.ModTime().UnixNano(); ts > fp.MTimeNS {
				fp.MTimeNS = ts
			}
			if err := sourceset.AddSiblingMetadataFingerprintPart(ctx, h, "teammate:"+name, teammatePath, teammateInfo); err != nil {
				return parser.SourceFingerprint{}, err
			}
		}
	}

	fp.Hash = hex.EncodeToString(h.Sum(nil))
	return fp, nil
}

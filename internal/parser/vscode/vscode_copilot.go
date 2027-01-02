package vscode

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark/v2/text"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

// VSCodeCopilotSession is the top-level JSON structure of a
// VSCode Copilot chat session file (chatSessions/<uuid>.json).
type VSCodeCopilotSession struct {
	Version         int                    `json:"version"`
	SessionID       jsonutil.StrictString  `json:"sessionId"`
	CreationDate    jsonMillis             `json:"creationDate"`
	LastMessageDate jsonMillis             `json:"lastMessageDate"`
	CustomTitle     string                 `json:"customTitle"`
	Requests        []VSCodeCopilotRequest `json:"requests"`
}

// jsonMillis is a unix-millisecond timestamp that
// unmarshals from a JSON number.
type jsonMillis int64

func (m jsonMillis) Time() time.Time {
	if m == 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(m))
}

// VSCodeRequestID decodes a requestId field while deferring strict UTF-8 /
// surrogate validation until ParseVSCodeCopilotData checks whether the target
// agent persists RequestID into message SourceUUIDs (VS Code Copilot and
// Positron do; Windsurf ignores RequestID).
type VSCodeRequestID struct {
	Value string
	err   error
}

// UnmarshalJSONFrom decodes a JSON string into Value and records any strict
// UTF-8 or lone-surrogate error for agents that persist RequestID.
func (id *VSCodeRequestID) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	var strict jsonutil.StrictString
	if err := jsonutil.Unmarshal(raw, &strict); err != nil {
		if !errors.Is(err, jsonutil.ErrInvalidStrictString) {
			return err
		}
		id.err = err
		return jsonutil.Unmarshal(raw, &id.Value)
	}
	id.Value = string(strict)
	id.err = nil
	return nil
}

// MarshalJSONTo writes Value as a JSON string.
func (id VSCodeRequestID) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.String(id.Value))
}

// Validate returns any strict identifier error recorded during unmarshaling.
func (id VSCodeRequestID) Validate() error {
	return id.err
}

// VSCodeCopilotRequest is one turn (user prompt + response).
type VSCodeCopilotRequest struct {
	IsSystemInitiated bool                 `json:"isSystemInitiated"`
	RequestID         VSCodeRequestID      `json:"requestId"`
	Message           VSCodeCopilotMessage `json:"message"`
	Response          []jsontext.Value     `json:"response"`
	Agent             *vscodeCopilotAgent  `json:"agent,omitempty"`
	ModelID           string               `json:"modelId"`
	Timestamp         jsonMillis           `json:"timestamp"`
	Result            *vscodeCopilotResult `json:"result,omitempty"`
	FollowUps         []jsontext.Value     `json:"followups,omitempty"`
}

// VSCodeCopilotMessage is the user prompt.
type VSCodeCopilotMessage struct {
	Text  string         `json:"text"`
	Parts jsontext.Value `json:"parts,omitempty"`
}

// vscodeCopilotAgent identifies the agent that handled the request.
type vscodeCopilotAgent struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	FullName    string         `json:"fullName"`
	ExtensionID jsontext.Value `json:"extensionId,omitempty"`
}

// vscodeCopilotResult holds timing and metadata.
type vscodeCopilotResult struct {
	Timings  *vscodeCopilotTimings `json:"timings,omitempty"`
	Metadata jsontext.Value        `json:"metadata,omitempty"`
}

// vscodeCopilotMetadata holds the per-request token accounting
// found in result.metadata. VSCode Copilot records the full
// prompt size (promptTokens, cumulative context for that turn)
// and the generated output (outputTokens), plus the resolved
// model id already in pricing-catalog form (e.g. "claude-opus-4-8").
type vscodeCopilotMetadata struct {
	PromptTokens  int    `json:"promptTokens"`
	OutputTokens  int    `json:"outputTokens"`
	ResolvedModel string `json:"resolvedModel"`
}

type vscodeCopilotTimings struct {
	FirstProgress int64 `json:"firstProgress"`
	TotalElapsed  int64 `json:"totalElapsed"`
}

// vscodeCopilotResponseItem is a single element of the
// response array, with flexible typing.
type vscodeCopilotResponseItem struct {
	Name              jsontext.Value        `json:"name,omitempty"`
	Kind              string                `json:"kind,omitempty"`
	Value             jsontext.Value        `json:"value,omitempty"`
	ToolID            string                `json:"toolId,omitempty"`
	ToolCallID        jsonutil.StrictString `json:"toolCallId,omitempty"`
	Presentation      string                `json:"presentation,omitempty"`
	InvocationMessage jsontext.Value        `json:"invocationMessage,omitempty"`
	PastTenseMessage  jsontext.Value        `json:"pastTenseMessage,omitempty"`
	ToolName          string                `json:"toolName,omitempty"`
	InlineReference   jsontext.Value        `json:"inlineReference,omitempty"`
	ToolSpecificData  jsontext.Value        `json:"toolSpecificData,omitempty"`
}

// vscodeCopilotToolData holds terminal-specific tool data.
type vscodeCopilotToolData struct {
	Output struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	} `json:"terminalCommandOutput"`
	State struct {
		ExitCode *int `json:"exitCode"`
	} `json:"terminalCommandState"`
	Kind        string `json:"kind"`
	Language    string `json:"language,omitempty"`
	Command     string `json:"command,omitempty"`
	CommandLine struct {
		Original string `json:"original"`
	} `json:"commandLine,omitempty"`
}

// vscodeCopilotInvocationMsg holds a structured invocation message.
type vscodeCopilotInvocationMsg struct {
	Value string `json:"value"`
}

type vscodeCopilotInlineReference struct {
	FSPath   string         `json:"fsPath"`
	Path     string         `json:"path"`
	External string         `json:"external"`
	Name     jsontext.Value `json:"name"`
	URI      struct {
		Path string `json:"path"`
	} `json:"uri"`
}

// vscodeCopilotWorkspace holds the workspace.json manifest.
type vscodeCopilotWorkspace struct {
	Folder    string `json:"folder"`
	Workspace string `json:"workspace"`
}

// parseSession parses a VSCode Copilot chat session file (.json or .jsonl).
// Returns (nil, nil, nil) if the file is empty or contains no meaningful
// content.
func (p *vscodeCopilotProvider) parseSession(
	path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	var data []byte
	if strings.HasSuffix(path, ".jsonl") {
		data, err = ReconstructJSONL(path)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) == 0 {
		return nil, nil, nil
	}

	sess, msgs, err := ParseVSCodeCopilotData(
		data, path, project, machine, parser.AgentVSCodeCopilot,
	)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, nil
	}

	sess.Agent = parser.AgentVSCodeCopilot
	sess.ID = "vscode-copilot:" + strings.TrimPrefix(
		sess.ID, "vscode-copilot:",
	)
	sess.File = parser.FileInfo{
		Path:  path,
		Size:  info.Size(),
		Mtime: info.ModTime().UnixNano(),
	}

	return sess, msgs, nil
}

// ParseVSCodeCopilotData parses VSCode-style chat session JSON
// data. Used by both VSCode Copilot and Positron parsers since
// the formats are identical.
func ParseVSCodeCopilotData(
	data []byte, path, project, machine string, agent parser.AgentType,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	var session VSCodeCopilotSession
	if err := jsonutil.Unmarshal(data, &session); err != nil {
		return nil, nil, fmt.Errorf(
			"unmarshal %s: %w", path, err,
		)
	}

	if len(session.Requests) == 0 {
		return nil, nil, nil
	}

	var messages []parser.ParsedMessage
	var firstMessage string
	ordinal := 0

	var usageEvents []parser.ParsedUsageEvent
	totalOutput := 0
	peakContext := 0
	sawTokens := false
	startedAt := session.CreationDate.Time()

	for _, req := range session.Requests {
		userUUID, assistantUUID := "", ""
		if agent == parser.AgentVSCodeCopilot || agent == parser.AgentPositron {
			if err := req.RequestID.Validate(); err != nil {
				return nil, nil, fmt.Errorf("unmarshal %s: %w", path, err)
			}
			if req.RequestID.Value != "" {
				userUUID = string(agent) + ":user:" + req.RequestID.Value
				assistantUUID = string(agent) + ":assistant:" + req.RequestID.Value
			}
		}
		// User message
		text := strings.TrimSpace(req.Message.Text)
		if text != "" {
			if !req.IsSystemInitiated && firstMessage == "" {
				firstMessage = parser.Truncate(
					strings.ReplaceAll(text, "\n", " "), 300,
				)
			}
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				IsSystem:      req.IsSystemInitiated,
				SourceUUID:    userUUID,
				Content:       text,
				Timestamp:     req.Timestamp.Time(),
				ContentLength: len(text),
			})
			ordinal++
		}

		// Token accounting: VSCode records prompt/output tokens and
		// the resolved model in result.metadata. Emit one usage event
		// per turn so the cost gets catalog-priced downstream.
		if ev, ok := vscodeCopilotUsageEvent(req, startedAt); ok {
			usageEvents = append(usageEvents, ev)
			totalOutput += ev.OutputTokens
			// promptTokens is the full context billed for the turn,
			// so the largest one is the session's peak context.
			peakContext = max(peakContext, ev.InputTokens)
			sawTokens = true
		}

		// Assistant response: parse response items
		respText, thinking, toolCalls, err := parseVSCodeCopilotResponse(
			req.Response,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("parse %s response: %w", path, err)
		}

		hasToolUse := len(toolCalls) > 0
		displayContent := respText
		if hasToolUse {
			toolText := parser.FormatVSCodeCopilotToolCalls(toolCalls)
			if respText == "" {
				displayContent = toolText
			} else {
				displayContent = toolText + "\n\n" + respText
			}
		}

		var dialogue *string
		if thinking != "" {
			dialogue = &respText
			block := "[Thinking]\n" + thinking + "\n[/Thinking]"
			if displayContent != "" {
				block += "\n\n" + displayContent
			}
			displayContent = block
		}
		if displayContent == "" && !hasToolUse {
			continue
		}

		// The model is recorded per message because a session can
		// switch models between turns; the per-turn usage event
		// carries the same value for cost accounting.
		md, _ := vscodeCopilotMetadataOf(req)

		messages = append(messages, parser.ParsedMessage{
			Ordinal:       ordinal,
			Role:          parser.RoleAssistant,
			SourceUUID:    assistantUUID,
			Content:       displayContent,
			ThinkingText:  thinking,
			DialogueText:  dialogue,
			HasThinking:   thinking != "",
			Timestamp:     req.Timestamp.Time(),
			HasToolUse:    hasToolUse,
			ContentLength: len(displayContent),
			ToolCalls:     toolCalls,
			Model:         vscodeCopilotModel(req, md),
		})
		ordinal++
	}

	if len(messages) == 0 {
		return nil, nil, nil
	}

	sessionID := string(session.SessionID)
	if sessionID == "" {
		// Fall back to filename (strip .json or .jsonl)
		base := filepath.Base(path)
		sessionID = strings.TrimSuffix(
			strings.TrimSuffix(base, ".jsonl"), ".json",
		)
	}

	// customTitle holds both /rename names and generated titles. It
	// stands in for the first message only when there is no user text.
	sessionName := strings.TrimSpace(session.CustomTitle)
	if firstMessage == "" {
		firstMessage = sessionName
	}

	userCount := 0
	for _, m := range messages {
		if m.Role == parser.RoleUser && !m.IsSystem && m.Content != "" {
			userCount++
		}
	}

	endedAt := session.LastMessageDate.Time()
	if endedAt.IsZero() && len(session.Requests) > 0 {
		last := session.Requests[len(session.Requests)-1]
		endedAt = last.Timestamp.Time()
	}

	sess := &parser.ParsedSession{
		ID:               sessionID,
		Project:          project,
		Machine:          machine,
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		UsageEvents:      usageEvents,
	}

	if sawTokens {
		sess.TotalOutputTokens = totalOutput
		sess.HasTotalOutputTokens = true
		sess.PeakContextTokens = peakContext
		sess.HasPeakContextTokens = true
	}

	return sess, messages, nil
}

// vscodeCopilotUsageEvent builds a per-turn usage event from a
// request's result.metadata token accounting. Returns ok=false
// when the request carries no usable token data. The prompt size
// (promptTokens) is the full context billed for that turn; without
// a cache breakdown it is treated as input tokens, so the derived
// cost is an upper-bound estimate that ignores prompt-cache discounts.
func vscodeCopilotUsageEvent(
	req VSCodeCopilotRequest, sessionStart time.Time,
) (parser.ParsedUsageEvent, bool) {
	if req.Result == nil || len(req.Result.Metadata) == 0 {
		return parser.ParsedUsageEvent{}, false
	}
	md, ok := vscodeCopilotMetadataOf(req)
	if !ok {
		return parser.ParsedUsageEvent{}, false
	}
	if md.PromptTokens <= 0 && md.OutputTokens <= 0 {
		return parser.ParsedUsageEvent{}, false
	}

	// resolvedModel is already in pricing-catalog form
	// (e.g. "claude-opus-4-8"). Fall back to the prefixed modelId
	// (e.g. "copilot/claude-opus-4.8") and normalize it.
	model := vscodeCopilotModel(req, md)

	return parser.ParsedUsageEvent{
		Source:       "vscode-copilot",
		Model:        model,
		InputTokens:  md.PromptTokens,
		OutputTokens: md.OutputTokens,
		OccurredAt:   parser.TimeString(req.Timestamp.Time(), sessionStart),
	}, true
}

// vscodeCopilotMetadataOf decodes a request's result.metadata, which
// carries the per-turn token accounting and resolved model. ok is
// false when the request has no metadata object.
func vscodeCopilotMetadataOf(
	req VSCodeCopilotRequest,
) (vscodeCopilotMetadata, bool) {
	if req.Result == nil || len(req.Result.Metadata) == 0 {
		return vscodeCopilotMetadata{}, false
	}
	var md vscodeCopilotMetadata
	if err := jsonutil.Unmarshal(req.Result.Metadata, &md); err != nil {
		return vscodeCopilotMetadata{}, false
	}
	return md, true
}

// vscodeCopilotModel resolves the model that served a request, for
// both its usage event and its assistant message. resolvedModel is
// already in pricing-catalog form (e.g. "claude-opus-4-8"); the
// prefixed modelId (e.g. "copilot/claude-opus-4.8") is the fallback
// used when a request carries no metadata.
func vscodeCopilotModel(
	req VSCodeCopilotRequest, md vscodeCopilotMetadata,
) string {
	model := md.ResolvedModel
	if model == "" {
		model = strings.TrimPrefix(req.ModelID, "copilot/")
	}
	return parser.NormalizeCopilotModel(model)
}

// parseVSCodeCopilotResponse extracts text, thinking, and tool calls
// from the response items array.
func parseVSCodeCopilotResponse(
	raw []jsontext.Value,
) (string, string, []parser.ParsedToolCall, error) {
	var thinkingParts []string
	var response strings.Builder
	var refs []text.Index
	var toolCalls []parser.ParsedToolCall

	items := make([]vscodeCopilotResponseItem, 0, len(raw))
	for _, r := range raw {
		var item vscodeCopilotResponseItem
		if err := jsonutil.Unmarshal(r, &item); err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				return "", "", nil, err
			}
			continue
		}
		items = append(items, item)
	}

	// VS Code can persist one tool call as two invocations that share a
	// toolCallId: a hidden extension placeholder and the built-in tool it
	// delegates to (copilot_fetchWebPage, then vscode_fetchWebPage_internal).
	// Keep one call per ID so tool_use_id stays unique within the message,
	// preferring the visible invocation, which carries the input.
	visibleCall := map[string]bool{}
	for _, item := range items {
		if item.Kind == "toolInvocationSerialized" &&
			item.ToolID != "" && item.Presentation != "hidden" {
			visibleCall[string(item.ToolCallID)] = true
		}
	}
	seenCall := map[string]bool{}

	for _, item := range items {
		switch item.Kind {
		case "toolInvocationSerialized":
			if item.ToolID != "" {
				tc := parser.ParsedToolCall{
					ToolUseID: string(item.ToolCallID),
					ToolName:  item.ToolID,
					Category: parser.NormalizeToolCategory(
						NormalizeVSCodeToolName(item.ToolID),
					),
				}
				if id := tc.ToolUseID; id != "" {
					if seenCall[id] || (item.Presentation == "hidden" && visibleCall[id]) {
						continue
					}
					seenCall[id] = true
				}
				var td vscodeCopilotToolData
				if len(item.ToolSpecificData) > 0 {
					_ = jsonutil.Unmarshal(item.ToolSpecificData, &td)
				}
				tc.InputJSON = extractVSCopilotInputJSON(item.InvocationMessage, item.PastTenseMessage, td)
				tc.ResultEvents = td.resultEvents(tc.ToolUseID)
				toolCalls = append(toolCalls, tc)
			}
		case "prepareToolInvocation":
			// Skip, the actual invocation comes later.
		case "inlineReference":
			start := response.Len()
			response.WriteString(extractVSCodeInlineReference(item))
			if response.Len() > start {
				refs = append(refs, text.NewIndex(start, response.Len()))
			}
		case "undoStop", "codeblockUri", "textEditGroup":
			// Skip non-text items.
		case "thinking":
			var thinking string
			if item.Value.Kind() == '[' {
				var chunks []string
				if err := jsonutil.Unmarshal(item.Value, &chunks); err != nil {
					continue
				}
				thinking = strings.Join(chunks, "")
			} else if err := jsonutil.Unmarshal(item.Value, &thinking); err != nil {
				continue
			}
			if strings.TrimSpace(thinking) != "" {
				thinkingParts = append(thinkingParts, thinking)
			}
		default:
			// Markdown has no kind. Keep string values from unknown kinds too.
			var value string
			if jsonutil.Unmarshal(item.Value, &value) == nil && value != "" {
				response.WriteString(value)
			}
		}
	}

	return strings.TrimSpace(formatVSCodeReferences(response.String(), refs)), strings.Join(thinkingParts, "\n\n"), toolCalls, nil
}

// formatVSCodeReferences puts backticks around linked names, except those
// already inside Markdown code.
func formatVSCodeReferences(s string, refs []text.Index) string {
	if len(refs) == 0 {
		return s
	}
	var code []text.Index
	for _, idx := range parser.MarkdownCodeRanges([]byte(s)) {
		code = append(code, idx)
	}
	var out strings.Builder
	pos := 0
	for _, ref := range refs {
		if slices.ContainsFunc(code, func(c text.Index) bool {
			return c.Start <= ref.Start && ref.Start < c.Stop
		}) {
			continue
		}
		out.WriteString(s[pos:ref.Start])
		out.WriteString("`" + s[ref.Start:ref.Stop] + "`")
		pos = ref.Stop
	}
	out.WriteString(s[pos:])
	return out.String()
}

func vscodeReferenceName(raw jsontext.Value) string {
	var name string
	if raw.Kind() == '"' {
		_ = jsonutil.Unmarshal(raw, &name)
	}
	return name
}

func extractVSCodeInlineReference(item vscodeCopilotResponseItem) string {
	var ref vscodeCopilotInlineReference
	if err := jsonutil.Unmarshal(item.InlineReference, &ref); err != nil {
		return ""
	}
	label := cmp.Or(vscodeReferenceName(item.Name), vscodeReferenceName(ref.Name))
	if label == "" && ref.URI.Path != "" {
		label = path.Base(ref.URI.Path)
	}
	return cmp.Or(label, ref.FSPath, ref.Path, strings.TrimPrefix(ref.External, "file://"))
}

// NormalizeVSCodeToolName maps VSCode Copilot tool IDs to
// names that the taxonomy can categorize.
func NormalizeVSCodeToolName(toolID string) string {
	switch toolID {
	// File reading
	case "copilot_readFile",
		"copilot_getNotebookSummary",
		"copilot_readNotebookCellOutput",
		"copilot_getVSCodeAPI",
		"copilot_getChangedFiles",
		"copilot_listCodeUsages",
		"copilot_getErrors":
		return "read_file"

	// Editing
	case "copilot_replaceString",
		"copilot_multiReplaceString",
		"copilot_applyPatch",
		"copilot_editNotebook",
		"vscode_editFile_internal":
		return "edit_file"

	// File insertion / creation
	case "copilot_insertEdit":
		return "edit_file"
	case "copilot_createFile",
		"copilot_createDirectory":
		return "create_file"
	case "copilot_deleteFile":
		return "write"

	// Terminal / shell execution
	case "copilot_runInTerminal",
		"copilot_runTerminalLastCommand",
		"copilot_runCommand",
		"copilot_terminalCommand",
		"copilot_getTerminalOutput",
		"copilot_getTerminalLastCommand",
		"copilot_getTerminalSelection",
		"copilot_runTests",
		"copilot_runNotebookCell",
		"copilot_runVscodeCommand",
		"run_in_terminal",
		"runTests",
		"terminal_last_command",
		"get_terminal_output":
		return "shell"

	// Search / grep
	case "copilot_searchFiles",
		"copilot_findFilesByName",
		"copilot_findTextInFiles",
		"copilot_searchCodebase":
		return "grep"

	// Directory listing
	case "copilot_listDir",
		"copilot_listDirectory",
		"copilot_findFiles":
		return "glob"

	// Web
	case "copilot_fetchWebPage",
		"vscode_fetchWebPage_internal",
		"copilot_openSimpleBrowser":
		return "read_web_page"

	// GitHub
	case "copilot_githubRepo":
		return "read_file"

	// Subagent
	case "runSubagent":
		return "Task"

	// Todo
	case "manage_todo_list":
		return "Task"

	// Thinking (treated as tool)
	case "copilot_think":
		return "Tool"

	default:
		return toolID
	}
}

// VS Code serializes blank terminal cells as cursor-forward escapes.
var terminalColumnGap = regexp.MustCompile(`\x1b\[([0-9]*)C`)

func (td vscodeCopilotToolData) terminalText() string {
	text := terminalColumnGap.ReplaceAllStringFunc(td.Output.Text, func(seq string) string {
		n, _ := strconv.Atoi(seq[2 : len(seq)-1])
		return strings.Repeat(" ", max(1, min(n, 4096)))
	})
	text = strings.ReplaceAll(ansi.Strip(text), "\r\n", "\n")
	if td.Output.Truncated {
		if text = strings.TrimSuffix(text, "\n"); text != "" {
			text += "\n"
		}
		return text + "[output truncated]"
	}
	return text
}

func (td vscodeCopilotToolData) resultEvents(id string) []parser.ParsedToolResultEvent {
	code := td.State.ExitCode
	if td.Output.Text == "" && !td.Output.Truncated && code == nil {
		return nil
	}
	event := parser.ParsedToolResultEvent{ToolUseID: id, Content: td.terminalText()}
	if code != nil {
		event.Status = "completed"
		if *code != 0 {
			event.Status = "errored"
		}
	}
	return []parser.ParsedToolResultEvent{event}
}

// extractVSCopilotInputJSON builds an InputJSON string from
// the invocationMessage and toolSpecificData fields.
func extractVSCopilotInputJSON(
	invocationMsg, pastTenseMsg jsontext.Value, td vscodeCopilotToolData,
) string {
	result := make(map[string]any)

	// Extract message from invocationMessage (string or object)
	msg := extractInvocationText(pastTenseMsg)
	if msg == "" {
		msg = extractInvocationText(invocationMsg)
	}
	if msg != "" {
		result["message"] = msg
	}

	command := td.Command
	if command == "" {
		command = td.CommandLine.Original
	}
	if command != "" {
		result["command"] = command
	}

	if len(result) == 0 {
		return ""
	}
	data, err := jsonutil.Marshal(result, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return string(data)
}

// extractInvocationText extracts a human-readable string
// from an invocationMessage field which can be a plain
// string or a {"value": "..."} object.
func extractInvocationText(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	// Try string first
	var s string
	if err := jsonutil.Unmarshal(raw, &s); err == nil {
		return s
	}
	// Try object with value field
	var obj vscodeCopilotInvocationMsg
	if err := jsonutil.Unmarshal(raw, &obj); err == nil {
		return obj.Value
	}
	return ""
}

// WorkspaceManifestReader indirects ReadVSCodeWorkspaceManifest so the
// VSCode-Copilot and Positron discovery paths can resolve the manifest once
// per workspace dir and tests can observe how often it runs.
var WorkspaceManifestReader = ReadVSCodeWorkspaceManifest

// ReadVSCodeWorkspaceManifest reads the workspace.json file
// in a workspaceStorage hash directory and extracts the
// project folder path.
func ReadVSCodeWorkspaceManifest(hashDir string) string {
	path := filepath.Join(hashDir, "workspace.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	var ws vscodeCopilotWorkspace
	if err := jsonutil.Unmarshal(data, &ws); err != nil {
		return ""
	}

	uri := ws.Folder
	if uri == "" {
		uri = ws.Workspace
	}
	if uri == "" {
		return ""
	}

	// Extract path from file:// URI
	return extractProjectFromURI(uri)
}

// extractProjectFromURI extracts a human-readable project
// name from a file URI like "file:///Users/dev/projects/My%20App",
// decoding URI escapes so the name reads "My App".
func extractProjectFromURI(uri string) string {
	path := strings.TrimPrefix(uri, "file://")

	// On Windows the path might start with /C:/ - trim the
	// leading slash for windows paths.
	if path != uri && len(path) > 2 && path[0] == '/' &&
		path[2] == ':' {
		path = path[1:]
	}

	name := filepath.Base(path)
	if decoded, err := url.PathUnescape(name); err == nil {
		return decoded
	}
	return name
}

// jsonlOp represents a single operation in a VSCode JSONL
// session operation log.
type jsonlOp struct {
	Kind int              `json:"kind"`
	K    []jsontext.Value `json:"k,omitempty"`
	V    jsontext.Value   `json:"v,omitempty"`
	I    *int             `json:"i,omitempty"`
}

const vscodeCopilotHardRecordLimit = 128 << 20

// ReconstructJSONL reads a VSCode JSONL operation log and
// replays mutations to reconstruct the full session JSON.
//
// Format:
//   - kind=0 (Initial): first line, contains full snapshot
//   - kind=1 (Set): update property at path k
//   - kind=2 (Push): optionally truncate the array at path k, then append
//   - kind=3 (Delete): remove property at path k
func ReconstructJSONL(path string) ([]byte, error) {
	return reconstructJSONLWithLimit(path, vscodeCopilotHardRecordLimit)
}

func reconstructJSONLWithLimit(path string, hardRecordLimit int) ([]byte, error) {
	if hardRecordLimit <= 0 {
		return nil, errors.New("VS Code Copilot hard replay limit must be positive")
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)

	var state any

	for {
		record, err := readVSCodeCopilotRecord(reader, hardRecordLimit)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		var op jsonlOp
		if err := jsonutil.Unmarshal(record, &op); err != nil {
			continue
		}

		switch op.Kind {
		case 0: // Initial
			if err := jsonutil.Unmarshal(op.V, &state); err != nil {
				return nil, fmt.Errorf(
					"jsonl initial: %w", err,
				)
			}
			if !op.V.IsValid() {
				markDamagedVSCodeIDs(op.V, nil, &state)
			}
			projectVSCodeCopilotResultOutput(state)

		case 1: // Set
			if state == nil || len(op.K) == 0 {
				continue
			}
			keys := decodeJSONLKeys(op.K)
			destination := classifyVSCodeCopilotDestination(keys)
			switch destination {
			case vscodeCopilotDestinationExactOutput, vscodeCopilotDestinationBelowOutput:
				if destination == vscodeCopilotDestinationExactOutput {
					jsonlSet(state, keys, []any{})
				}
				continue
			case vscodeCopilotDestinationOutside, vscodeCopilotDestinationExactResultDetails:
				// Decode retained values before applying their projection.
			}
			var val any
			if err := jsonutil.Unmarshal(op.V, &val); err != nil {
				continue
			}
			if !op.V.IsValid() {
				markDamagedVSCodeIDs(op.V, keys, &val)
			}
			if destination == vscodeCopilotDestinationExactResultDetails {
				projectVSCodeCopilotResultDetails(val)
			} else {
				projectVSCodeCopilotResultOutput(val)
			}
			jsonlSet(state, keys, val)

		case 2: // Push
			if state == nil || len(op.K) == 0 {
				continue
			}
			keys := decodeJSONLKeys(op.K)
			if destination := classifyVSCodeCopilotDestination(keys); destination == vscodeCopilotDestinationExactOutput || destination == vscodeCopilotDestinationBelowOutput {
				continue
			}
			var items []any
			if len(op.V) != 0 && jsonutil.Unmarshal(op.V, &items) != nil {
				continue
			}
			if len(op.V) != 0 && !op.V.IsValid() {
				var itemsAny any = items
				markDamagedVSCodeIDs(op.V, keys, &itemsAny)
			}
			if classifyVSCodeCopilotDestination(keys) == vscodeCopilotDestinationExactResultDetails {
				for _, item := range items {
					projectVSCodeCopilotResultDetails(item)
				}
			} else {
				projectVSCodeCopilotResultOutput(items)
			}
			jsonlPush(state, keys, items, op.I)

		case 3: // Delete
			if state == nil || len(op.K) == 0 {
				continue
			}
			keys := decodeJSONLKeys(op.K)
			jsonlDelete(state, keys)
		}
	}

	if state == nil {
		return nil, nil
	}
	if err := checkDamagedVSCodeIDs(state); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	return jsonutil.Marshal(state, json.Deterministic(true))
}

// ValidateVSCodeCopilotResponseIDs rejects response items with invalid UTF-8
// or lone UTF-16 surrogates in toolCallId before a caller re-marshals the
// session through tolerant JSON encoding.
func ValidateVSCodeCopilotResponseIDs(requests []VSCodeCopilotRequest) error {
	for _, req := range requests {
		for _, raw := range req.Response {
			if raw.IsValid() {
				continue
			}
			var item struct {
				ToolCallID jsonutil.StrictString `json:"toolCallId"`
			}
			if err := jsonutil.Unmarshal(raw, &item); errors.Is(err, jsonutil.ErrInvalidStrictString) {
				return err
			}
		}
	}
	return nil
}

// damagedVSCodeID marks a strict VS Code identifier field (sessionId,
// requestId, or toolCallId) whose raw JSON string contained invalid UTF-8 or a
// lone UTF-16 surrogate before tolerant replay decoding replaced it with
// U+FFFD. Storing the marker inside the replayed tree lets later Set, Delete,
// or Push-splice operations clear it if the damaged entry is overwritten or
// removed.
type damagedVSCodeID struct{}

func markDamagedVSCodeIDs(raw jsontext.Value, keys []string, dst *any) {
	switch len(keys) {
	case 0:
		markDamagedVSCodeRoot(raw, *dst)
	case 1:
		switch keys[0] {
		case "sessionId":
			if raw.Kind() == '"' && !raw.IsValid() {
				*dst = damagedVSCodeID{}
			}
		case "requests":
			markDamagedVSCodeRequests(raw, *dst)
		}
	case 2:
		if keys[0] == "requests" {
			markDamagedVSCodeRequest(raw, *dst)
		}
	case 3:
		if keys[0] == "requests" {
			switch keys[2] {
			case "requestId":
				if raw.Kind() == '"' && !raw.IsValid() {
					*dst = damagedVSCodeID{}
				}
			case "response":
				markDamagedVSCodeResponse(raw, *dst)
			}
		}
	case 4:
		if keys[0] == "requests" && keys[2] == "response" {
			markDamagedVSCodeResponseItem(raw, *dst)
		}
	case 5:
		if keys[0] == "requests" && keys[2] == "response" && keys[4] == "toolCallId" {
			if raw.Kind() == '"' && !raw.IsValid() {
				*dst = damagedVSCodeID{}
			}
		}
	}
}

func markDamagedVSCodeRoot(raw jsontext.Value, val any) {
	m, ok := val.(map[string]any)
	if !ok || raw.Kind() != '{' {
		return
	}
	walkVSCodeRawObject(raw, func(name string, childRaw jsontext.Value) {
		switch name {
		case "sessionId":
			if childRaw.Kind() == '"' && !childRaw.IsValid() {
				m[name] = damagedVSCodeID{}
			}
		case "requests":
			if !childRaw.IsValid() {
				markDamagedVSCodeRequests(childRaw, m[name])
			}
		}
	})
}

func markDamagedVSCodeRequests(raw jsontext.Value, val any) {
	arr, ok := val.([]any)
	if !ok || raw.Kind() != '[' {
		return
	}
	walkVSCodeRawArray(raw, func(i int, elemRaw jsontext.Value) {
		if i < len(arr) && !elemRaw.IsValid() {
			markDamagedVSCodeRequest(elemRaw, arr[i])
		}
	})
}

func markDamagedVSCodeRequest(raw jsontext.Value, val any) {
	m, ok := val.(map[string]any)
	if !ok || raw.Kind() != '{' {
		return
	}
	walkVSCodeRawObject(raw, func(name string, childRaw jsontext.Value) {
		switch name {
		case "requestId":
			if childRaw.Kind() == '"' && !childRaw.IsValid() {
				m[name] = damagedVSCodeID{}
			}
		case "response":
			if !childRaw.IsValid() {
				markDamagedVSCodeResponse(childRaw, m[name])
			}
		}
	})
}

func markDamagedVSCodeResponse(raw jsontext.Value, val any) {
	arr, ok := val.([]any)
	if !ok || raw.Kind() != '[' {
		return
	}
	walkVSCodeRawArray(raw, func(i int, elemRaw jsontext.Value) {
		if i < len(arr) && !elemRaw.IsValid() {
			markDamagedVSCodeResponseItem(elemRaw, arr[i])
		}
	})
}

func markDamagedVSCodeResponseItem(raw jsontext.Value, val any) {
	m, ok := val.(map[string]any)
	if !ok || raw.Kind() != '{' {
		return
	}
	walkVSCodeRawObject(raw, func(name string, childRaw jsontext.Value) {
		if name == "toolCallId" && childRaw.Kind() == '"' && !childRaw.IsValid() {
			m[name] = damagedVSCodeID{}
		}
	})
}

func walkVSCodeRawObject(raw jsontext.Value, visit func(name string, value jsontext.Value)) {
	dec := jsonutil.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return
	}
	for dec.PeekKind() != '}' {
		nameTok, err := dec.ReadToken()
		if err != nil {
			return
		}
		name := nameTok.String()
		valRaw, err := dec.ReadValue()
		if err != nil {
			return
		}
		visit(name, valRaw)
	}
}

func walkVSCodeRawArray(raw jsontext.Value, visit func(index int, value jsontext.Value)) {
	dec := jsonutil.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '[' {
		return
	}
	for i := 0; dec.PeekKind() != ']'; i++ {
		elemRaw, err := dec.ReadValue()
		if err != nil {
			return
		}
		visit(i, elemRaw)
	}
}

func checkDamagedVSCodeIDs(state any) error {
	root, ok := state.(map[string]any)
	if !ok {
		return nil
	}
	if _, damaged := root["sessionId"].(damagedVSCodeID); damaged {
		return fmt.Errorf("sessionId: %w", jsonutil.ErrInvalidStrictString)
	}
	requests, ok := root["requests"].([]any)
	if !ok {
		return nil
	}
	for _, reqAny := range requests {
		req, ok := reqAny.(map[string]any)
		if !ok {
			continue
		}
		if _, damaged := req["requestId"].(damagedVSCodeID); damaged {
			return fmt.Errorf("requestId: %w", jsonutil.ErrInvalidStrictString)
		}
		response, ok := req["response"].([]any)
		if !ok {
			continue
		}
		for _, itemAny := range response {
			item, ok := itemAny.(map[string]any)
			if !ok {
				continue
			}
			if _, damaged := item["toolCallId"].(damagedVSCodeID); damaged {
				return fmt.Errorf("toolCallId: %w", jsonutil.ErrInvalidStrictString)
			}
		}
	}
	return nil
}

func readVSCodeCopilotRecord(
	source *bufio.Reader,
	limit int,
) ([]byte, error) {
	var record []byte
	for {
		chunk, prefix, err := source.ReadLine()
		if err != nil {
			return nil, err
		}
		if len(record)+len(chunk) > limit {
			return nil, fmt.Errorf(
				"VS Code Copilot JSONL record exceeds %d-byte safety ceiling",
				limit,
			)
		}
		record = append(record, chunk...)
		if !prefix {
			return record, nil
		}
	}
}

type vscodeCopilotDestination int

const (
	vscodeCopilotDestinationOutside vscodeCopilotDestination = iota
	vscodeCopilotDestinationExactResultDetails
	vscodeCopilotDestinationExactOutput
	vscodeCopilotDestinationBelowOutput
)

func classifyVSCodeCopilotDestination(keys []string) vscodeCopilotDestination {
	for i := range keys {
		if keys[i] != "resultDetails" {
			continue
		}
		valid := true
		for j := i + 1; j < len(keys); j++ {
			if keys[j] == "output" {
				if j == len(keys)-1 {
					return vscodeCopilotDestinationExactOutput
				}
				return vscodeCopilotDestinationBelowOutput
			}
			if _, err := strconv.Atoi(keys[j]); err != nil {
				valid = false
				break
			}
		}
		if valid {
			return vscodeCopilotDestinationExactResultDetails
		}
	}
	return vscodeCopilotDestinationOutside
}

func projectVSCodeCopilotResultOutput(value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if key == "resultDetails" {
				projectVSCodeCopilotResultDetails(child)
				continue
			}
			projectVSCodeCopilotResultOutput(child)
		}
	case []any:
		for _, child := range v {
			projectVSCodeCopilotResultOutput(child)
		}
	}
}

func projectVSCodeCopilotResultDetails(value any) {
	switch details := value.(type) {
	case map[string]any:
		if details == nil {
			return
		}
		details["output"] = []any{}
		for key, child := range details {
			if key != "output" {
				projectVSCodeCopilotResultOutput(child)
			}
		}
	case []any:
		for _, child := range details {
			projectVSCodeCopilotResultDetails(child)
		}
	}
}

// decodeJSONLKeys converts raw JSON key elements to strings.
// Keys can be strings (object keys) or numbers (array indices).
func decodeJSONLKeys(raw []jsontext.Value) []string {
	keys := make([]string, len(raw))
	for i, r := range raw {
		var s string
		if err := jsonutil.Unmarshal(r, &s); err == nil {
			keys[i] = s
			continue
		}
		// Must be a number (array index)
		keys[i] = strings.TrimSpace(string(r))
	}
	return keys
}

// jsonlNavigate traverses the state tree to the parent of
// the target, returning the parent and the final key.
func jsonlNavigate(
	state any, keys []string,
) (any, string) {
	current := state
	for _, k := range keys[:len(keys)-1] {
		current = jsonlChild(current, k)
		if current == nil {
			return nil, ""
		}
	}
	return current, keys[len(keys)-1]
}

func jsonlChild(node any, key string) any {
	switch n := node.(type) {
	case map[string]any:
		return n[key]
	case []any:
		idx, err := strconv.Atoi(key)
		if err != nil || idx < 0 || idx >= len(n) {
			return nil
		}
		return n[idx]
	}
	return nil
}

func jsonlSet(
	state any, keys []string, val any,
) {
	parent, lastKey := jsonlNavigate(state, keys)
	if parent == nil {
		return
	}
	switch p := parent.(type) {
	case map[string]any:
		p[lastKey] = val
	case []any:
		idx, err := strconv.Atoi(lastKey)
		if err != nil || idx < 0 || idx >= len(p) {
			return
		}
		p[idx] = val
	}
}

func jsonlPush(
	state any, keys []string,
	items []any, spliceIdx *int,
) {
	parent, key := jsonlNavigate(state, keys)
	arr, ok := jsonlChild(parent, key).([]any)
	if !ok {
		return
	}
	// VS Code sets the array length before appending any new items.
	// A checkpoint restore only hides later turns, so they can be redone. VS Code
	// removes them when it saves the next prompt, so a rewind never saves an empty chat.
	if spliceIdx != nil {
		idx := max(0, min(*spliceIdx, len(arr)))
		arr = slices.Delete(arr, idx, len(arr))
	}
	jsonlSet(parent, []string{key}, append(arr, items...))
}

func jsonlDelete(state any, keys []string) {
	parent, lastKey := jsonlNavigate(state, keys)
	if parent == nil {
		return
	}
	if m, ok := parent.(map[string]any); ok {
		delete(m, lastKey)
	}
}

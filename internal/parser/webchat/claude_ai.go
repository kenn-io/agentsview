package webchat

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

type claudeAIConversation struct {
	UUID        exportedChatID    `json:"uuid"`
	Name        string            `json:"name"`
	CreatedAt   string            `json:"created_at"`
	UpdatedAt   string            `json:"updated_at"`
	Messages    []claudeAIMessage `json:"chat_messages"`
	CurrentLeaf jsontext.Value    `json:"current_leaf_message_uuid"`
}

type claudeAIMessage struct {
	UUID        jsonutil.StrictString `json:"uuid"`
	Parent      jsontext.Value        `json:"parent_message_uuid"`
	Text        string                `json:"text"`
	Content     []claudeAIBlock       `json:"content"`
	Sender      string                `json:"sender"`
	CreatedAt   string                `json:"created_at"`
	Attachments []claudeAIAttachment  `json:"attachments"`
}

// claudeAIBlock represents a content block within a message.
// Block types: text, thinking, tool_use, tool_result,
// voice_note, token_budget. Tool blocks carry the Messages API
// fields: tool_use has id, name, and input; tool_result has
// tool_use_id, is_error, and content.
type claudeAIBlock struct {
	Type      string                `json:"type"`
	Text      string                `json:"text"`
	Thinking  string                `json:"thinking"`
	ID        jsonutil.StrictString `json:"id"`
	Name      string                `json:"name"`
	Input     jsontext.Value        `json:"input"`
	ToolUseID jsonutil.StrictString `json:"tool_use_id"`
	IsError   bool                  `json:"is_error"`
	Content   jsontext.Value        `json:"content"`
}

// ClaudeAIExportParser is implemented by the Claude.ai import-only provider to
// stream a Claude.ai conversations export. Claude.ai sessions are never
// discovered or synced from disk; they only enter the archive through a
// one-shot import, so this entry point lives on the provider rather than the
// Discover/Parse path. Callers obtain it via NewProvider(AgentClaudeAI, ...)
// and a type assertion.
type ClaudeAIExportParser interface {
	// ParseClaudeAIExport streams a Claude.ai conversations.json export and
	// calls onConversation for each non-empty conversation. A conversation
	// that cannot be converted supplies only its session ID, its name if
	// readable, and the error.
	ParseClaudeAIExport(
		r io.Reader,
		onConversation func(parser.ParseResult, error) error,
	) error
}

// validExportedChatID reports whether id can become a session ID. Changing a
// damaged one could give two chats the same ID.
func validExportedChatID(id string) bool {
	return id != "" && stringutil.SanitizeUTF8(id) == id
}

// exportedChatID decodes a JSON string identifier only when its raw JSON bytes
// contain valid UTF-8 with no lone UTF-16 surrogates, so tolerant decoding
// cannot fold two distinct damaged IDs into the same U+FFFD session ID.
type exportedChatID string

func (id *exportedChatID) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	if raw.Kind() == 'n' {
		*id = ""
		return nil
	}
	if raw.Kind() != '"' {
		return fmt.Errorf("expected string conversation id, got %v", raw.Kind())
	}
	if !raw.IsValid() {
		// Mark damaged so validExportedChatID rejects it without collapsing
		// distinct invalid byte or surrogate sequences to U+FFFD.
		*id = "\x00"
		return nil
	}
	var s string
	if err := jsonutil.Unmarshal(raw, &s); err != nil {
		return err
	}
	*id = exportedChatID(s)
	return nil
}

// claudeAIAttachment holds content emitted by Claude attachments.
type claudeAIAttachment struct {
	FileName         string `json:"file_name"`
	ExtractedContent string `json:"extracted_content"`
}

// ParseClaudeAIExport streams a Claude.ai conversations.json
// export and calls onConversation for each non-empty
// conversation until the callback returns an error.
func (p *claudeAIImportOnlyProvider) ParseClaudeAIExport(
	r io.Reader,
	onConversation func(parser.ParseResult, error) error,
) error {
	// AllowDuplicateNames lets dec.ReadValue slice past colliding damaged keys
	// or per-conversation duplicate keys so jsonutil.Unmarshal below enforces
	// strict unique-key validation per conversation without aborting siblings.
	dec := jsonutil.NewDecoder(r, jsontext.AllowDuplicateNames(true))

	tok, err := dec.ReadToken()
	if err != nil {
		return fmt.Errorf("reading opening token: %w", err)
	}
	if tok.Kind() != jsontext.KindBeginArray {
		return fmt.Errorf("expected JSON array, got %v", tok)
	}

	for dec.PeekKind() != jsontext.KindEndArray {
		raw, err := dec.ReadValue()
		if err != nil {
			return fmt.Errorf("decoding conversation: %w", err)
		}

		var conv claudeAIConversation
		var result parser.ParseResult
		err = jsonutil.Unmarshal(raw, &conv)
		if err == nil {
			if len(conv.Messages) == 0 || !validExportedChatID(string(conv.UUID)) {
				continue
			}
			result, err = convertClaudeAIConversation(conv)
		} else {
			// The invalid field may precede the UUID or name. A field
			// that is itself invalid stays empty.
			var fields map[string]jsontext.Value
			if jsonutil.Unmarshal(raw, &fields) == nil {
				_ = jsonutil.Unmarshal(fields["uuid"], &conv.UUID)
				_ = jsonutil.Unmarshal(fields["name"], &conv.Name)
			}
		}
		if err != nil {
			if validExportedChatID(string(conv.UUID)) {
				result.Session.ID = claudeAISessionID(string(conv.UUID))
			}
			result.Session.SessionName = conv.Name
		}
		if err := onConversation(result, err); err != nil {
			return err
		}
	}
	_, err = dec.ReadToken()
	return err
}

// ParseClaudeAIDetail selects the visible branch of a browser-fetched chat.
func ParseClaudeAIDetail(data []byte) (parser.ParseResult, error) {
	var conv *claudeAIConversation
	if err := jsonutil.Unmarshal(data, &conv); err != nil {
		return parser.ParseResult{}, err
	}
	if conv == nil || !validExportedChatID(string(conv.UUID)) || len(conv.Messages) == 0 {
		return parser.ParseResult{}, errors.New("expected conversation with chat_messages")
	}
	messages, err := selectedClaudeAIPath(*conv)
	if err != nil {
		return parser.ParseResult{}, err
	}
	conv.Messages = messages
	return convertClaudeAIConversation(*conv)
}

// assembleClaudeAIContent builds message content from content
// blocks. Falls back to the top-level text field when no
// content blocks have usable text. Each tool_use block becomes a
// tool call whose rendering is inlined at its position in the
// content, and each tool_result block becomes a result event on
// the call it answers.
func assembleClaudeAIContent(
	m claudeAIMessage,
) (content string, hasThinking bool, calls []parser.ParsedToolCall) {
	attachmentParts := buildClaudeAttachmentText(m.Attachments)

	if len(m.Content) == 0 {
		if len(attachmentParts) == 0 {
			return m.Text, false, nil
		}

		contentParts := make([]string, 0, 1+len(attachmentParts))
		if m.Text != "" {
			contentParts = append(contentParts, m.Text)
		}
		contentParts = append(contentParts, attachmentParts...)
		return strings.Join(contentParts, "\n\n"), false, nil
	}

	var (
		contentParts []string
		hasProse     bool
	)
	for _, b := range m.Content {
		switch b.Type {
		case "text":
			if b.Text != "" {
				hasProse = true
				contentParts = append(contentParts, b.Text)
			}
		case "thinking":
			if b.Thinking != "" {
				hasProse = true
				hasThinking = true
				contentParts = append(contentParts,
					"[Thinking]\n"+b.Thinking+"\n[/Thinking]")
			}
		case "tool_use":
			if call, ok := claudeAIToolCall(b); ok {
				calls = append(calls, call)
				contentParts = append(contentParts, call.Rendering)
			}
		case "tool_result":
			attachClaudeAIToolResult(calls, b)
			// voice_note and token_budget are metadata blocks — skip
			// for display content.
		}
	}

	if !hasProse && m.Text != "" {
		contentParts = append([]string{m.Text}, contentParts...)
	}
	contentParts = append(contentParts, attachmentParts...)

	return strings.Join(contentParts, "\n\n"), hasThinking, calls
}

// claudeAIToolCall converts a tool_use block. A block without a name
// cannot be rendered or categorized, so it is skipped.
func claudeAIToolCall(b claudeAIBlock) (parser.ParsedToolCall, bool) {
	if b.Name == "" {
		return parser.ParsedToolCall{}, false
	}
	input := jsonutil.SanitizeRawJSON(b.Input)
	if input == "" || input == "null" {
		input = "{}"
	}
	return parser.ParsedToolCall{
		ToolUseID: string(b.ID),
		ToolName:  b.Name,
		Category:  parser.NormalizeToolCategory(b.Name),
		InputJSON: input,
		Rendering: parser.ToolUseRendering(b.Name, input),
	}, true
}

// attachClaudeAIToolResult records a tool_result block as a result event
// on the call with its tool_use_id. Claude.ai keeps a call and its result
// in the same assistant message, so only calls seen earlier in that
// message are candidates. A result with no matching call is dropped.
func attachClaudeAIToolResult(calls []parser.ParsedToolCall, b claudeAIBlock) {
	toolUseID := string(b.ToolUseID)
	if toolUseID == "" {
		return
	}
	var call *parser.ParsedToolCall
	for i := range calls {
		if calls[i].ToolUseID == toolUseID {
			call = &calls[i]
		}
	}
	if call == nil {
		return
	}
	status := ""
	if b.IsError {
		status = "errored"
	}
	call.ResultEvents = append(call.ResultEvents, parser.ParsedToolResultEvent{
		ToolUseID: toolUseID,
		Source:    "tool_result",
		Status:    status,
		Content:   parser.DecodeContent(string(b.Content)),
	})
}

func buildClaudeAttachmentText(
	attachments []claudeAIAttachment,
) []string {
	parts := make([]string, 0, len(attachments))
	for _, a := range attachments {
		if strings.TrimSpace(a.ExtractedContent) == "" {
			continue
		}
		if a.FileName == "" {
			parts = append(parts, a.ExtractedContent)
			continue
		}
		parts = append(parts, "[Attachment: "+a.FileName+"]\n"+a.ExtractedContent)
	}
	return parts
}

// selectedClaudeAIPath walks the server leaf's ancestors back to the root.
func selectedClaudeAIPath(conv claudeAIConversation) ([]claudeAIMessage, error) {
	const root = "00000000-0000-4000-8000-000000000000"
	var leaf jsonutil.StrictString
	if jsonutil.Unmarshal(conv.CurrentLeaf, &leaf) != nil || leaf == "" || leaf == root {
		return nil, errors.New("expected current_leaf_message_uuid string naming a message")
	}
	byID := make(map[string]claudeAIMessage, len(conv.Messages))
	for _, m := range conv.Messages {
		id := string(m.UUID)
		if _, exists := byID[id]; exists {
			return nil, fmt.Errorf("duplicate message uuid %s", id)
		}
		byID[id] = m
	}
	path := []claudeAIMessage{}
	seen := make(map[string]bool)
	for id := string(leaf); id != root; {
		m, exists := byID[id]
		if !exists {
			return nil, fmt.Errorf("message %s is missing", id)
		}
		if seen[id] {
			return nil, fmt.Errorf("cycle at message %s", id)
		}
		seen[id] = true
		path = append(path, m)
		if len(m.Parent) == 0 || m.Parent.Kind() == jsontext.KindNull {
			break
		}
		var parent jsonutil.StrictString
		if m.Parent.Kind() != jsontext.KindString || jsonutil.Unmarshal(m.Parent, &parent) != nil {
			return nil, fmt.Errorf("message %s's parent must be a string", m.UUID)
		}
		id = string(parent)
	}
	slices.Reverse(path)
	return path, nil
}

func claudeAISessionID(uuid string) string { return "claude-ai:" + uuid }

func convertClaudeAIConversation(
	conv claudeAIConversation,
) (parser.ParseResult, error) {
	startedAt, err := time.Parse(time.RFC3339Nano, conv.CreatedAt)
	if err != nil {
		return parser.ParseResult{},
			fmt.Errorf("parsing created_at: %w", err)
	}

	endedAt, err := time.Parse(time.RFC3339Nano, conv.UpdatedAt)
	if err != nil {
		return parser.ParseResult{},
			fmt.Errorf("parsing updated_at: %w", err)
	}

	var (
		msgs             []parser.ParsedMessage
		userCount        int
		firstUserMessage string
	)

	for i, m := range conv.Messages {
		content, hasThinking, calls := assembleClaudeAIContent(m)

		role := parser.RoleAssistant
		if m.Sender == "human" {
			role = parser.RoleUser
			userCount++
			if firstUserMessage == "" {
				firstUserMessage = content
			}
		}

		ts, _ := time.Parse(time.RFC3339Nano, m.CreatedAt)

		msgs = append(msgs, parser.ParsedMessage{
			Ordinal:       i,
			SourceUUID:    string(m.UUID),
			Role:          role,
			Content:       content,
			Timestamp:     ts,
			HasThinking:   hasThinking,
			HasToolUse:    len(calls) > 0,
			ContentLength: len(content),
			ToolCalls:     calls,
		})
	}

	return parser.ParseResult{
		Session: parser.ParsedSession{
			ID:               claudeAISessionID(string(conv.UUID)),
			Project:          "claude.ai",
			Machine:          "local",
			Agent:            parser.AgentClaudeAI,
			FirstMessage:     firstUserMessage,
			SessionName:      conv.Name,
			StartedAt:        startedAt,
			EndedAt:          endedAt,
			MessageCount:     len(conv.Messages),
			UserMessageCount: userCount,
		},
		Messages: msgs,
	}, nil
}

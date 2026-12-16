package parser

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"time"
)

// deltaSessionID prefixes a raw Delta thread ID into an AgentsView session ID.
func deltaSessionID(rawID string) string {
	return deltaIDPrefix + rawID
}

// deltaRelationshipType classifies a Delta child thread. Delta stores subagent
// runs, forked subthreads, and landing threads as their own threads with a
// parent row: a thread an agent spawned through its spawn tool is a subagent,
// and every other parented thread (a user fork or a landing thread) inherits
// its parent's conversation, so it stays a continuation.
func deltaRelationshipType(parentID string, agentSpawned bool) RelationshipType {
	if parentID == "" {
		return RelNone
	}
	if agentSpawned {
		return RelSubagent
	}
	return RelContinuation
}

// deltaConversation is the normalized conversation content of one Delta thread.
type deltaConversation struct {
	Messages     []ParsedMessage
	StartedAt    time.Time
	EndedAt      time.Time
	FirstMessage string
	UserMessages int
}

// deltaAssistantGroup accumulates the consecutive assistant-side items of one
// turn into a single normalized assistant message, matching how other
// providers represent a turn: thinking, prose, and tool calls on one message.
// Delta stamps every item of one assistant turn with the same turn ID and
// author, so either changing starts a new message.
type deltaAssistantGroup struct {
	author    string
	turnID    string
	timestamp time.Time
	model     string
	texts     []string
	thoughts  []string
	calls     []ParsedToolCall
	results   []ParsedToolResult
}

func (g *deltaAssistantGroup) add(item deltaWatchItem) {
	if g.model == "" {
		g.model = strings.TrimSpace(item.Author.Name)
	}
	timestamp := deltaItemTime(item)
	if g.timestamp.IsZero() {
		g.timestamp = timestamp
	}
	switch item.Kind {
	case "agent_message":
		if text := deltaItemText(item); strings.TrimSpace(text) != "" {
			g.texts = append(g.texts, text)
		}
	case "agent_thought":
		if text := deltaItemText(item); strings.TrimSpace(text) != "" {
			g.thoughts = append(g.thoughts, text)
		}
	case "tool_call":
		call, result, ok := deltaToolCallFromItem(item)
		if !ok {
			return
		}
		g.calls = append(g.calls, call)
		if result != nil {
			g.results = append(g.results, *result)
		}
	}
}

func (g *deltaAssistantGroup) message() ParsedMessage {
	content := strings.Join(g.texts, "\n\n")
	thinking := strings.Join(g.thoughts, "\n\n")
	return ParsedMessage{
		Role:          RoleAssistant,
		Content:       content,
		ThinkingText:  thinking,
		Timestamp:     g.timestamp,
		HasThinking:   thinking != "",
		HasToolUse:    len(g.calls) > 0,
		ContentLength: len(content),
		ToolCalls:     g.calls,
		ToolResults:   g.results,
		Model:         g.model,
	}
}

// deltaConversationFromItems normalizes a persisted Delta transcript replay.
// Only conversation records become messages: notices, external-edit markers,
// compaction markers, and shell transcripts are not agent conversation content
// and end the current assistant group instead.
func deltaConversationFromItems(items []deltaWatchItem) deltaConversation {
	var (
		conversation deltaConversation
		group        *deltaAssistantGroup
	)
	flush := func() {
		if group == nil {
			return
		}
		if message := group.message(); message.Content != "" ||
			message.ThinkingText != "" || len(message.ToolCalls) > 0 {
			conversation.Messages = append(conversation.Messages, message)
		}
		group = nil
	}
	for _, item := range items {
		timestamp := deltaItemTime(item)
		if !timestamp.IsZero() {
			if conversation.StartedAt.IsZero() {
				conversation.StartedAt = timestamp
			}
			if timestamp.After(conversation.EndedAt) {
				conversation.EndedAt = timestamp
			}
		}
		switch item.Kind {
		case "user_message":
			text := deltaItemText(item)
			if strings.TrimSpace(text) == "" {
				continue
			}
			flush()
			conversation.Messages = append(conversation.Messages, ParsedMessage{
				Role:          RoleUser,
				Content:       text,
				Timestamp:     timestamp,
				ContentLength: len(text),
			})
			conversation.UserMessages++
			if conversation.FirstMessage == "" {
				conversation.FirstMessage = truncate(
					strings.ReplaceAll(text, "\n", " "), 300,
				)
			}
		case "agent_message", "agent_thought", "tool_call":
			author := strings.TrimSpace(item.Author.Name)
			turnID := strings.TrimSpace(item.TurnID)
			if group != nil && (group.author != author ||
				(group.turnID != "" && turnID != "" && group.turnID != turnID)) {
				flush()
			}
			if group == nil {
				group = &deltaAssistantGroup{author: author, turnID: turnID}
			}
			group.add(item)
		case "cross_agent_message":
			text := deltaCrossAgentText(item)
			if strings.TrimSpace(text) == "" {
				continue
			}
			flush()
			conversation.Messages = append(conversation.Messages, ParsedMessage{
				Role:          RoleSystem,
				Content:       text,
				IsSystem:      true,
				Timestamp:     timestamp,
				ContentLength: len(text),
			})
		default:
			flush()
		}
	}
	flush()
	for i := range conversation.Messages {
		conversation.Messages[i].Ordinal = i
		if conversation.Messages[i].Timestamp.IsZero() {
			conversation.Messages[i].Timestamp = conversation.StartedAt
		}
	}
	return conversation
}

// deltaItemTime converts an epoch-millisecond item timestamp into UTC time.
func deltaItemTime(item deltaWatchItem) time.Time {
	if item.CreatedAt <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(item.CreatedAt).UTC()
}

// deltaItemText decodes the text payload shared by message and thought items.
func deltaItemText(item deltaWatchItem) string {
	var content deltaWatchText
	if err := json.Unmarshal(item.Content, &content); err != nil {
		return ""
	}
	return content.Text
}

// deltaCrossAgentText decodes an agent-to-agent message; the sender is kept in
// the text when Delta did not already quote it there.
func deltaCrossAgentText(item deltaWatchItem) string {
	var content deltaWatchAgentMessage
	if err := json.Unmarshal(item.Content, &content); err != nil {
		return ""
	}
	if content.Text != "" {
		return content.Text
	}
	return content.Sender
}

// deltaToolCallFromItem converts one tool-call record into its normalized call
// and, when the record carries an output, the matching tool result.
func deltaToolCallFromItem(item deltaWatchItem) (ParsedToolCall, *ParsedToolResult, bool) {
	var tool deltaWatchToolCall
	if err := json.Unmarshal(item.Content, &tool); err != nil {
		return ParsedToolCall{}, nil, false
	}
	useID := tool.ToolCallID
	if useID == "" {
		useID = item.ID
	}
	if tool.Name == "" && useID == "" {
		return ParsedToolCall{}, nil, false
	}
	call := ParsedToolCall{
		ToolUseID: useID,
		ToolName:  tool.Name,
		Category:  NormalizeToolCategory(tool.Name),
		InputJSON: deltaRawJSON(tool.RawInput),
	}
	if tool.Name == "spawn_subthread" {
		// The spawn tool's output names the new thread, which is the
		// authoritative parent link for the subagent that thread becomes.
		if childID := deltaSpawnedThreadID(tool); childID != "" {
			call.SubagentSessionID = deltaSessionID(childID)
		}
	}
	if deltaToolWritesFile(tool.Kind) {
		for _, location := range tool.Locations {
			if location.Path != "" {
				call.FilePath = location.Path
				break
			}
		}
	}
	output := deltaToolOutput(tool)
	if output == "" {
		return call, nil, true
	}
	quoted, err := json.Marshal(output)
	if err != nil {
		return call, nil, true
	}
	return call, &ParsedToolResult{
		ToolUseID:     useID,
		ContentRaw:    string(quoted),
		ContentLength: len(output),
	}, true
}

// deltaToolWritesFile reports whether a tool call's location is a file the call
// changed rather than one it read.
func deltaToolWritesFile(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "edit", "write", "create", "patch", "delete":
		return true
	default:
		return false
	}
}

// deltaSpawnedThreadID recovers the child thread ID from a spawn_subthread
// tool record. The CLI persists the spawn result as a JSON object with a
// thread_id field, either as the raw output value or as its text projection.
func deltaSpawnedThreadID(tool deltaWatchToolCall) string {
	for _, candidate := range []string{
		string(tool.RawOutput), deltaToolContentText(tool),
	} {
		if id := deltaThreadIDFromOutput(candidate); id != "" {
			return id
		}
	}
	return ""
}

func deltaThreadIDFromOutput(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return ""
	}
	var quoted string
	if err := json.Unmarshal([]byte(raw), &quoted); err == nil {
		raw = strings.TrimSpace(quoted)
	}
	var payload struct {
		ThreadID string `json:"thread_id"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return ""
	}
	if !IsValidSessionID(payload.ThreadID) {
		return ""
	}
	return payload.ThreadID
}

// deltaToolOutput returns the tool call's result text: the raw output value
// when present (already a string for text tools, JSON for structured tools),
// otherwise the joined content blocks.
func deltaToolOutput(tool deltaWatchToolCall) string {
	raw := strings.TrimSpace(string(tool.RawOutput))
	if raw != "" && raw != "null" {
		var text string
		if err := json.Unmarshal([]byte(raw), &text); err == nil {
			return text
		}
		return raw
	}
	return deltaToolContentText(tool)
}

func deltaToolContentText(tool deltaWatchToolCall) string {
	var parts []string
	for _, block := range tool.Content {
		if block.Content.Text != "" {
			parts = append(parts, block.Content.Text)
		}
	}
	return strings.Join(parts, "")
}

// deltaRawJSON returns a JSON value as text, dropping absent values.
func deltaRawJSON(value jsontext.Value) string {
	raw := strings.TrimSpace(string(value))
	if raw == "" || raw == "null" {
		return ""
	}
	return raw
}

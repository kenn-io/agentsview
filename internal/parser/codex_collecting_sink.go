package parser

import (
	"context"
	"encoding/json/v2"
	"sort"

	"github.com/tidwall/gjson"
)

// CodexCollectingSink is the in-memory CodexSessionSink implementation
// that reproduces the pre-streaming decoder behavior byte for byte: all
// messages stay in a slice, call ids index into it, and deferred updates
// accumulate in memory. It exists so the slice-based parser remains
// available to tests and other providers while the streaming sink lands.
type CodexCollectingSink struct {
	messages             []ParsedMessage
	callRefs             map[string]codexToolCallRef
	callRefsByPosition   map[ParsedToolCallPosition]codexToolCallRef
	toolCallUpdates      []ParsedToolCallUpdate
	orphanNotificationIx map[string]int
	nextOrdinal          int
}

func NewCodexCollectingSink(startOrdinal int) *CodexCollectingSink {
	return &CodexCollectingSink{
		callRefs:             make(map[string]codexToolCallRef),
		callRefsByPosition:   make(map[ParsedToolCallPosition]codexToolCallRef),
		orphanNotificationIx: make(map[string]int),
		nextOrdinal:          startOrdinal,
	}
}

func (s *CodexCollectingSink) AppendMessage(m ParsedMessage) int {
	m.Ordinal = s.nextOrdinal
	s.nextOrdinal++
	s.messages = append(s.messages, m)
	for callIdx := range m.ToolCalls {
		callID := m.ToolCalls[callIdx].ToolUseID
		if callID == "" {
			continue
		}
		ref := codexToolCallRef{
			messageIndex: len(s.messages) - 1,
			callIndex:    callIdx,
		}
		s.callRefs[callID] = ref
		s.callRefsByPosition[ParsedToolCallPosition{
			MessageOrdinal: m.Ordinal,
			CallIndex:      callIdx,
		}] = ref
	}
	return m.Ordinal
}

func (s *CodexCollectingSink) ReserveOrdinal() int {
	ord := s.nextOrdinal
	s.nextOrdinal++
	return ord
}

func (s *CodexCollectingSink) InsertMessage(m ParsedMessage) int {
	idx := len(s.messages)
	for i, existing := range s.messages {
		if existing.Ordinal > m.Ordinal ||
			(existing.Ordinal == m.Ordinal &&
				!m.Timestamp.IsZero() &&
				(existing.Timestamp.IsZero() ||
					m.Timestamp.Before(existing.Timestamp))) {
			idx = i
			break
		}
	}
	s.messages = append(s.messages, ParsedMessage{})
	copy(s.messages[idx+1:], s.messages[idx:])
	s.messages[idx] = m
	for callID, ref := range s.callRefs {
		if ref.messageIndex >= idx {
			ref.messageIndex++
			s.callRefs[callID] = ref
		}
	}
	for position, ref := range s.callRefsByPosition {
		if ref.messageIndex >= idx {
			ref.messageIndex++
			s.callRefsByPosition[position] = ref
		}
	}
	return idx
}

func (s *CodexCollectingSink) AppendToolResultEvent(ctx context.Context,
	callID string, target *ParsedToolCallPosition, ev ParsedToolResultEvent,
) {
	s.appendToolResultEvent(callID, target, ev, false)
}

// AppendUniqueToolResultEvent accepts an event whose uniqueness the caller
// already established against the original content before replacing it with a
// placeholder. It avoids scanning placeholders that cannot prove raw equality.
func (s *CodexCollectingSink) AppendUniqueToolResultEvent(
	callID string, target *ParsedToolCallPosition, ev ParsedToolResultEvent,
) {
	s.appendToolResultEvent(callID, target, ev, true)
}

func (s *CodexCollectingSink) appendToolResultEvent(
	callID string, target *ParsedToolCallPosition, ev ParsedToolResultEvent,
	unique bool,
) {
	if callID == "" {
		return
	}
	ref, ok := s.callRef(callID, target)
	if !ok {
		s.appendToolCallUpdate(callID, target, ev)
		return
	}
	if ref.messageIndex < 0 || ref.messageIndex >= len(s.messages) ||
		ref.callIndex < 0 ||
		ref.callIndex >= len(s.messages[ref.messageIndex].ToolCalls) {
		return
	}
	tc := &s.messages[ref.messageIndex].ToolCalls[ref.callIndex]
	if ev.ToolUseID == "" {
		ev.ToolUseID = tc.ToolUseID
	}
	if ev.SubagentSessionID == "" && ev.AgentID != "" {
		ev.SubagentSessionID = codexSubagentSessionID(ev.AgentID)
	}
	if !unique && hasEquivalentCallResultEvent(tc.ResultEvents, ev) {
		return
	}
	tc.ResultEvents = append(tc.ResultEvents, ev)
}

// ToolCallWithPosition returns the mutable tool call and its stable
// ParsedToolCallPosition for callID/target when present in this sink's
// collected messages.
func (s *CodexCollectingSink) ToolCallWithPosition(
	callID string, target *ParsedToolCallPosition,
) (*ParsedToolCall, ParsedToolCallPosition, bool) {
	if callID == "" {
		return nil, ParsedToolCallPosition{}, false
	}
	ref, ok := s.callRef(callID, target)
	if !ok || ref.messageIndex < 0 || ref.messageIndex >= len(s.messages) ||
		ref.callIndex < 0 || ref.callIndex >= len(s.messages[ref.messageIndex].ToolCalls) {
		return nil, ParsedToolCallPosition{}, false
	}
	msg := &s.messages[ref.messageIndex]
	return &msg.ToolCalls[ref.callIndex], ParsedToolCallPosition{
		MessageOrdinal: msg.Ordinal,
		CallIndex:      ref.callIndex,
	}, true
}

// ToolCallAtPosition returns the mutable tool call at pos when present in
// this sink's collected messages, or nil otherwise.
func (s *CodexCollectingSink) ToolCallAtPosition(pos ParsedToolCallPosition) *ParsedToolCall {
	if ref, ok := s.callRefsByPosition[pos]; ok {
		if ref.messageIndex >= 0 && ref.messageIndex < len(s.messages) &&
			ref.callIndex >= 0 && ref.callIndex < len(s.messages[ref.messageIndex].ToolCalls) {
			return &s.messages[ref.messageIndex].ToolCalls[ref.callIndex]
		}
	}
	return nil
}

func (s *CodexCollectingSink) callRef(
	callID string, target *ParsedToolCallPosition,
) (codexToolCallRef, bool) {
	if target == nil {
		ref, ok := s.callRefs[callID]
		return ref, ok
	}
	ref, ok := s.callRefsByPosition[*target]
	if !ok || ref.messageIndex < 0 || ref.messageIndex >= len(s.messages) ||
		ref.callIndex < 0 || ref.callIndex >= len(s.messages[ref.messageIndex].ToolCalls) {
		return codexToolCallRef{}, false
	}
	if s.messages[ref.messageIndex].ToolCalls[ref.callIndex].ToolUseID != callID {
		return codexToolCallRef{}, false
	}
	return ref, true
}

func (s *CodexCollectingSink) appendToolCallUpdate(
	callID string, target *ParsedToolCallPosition, ev ParsedToolResultEvent,
) {
	if ev.ToolUseID == "" {
		ev.ToolUseID = callID
	}
	for i := range s.toolCallUpdates {
		update := &s.toolCallUpdates[i]
		if update.ToolUseID != callID ||
			!sameParsedToolCallTarget(update, target) {
			continue
		}
		if hasEquivalentCallResultEvent(update.ResultEvents, ev) {
			return
		}
		update.ResultEvents = append(update.ResultEvents, ev)
		return
	}
	update := ParsedToolCallUpdate{
		ToolUseID:    callID,
		ResultEvents: []ParsedToolResultEvent{ev},
	}
	if target != nil {
		update.MessageOrdinal = target.MessageOrdinal
		update.CallIndex = target.CallIndex
		update.TargetKnown = true
	}
	s.toolCallUpdates = append(s.toolCallUpdates, update)
}

func sameParsedToolCallTarget(
	update *ParsedToolCallUpdate, target *ParsedToolCallPosition,
) bool {
	if target == nil {
		return !update.TargetKnown
	}
	return update.TargetKnown &&
		update.MessageOrdinal == target.MessageOrdinal &&
		update.CallIndex == target.CallIndex
}

func (s *CodexCollectingSink) SetCallSubagentSessionID(
	callID string, target *ParsedToolCallPosition, sessionID string,
) {
	if callID == "" || sessionID == "" {
		return
	}
	ref, ok := s.callRef(callID, target)
	if !ok || ref.messageIndex < 0 || ref.messageIndex >= len(s.messages) ||
		ref.callIndex < 0 ||
		ref.callIndex >= len(s.messages[ref.messageIndex].ToolCalls) {
		return
	}
	s.messages[ref.messageIndex].ToolCalls[ref.callIndex].
		SubagentSessionID = sessionID
}

// ApplyTokenUsageToLastAssistant applies normalized token usage to the
// last assistant message without usage, scanning back to the current
// turn's user boundary. Returns false when no target exists.
//
// System rows such as compaction boundaries are skipped. A reasoning row is
// a target only while it is the newest assistant row: Codex writes reasoning
// before the message or call of the same response, which then takes the
// usage, so an older reasoning row never absorbs a later call's usage. A
// response that produced only reasoning keeps its usage on that row.
// IncrementalInfo.PendingUsageOrdinal applies the same rule to the
// committed prefix.
func (s *CodexCollectingSink) ApplyTokenUsageToLastAssistant(
	raw string,
) bool {
	newerResponse := false
	for i := len(s.messages) - 1; i >= 0; i-- {
		msg := &s.messages[i]
		if msg.Role == RoleUser {
			break
		}
		if msg.Role != RoleAssistant || msg.IsSystem {
			continue
		}
		if msg.TokenUsage == nil && (!newerResponse || !codexReasoningOnly(msg)) {
			applyCodexTokenUsage(msg, raw)
			return true
		}
		newerResponse = true
	}
	return false
}

// codexReasoningOnly reports a thinking row written for a reasoning item.
func codexReasoningOnly(msg *ParsedMessage) bool {
	return msg.HasThinking && !msg.HasToolUse
}

func (s *CodexCollectingSink) InsertOrphanMessage(
	key string, m ParsedMessage,
) bool {
	if _, ok := s.orphanNotificationIx[key]; ok {
		return false
	}
	s.orphanNotificationIx[key] = s.InsertMessage(m)
	return true
}

func (s *CodexCollectingSink) Finalize() {
	sort.SliceStable(s.messages, func(i, j int) bool {
		if s.messages[i].Ordinal == s.messages[j].Ordinal {
			return i < j
		}
		return s.messages[i].Ordinal < s.messages[j].Ordinal
	})
	for i := range s.messages {
		s.messages[i].Ordinal = i
	}
}

func (s *CodexCollectingSink) Messages() []ParsedMessage {
	return s.messages
}

func (s *CodexCollectingSink) ToolCallUpdates() []ParsedToolCallUpdate {
	return s.toolCallUpdates
}

// hasEquivalentCallResultEvent reports whether events already contains a
// result equivalent to candidate: same agent, status, and content.
func hasEquivalentCallResultEvent(
	events []ParsedToolResultEvent, candidate ParsedToolResultEvent,
) bool {
	for _, existing := range events {
		if existing.AgentID == candidate.AgentID &&
			existing.Status == candidate.Status &&
			existing.Content == candidate.Content {
			return true
		}
	}
	return false
}

// applyCodexTokenUsage normalizes Codex token usage fields into the
// Anthropic-style shape expected by the usage and cost queries. Codex
// reports input_tokens as the full input count, with both cached reads and
// cache writes included (codex-rs/protocol/src/protocol.rs TokenUsage),
// while the downstream cost formula treats input_tokens as the uncached
// remainder and bills cache reads and writes separately. Subtracting both
// here prevents billing them at the full input rate.
//
//	input_tokens - cached_input_tokens - cache_write_input_tokens -> input_tokens
//	output_tokens            -> output_tokens
//	cached_input_tokens      -> cache_read_input_tokens
//	cache_write_input_tokens -> cache_creation_input_tokens (omitted when 0)
func applyCodexTokenUsage(msg *ParsedMessage, raw string) {
	usage := gjson.Parse(raw)
	totalInput := int(usage.Get("input_tokens").Int())
	cached := int(usage.Get("cached_input_tokens").Int())
	output := int(usage.Get("output_tokens").Int())

	uncached := max(totalInput-cached, 0)
	cacheWrite := min(max(int(usage.Get("cache_write_input_tokens").Int()), 0), uncached)
	uncached -= cacheWrite

	normalized := map[string]int{
		"input_tokens":            uncached,
		"output_tokens":           output,
		"cache_read_input_tokens": cached,
	}
	// Writes sit inside Codex's input count; zero keeps older rows byte-identical.
	if cacheWrite > 0 {
		normalized["cache_creation_input_tokens"] = cacheWrite
	}
	j, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return
	}
	msg.TokenUsage = j
	msg.OutputTokens = output
	msg.HasOutputTokens = output > 0
	msg.ContextTokens = uncached + cacheWrite + cached
	msg.HasContextTokens = totalInput > 0 || cached > 0
}

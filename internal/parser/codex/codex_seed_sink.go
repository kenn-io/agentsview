package codex

import (
	"context"
	"slices"

	"go.kenn.io/agentsview/internal/parser"
)

// codexSeedSink assigns message ordinals while discarding normalized content.
// Prefix reconstruction uses it to recover occurrence-qualified pending-call
// coordinates without retaining the transcript in memory.
type codexSeedSink struct {
	nextOrdinal    int
	hadReservation bool
	// turnAssistants holds the non-system assistant messages since the last
	// user message, oldest first. It lets ApplyTokenUsageToLastAssistant
	// answer as CodexCollectingSink does, so a usage-only row takes the same
	// ordinal in the prefix scan as in a full parse.
	turnAssistants []codexSeedAssistant
}

// codexSeedAssistant is what the usage attach rule reads from a message.
type codexSeedAssistant struct {
	ordinal       int
	hasUsage      bool
	reasoningOnly bool
}

func newCodexSeedSink() *codexSeedSink {
	return &codexSeedSink{}
}

func (s *codexSeedSink) NextOrdinal() int { return s.nextOrdinal }
func (*codexSeedSink) WithdrawFrom(int)   {}

func (s *codexSeedSink) AppendMessage(m parser.ParsedMessage) int {
	ordinal := s.nextOrdinal
	s.nextOrdinal++
	switch {
	case m.Role == parser.RoleUser:
		s.turnAssistants = s.turnAssistants[:0]
	case m.Role == parser.RoleAssistant && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeCodexPatchEvent:
		s.turnAssistants = append(s.turnAssistants, codexSeedAssistant{
			ordinal:       ordinal,
			hasUsage:      m.TokenUsage != nil,
			reasoningOnly: codexReasoningOnly(&m),
		})
	}
	return ordinal
}

func (s *codexSeedSink) ReserveOrdinal() int {
	ordinal := s.nextOrdinal
	s.nextOrdinal++
	s.hadReservation = true
	return ordinal
}

// InsertMessage places m at its reserved ordinal. A user message there is a
// turn boundary for every earlier assistant message, as in
// CodexCollectingSink.
func (s *codexSeedSink) InsertMessage(m parser.ParsedMessage) int {
	if m.Role == parser.RoleUser {
		s.turnAssistants = slices.DeleteFunc(s.turnAssistants, func(a codexSeedAssistant) bool {
			return a.ordinal < m.Ordinal
		})
	}
	return 0
}

func (*codexSeedSink) AppendToolResultEvent(context.Context,
	string, *parser.ParsedToolCallPosition, parser.ParsedToolResultEvent,
) {
}

func (*codexSeedSink) SetCallSubagentSessionID(string, *parser.ParsedToolCallPosition, string) {}

// ApplyTokenUsageToLastAssistant applies CodexCollectingSink's attach rule
// to the recorded messages: the newest message without usage takes it, but a
// reasoning row only while no newer response has passed it.
func (s *codexSeedSink) ApplyTokenUsageToLastAssistant(string) (bool, bool) {
	newerResponse := false
	for i := len(s.turnAssistants) - 1; i >= 0; i-- {
		a := &s.turnAssistants[i]
		if !a.hasUsage && (!newerResponse || !a.reasoningOnly) {
			a.hasUsage = true
			return true, true
		}
		newerResponse = true
	}
	return false, newerResponse
}

func (s *codexSeedSink) InsertOrphanMessage(_ string, m parser.ParsedMessage) bool {
	s.InsertMessage(m)
	return true
}

func (*codexSeedSink) Finalize() {}

func (*codexSeedSink) Messages() []parser.ParsedMessage { return nil }

func (*codexSeedSink) ToolCallUpdates() []parser.ParsedToolCallUpdate { return nil }

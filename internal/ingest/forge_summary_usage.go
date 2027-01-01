package ingest

import (
	"fmt"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// forgeSummaryUsage returns the usage of each compaction summary as a session
// total. Forge moves the usage of the messages it removes to the summary, which
// has no model, so the summary row itself is not counted. It adds up many
// requests, so the price for long prompts and the token limit of one request do
// not apply.
//
// The model is that of the next reply, or else of the one before. If the removed
// replies used several models, their tokens all count for that one.
func forgeSummaryUsage(messages []db.Message) []parser.ParsedUsageEvent {
	isReply := func(m db.Message) bool { return m.Role == "assistant" && m.Model != "" }
	var events []parser.ParsedUsageEvent
	summaries := 0
	previous := ""
	for i, m := range messages {
		if isReply(m) {
			previous = m.Model
		}
		if !m.IsCompactBoundary {
			continue
		}
		summaries++
		model := previous
		if at := slices.IndexFunc(messages[i:], isReply); at >= 0 {
			model = messages[i+at].Model
		}
		usage := usagefacts.ParseUncappedTokenUsage(string(m.TokenUsage))
		if model == "" || m.Model != "" || usage.InputTokens+usage.OutputTokens+usage.CacheReadTokens == 0 {
			continue
		}
		events = append(events, parser.ParsedUsageEvent{
			SessionID: m.SessionID, Source: "session", Model: model,
			InputTokens:          int(usage.InputTokens),
			OutputTokens:         int(usage.OutputTokens),
			CacheReadInputTokens: int(usage.CacheReadTokens),
			OccurredAt:           m.Timestamp,
			DedupKey:             fmt.Sprintf("forge:summary:%d", summaries),
		})
	}
	return events
}

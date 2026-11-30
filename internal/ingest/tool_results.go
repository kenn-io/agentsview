package ingest

import (
	"context"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// PairAndFilterContext attaches result carriers to calls and removes empty
// carrier messages without renumbering the remaining transcript.
func PairAndFilterContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
) ([]db.Message, error) {
	var skillCache parser.SkillResultCache
	if err := pairToolResultsContext(ctx, messages, blocked, &skillCache); err != nil {
		return nil, err
	}
	if err := pairToolResultEventSummariesContext(
		ctx, messages, blocked, &skillCache,
	); err != nil {
		return nil, err
	}
	// Backfill any remaining SKILL.md read calls in this session whose
	// concrete path was resolved by a later call's tool result (for example,
	// a grep or offset Read before a full cat/Read of the same Nix path).
	if skillCache.Len() > 0 {
		backfillSkillNamesFromCache(messages, &skillCache)
	}
	filtered := messages[:0]
	for _, message := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if message.Role == "user" && len(message.ToolResults) > 0 &&
			strings.TrimSpace(message.Content) == "" {
			continue
		}
		filtered = append(filtered, message)
	}
	return filtered, ctx.Err()
}

// PairToolResultsContext attaches transient result carriers by tool-use ID.
func PairToolResultsContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
) error {
	var skillCache parser.SkillResultCache
	return pairToolResultsContext(ctx, messages, blocked, &skillCache)
}

func pairToolResultsContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
	skillCache *parser.SkillResultCache,
) error {
	calls := make(map[string]*db.ToolCall)
	for i := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if call.ToolUseID != "" {
				calls[call.ToolUseID] = call
			}
		}
	}
	for _, message := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, result := range message.ToolResults {
			call, ok := calls[result.ToolUseID]
			if !ok {
				continue
			}
			wantSkillFallback := call.SkillName == "" &&
				!parser.IsSkillToolResultErrorStatus(result.Status) &&
				strings.Contains(call.InputJSON, "SKILL.md")
			needDecode := result.Source != "" || !blocked[call.Category] || wantSkillFallback
			decoded := ""
			if needDecode {
				decoded = parser.DecodeContent(result.ContentRaw)
			}
			if result.Source != "" {
				event := db.ToolResultEvent{
					ToolUseID: result.ToolUseID, Source: result.Source,
					Status: result.Status, Content: decoded,
					Timestamp: message.Timestamp, EventIndex: len(call.ResultEvents),
				}
				event.ContentLength = db.ResolveResultContentLength(event.Content, result.ContentLength)
				db.PrepareToolResultEvent(&event)
				call.ResultEvents = append(call.ResultEvents, event)
			}
			if wantSkillFallback && decoded != "" {
				if name := skillCache.ResolveToolCall(call.ToolName, call.InputJSON, decoded); name != "" {
					call.SkillName = name
				}
			}
			call.ResultContentLength = result.ContentLength
			if !blocked[call.Category] {
				call.ResultContent = decoded
				call.ResultContentLength = db.ResolveResultContentLength(
					call.ResultContent, result.ContentLength,
				)
			}
		}
	}
	return ctx.Err()
}

// PairToolResultEventSummariesContext derives the canonical call summary from
// structured result events.
func PairToolResultEventSummariesContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
) error {
	var skillCache parser.SkillResultCache
	return pairToolResultEventSummariesContext(ctx, messages, blocked, &skillCache)
}

func pairToolResultEventSummariesContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
	skillCache *parser.SkillResultCache,
) error {
	for i := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		for j := range messages[i].ToolCalls {
			if err := pairToolCallResultSummaryContext(
				ctx, &messages[i].ToolCalls[j], blocked, skillCache,
			); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// pairToolCallResultSummaryContext derives one call's summary from its
// structured result events, clearing the content of a blocked category.
func pairToolCallResultSummaryContext(
	ctx context.Context, call *db.ToolCall, blocked map[string]bool,
	skillCache *parser.SkillResultCache,
) error {
	if len(call.ResultEvents) == 0 {
		return nil
	}
	summary, err := SummarizeToolResultEventsContext(ctx, call.ResultEvents)
	if err != nil {
		return err
	}
	if call.SkillName == "" && summary != "" &&
		strings.Contains(call.InputJSON, "SKILL.md") &&
		!latestToolResultEventErrored(call.ResultEvents) {
		if name := skillCache.ResolveToolCall(call.ToolName, call.InputJSON, summary); name != "" {
			call.SkillName = name
		}
	}
	call.ResultContentLength = len(summary)
	if blocked[call.Category] {
		call.ResultContent = ""
		for k := range call.ResultEvents {
			call.ResultEvents[k].Content = ""
		}
		return nil
	}
	call.ResultContent = summary
	return nil
}

func backfillSkillNamesFromCache(messages []db.Message, skillCache *parser.SkillResultCache) {
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if call.SkillName != "" {
				continue
			}
			if name := skillCache.LookupForToolCall(call.ToolName, call.InputJSON); name != "" {
				call.SkillName = name
			}
		}
	}
}

func latestToolResultEventErrored(events []db.ToolResultEvent) bool {
	for _, ev := range slices.Backward(events) {
		if ev.SummaryParticipates != nil && !*ev.SummaryParticipates {
			continue
		}
		if strings.TrimSpace(ev.Content) == "" && ev.Status == "" {
			continue
		}
		return parser.IsSkillToolResultErrorStatus(ev.Status)
	}
	return false
}

// SummarizeToolResultEventsContext returns the latest content per agent
// while preserving first-seen agent order and the last anonymous update.
func SummarizeToolResultEventsContext(
	ctx context.Context, events []db.ToolResultEvent,
) (string, error) {
	if len(events) == 0 {
		return "", ctx.Err()
	}
	type agentSummary struct {
		content string
	}
	latestByAgent := make(map[string]agentSummary)
	orderedAgents := make([]string, 0, len(events))
	lastAnonymous := ""
	hasAnonymous := false
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if event.SummaryParticipates != nil {
			if !*event.SummaryParticipates {
				continue
			}
		} else if strings.TrimSpace(event.Content) == "" {
			continue
		}
		agentID := strings.TrimSpace(event.AgentID)
		if agentID == "" {
			hasAnonymous = true
			lastAnonymous = event.Content
			continue
		}
		if _, exists := latestByAgent[agentID]; !exists {
			orderedAgents = append(orderedAgents, agentID)
		}
		latestByAgent[agentID] = agentSummary{content: event.Content}
	}
	var summary string
	switch {
	case len(latestByAgent) == 1:
		summary = latestByAgent[orderedAgents[0]].content
		if hasAnonymous {
			summary += "\n\n" + lastAnonymous
		}
	case len(latestByAgent) == 0:
		summary = lastAnonymous
	default:
		parts := make([]string, 0, len(orderedAgents)+1)
		for _, agentID := range orderedAgents {
			parts = append(parts, agentID+":\n"+latestByAgent[agentID].content)
		}
		if hasAnonymous {
			parts = append(parts, lastAnonymous)
		}
		summary = strings.Join(parts, "\n\n")
	}
	return summary, ctx.Err()
}

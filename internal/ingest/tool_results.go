package ingest

import (
	"context"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

type finalSkillResult struct {
	content string
	errored bool
}

// PairAndFilterContext attaches result carriers to calls and removes empty
// carrier messages without renumbering the remaining transcript.
func PairAndFilterContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
) ([]db.Message, error) {
	return pairAndFilterWithOptions(ctx, messages, blocked, true, "")
}

func pairAndFilterWithOptions(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
	skillFallback bool, sessionCwd string,
) ([]db.Message, error) {
	var finalResults map[*db.ToolCall]finalSkillResult
	if err := pairToolResultsContext(ctx, messages, blocked, skillFallback, &finalResults); err != nil {
		return nil, err
	}
	if err := pairToolResultEventSummariesContext(
		ctx, messages, blocked, skillFallback, &finalResults,
	); err != nil {
		return nil, err
	}
	if skillFallback && len(finalResults) > 0 {
		resolveAndBackfillSkillFallbacks(messages, finalResults, sessionCwd)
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
	var finalResults map[*db.ToolCall]finalSkillResult
	if err := pairToolResultsContext(ctx, messages, blocked, true, &finalResults); err != nil {
		return err
	}
	if len(finalResults) > 0 {
		resolveAndBackfillSkillFallbacks(messages, finalResults, "")
	}
	return nil
}

func pairToolResultsContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
	skillFallback bool, finalResults *map[*db.ToolCall]finalSkillResult,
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
			wantSkillFallback := skillFallback && call.SkillName == "" &&
				strings.Contains(call.InputJSON, "SKILL.md")
			isErr := parser.IsSkillToolResultErrorStatus(result.Status)
			needDecode := result.Source != "" || !blocked[call.Category] || (wantSkillFallback && !isErr)
			var decoded string
			if needDecode {
				decoded = result.DecodedContent()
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
			if wantSkillFallback {
				if *finalResults == nil {
					*finalResults = make(map[*db.ToolCall]finalSkillResult)
				}
				(*finalResults)[call] = finalSkillResult{
					content: decoded,
					errored: isErr,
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
	var finalResults map[*db.ToolCall]finalSkillResult
	if err := pairToolResultEventSummariesContext(ctx, messages, blocked, true, &finalResults); err != nil {
		return err
	}
	if len(finalResults) > 0 {
		resolveAndBackfillSkillFallbacks(messages, finalResults, "")
	}
	return nil
}

func pairToolResultEventSummariesContext(
	ctx context.Context, messages []db.Message, blocked map[string]bool,
	skillFallback bool, finalResults *map[*db.ToolCall]finalSkillResult,
) error {
	for i := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		for j := range messages[i].ToolCalls {
			if err := pairToolCallResultSummaryContext(
				ctx, &messages[i].ToolCalls[j], blocked, skillFallback, finalResults,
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
	skillFallback bool, finalResults *map[*db.ToolCall]finalSkillResult,
) error {
	if len(call.ResultEvents) == 0 {
		return nil
	}
	summary, err := SummarizeToolResultEventsContext(ctx, call.ResultEvents)
	if err != nil {
		return err
	}
	if skillFallback && call.SkillName == "" && strings.Contains(call.InputJSON, "SKILL.md") {
		if *finalResults == nil {
			*finalResults = make(map[*db.ToolCall]finalSkillResult)
		}
		(*finalResults)[call] = finalSkillResult{
			content: summary,
			errored: latestToolResultEventErrored(call.ResultEvents),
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

// resolveAndBackfillSkillFallbacks resolves SKILL.md fallback names in
// transcript order from each call's final winning result, then backfills
// earlier or later partial reads of the same concrete path in the session.
func resolveAndBackfillSkillFallbacks(
	messages []db.Message, finalResults map[*db.ToolCall]finalSkillResult,
	sessionCwd string,
) {
	var skillCache parser.SkillResultCache
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if call.SkillName != "" {
				continue
			}
			res, ok := finalResults[call]
			if !ok || res.errored || res.content == "" {
				continue
			}
			if name, _ := skillCache.ResolveToolCallWithBase(
				call.ToolName, call.InputJSON, sessionCwd, res.content,
			); name != "" {
				call.SkillName = name
			}
		}
	}
	if skillCache.Len() > 0 {
		backfillSkillNamesFromCache(messages, &skillCache, sessionCwd)
	}
}

func backfillSkillNamesFromCache(
	messages []db.Message, skillCache *parser.SkillResultCache, sessionCwd string,
) {
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if call.SkillName != "" {
				continue
			}
			if name := skillCache.LookupForToolCallWithBase(call.ToolName, call.InputJSON, sessionCwd); name != "" {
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

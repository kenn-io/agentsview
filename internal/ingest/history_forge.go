package ingest

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// reconcileForgeArchive keeps the archived messages that a Forge compaction
// replaced with a summary. The summary in the source is the only evidence
// that allows this: without one, the source replaces the archive.
//
// Forge replaces everything from the first reply up to a kept tail, so
// earlier summaries stay in front of later ones. Its messages have no ID or
// time, so rows are matched by their stored text.
func reconcileForgeArchive(
	ctx context.Context, candidate Candidate, prior PriorSession,
	options ContentOptions, result HistoryResult,
) (HistoryResult, error) {
	fresh := candidate.Messages
	if !slices.ContainsFunc(fresh, isCompactBoundary) {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 {
		return result, ctx.Err()
	}
	usageOnly := options.ArchiveContent.UsageOnly()
	rest := slices.DeleteFunc(slices.Clone(prior.Messages), func(m db.Message) bool {
		if usageOnly {
			// Usage archives hold replies and content-free compaction
			// boundaries. Drop prompts from earlier full archives or
			// pre-boundary summaries so summaries come from the source again.
			return m.Role != "assistant" && !m.IsCompactBoundary
		}
		// Drop content-free non-assistant non-boundary rows left behind by an
		// earlier usage-only archive (for example, pre-boundary summaries).
		return m.Role != "assistant" && !m.IsCompactBoundary && m.Content == ""
	})

	merged := make([]db.Message, 0, len(rest)+len(fresh))
	var counted usagefacts.ParsedTokenUsage
	keep := func(rows []db.Message) {
		for _, m := range rows {
			if !m.IsCompactBoundary && len(m.TokenUsage) > 0 {
				usage := usagefacts.ParseTokenUsage(string(m.TokenUsage))
				counted.InputTokens += usage.InputTokens
				counted.OutputTokens += usage.OutputTokens
				counted.CacheReadTokens += usage.CacheReadTokens
			}
		}
		merged = append(merged, rows...)
	}
	summarize := func(m db.Message) error {
		m, err := uncountedForgeSummary(m, &counted)
		merged = append(merged, m)
		return err
	}

	// The archive already has everything in front of a summary it knows.
	next := 0
	for i := range fresh {
		if !fresh[i].IsCompactBoundary {
			continue
		}
		at := slices.IndexFunc(rest, func(m db.Message) bool {
			if m.Role == "assistant" {
				return false
			}
			if m.Content != "" {
				return m.Content == db.SanitizeUTF8(fresh[i].Content)
			}
			return m.IsCompactBoundary
		})
		if at < 0 {
			break
		}
		// When restoring a textless usage-only boundary into a text-bearing
		// archive, restore prompts Forge kept in front of this summary before
		// keeping the archived replies.
		if !usageOnly && rest[at].Content == "" && !slices.ContainsFunc(rest[:at], isForgeUserRow) {
			merged = append(merged, fresh[next:i]...)
		}
		keep(rest[:at])
		if err := summarize(fresh[i]); err != nil {
			return HistoryResult{}, err
		}
		rest, next = rest[at+1:], i+1
	}

	// Each new summary replaced archived rows up to the tail Forge kept.
	if last := lastCompactBoundary(fresh); last >= next {
		tail := fresh[last+1:]
		if !usageOnly {
			_, tail = db.ProjectSessionForStoragePolicy(candidate.Session, tail, options.ArchiveContent)
		}
		tailStart := forgeTailStart(rest, tail, usageOnly)
		evictedRest, keptTail := rest[:tailStart], rest[tailStart:]
		for ; next <= last; next++ {
			if err := ctx.Err(); err != nil {
				return HistoryResult{}, err
			}
			if !fresh[next].IsCompactBoundary {
				// Only prompts stand between the previous summary and the first
				// reply, and Forge keeps them.
				for at := 0; at < len(evictedRest) && evictedRest[at].Role != "assistant"; at++ {
					if sameForgeRow(evictedRest[at], fresh[next], usageOnly) {
						keep(evictedRest[:at])
						evictedRest = evictedRest[at+1:]
						break
					}
				}
				merged = append(merged, fresh[next])
				continue
			}
			evicted := len(evictedRest)
			if next < last {
				found := false
				if !fresh[next+1].IsCompactBoundary {
					if at := slices.IndexFunc(evictedRest, func(m db.Message) bool { return sameForgeRow(m, fresh[next+1], usageOnly) }); at >= 0 {
						evicted, found = at, true
					}
				}
				// Without a prompt separating a usageless summary from a later
				// summary (as in a usage-only archive), leave archived replies
				// for the later summary so this one does not clear its deductions.
				if !found && len(fresh[next].TokenUsage) == 0 {
					evicted = 0
				}
			}
			keep(evictedRest[:evicted])
			evictedRest = evictedRest[evicted:]
			if err := summarize(fresh[next]); err != nil {
				return HistoryResult{}, err
			}
		}
		rest = keptTail
	}
	merged = append(merged, mergeForgeTail(rest, fresh[next:], candidate.Session, options)...)

	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
		merged[i].SessionID = candidate.Session.ID
	}
	candidate.Messages = merged
	if usageOnly {
		// Usage archives omit prompts, so these counts are a lower bound.
		candidate.Session.MessageCount = max(prior.Session.MessageCount, candidate.Session.MessageCount, len(merged))
		candidate.Session.UserMessageCount = max(prior.Session.UserMessageCount, candidate.Session.UserMessageCount)
		candidate.Parsed.Session.CountsAuthoritative = true
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, usageOnly); err != nil {
		return HistoryResult{}, err
	}
	if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, merged); err != nil {
		return HistoryResult{}, err
	}
	return HistoryResult{Candidate: candidate, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
}

func isCompactBoundary(m db.Message) bool { return m.IsCompactBoundary }

func isForgeUserRow(m db.Message) bool { return m.Role == "user" }

func lastCompactBoundary(messages []db.Message) int {
	for i, m := range slices.Backward(messages) {
		if m.IsCompactBoundary {
			return i
		}
	}
	return -1
}

// forgeTailStart returns where the rows that Forge kept behind its last
// summary begin in the archive, or len(stored) when it kept none of them.
// It prefers a complete suffix match, and falls back to the longest matching
// prefix containing at least one assistant reply when a later tail reply was
// rewound between syncs.
func forgeTailStart(stored, tail []db.Message, usageOnly bool) int {
	if usageOnly || isUsageOnlyForgeRows(stored) {
		tail = slices.DeleteFunc(slices.Clone(tail), func(m db.Message) bool { return m.Role != "assistant" })
	}
	if len(tail) == 0 {
		return len(stored)
	}
	bestStart, bestMatched := len(stored), 0
	for start := range stored {
		if !sameForgeRow(stored[start], tail[0], usageOnly) {
			continue
		}
		at, replies := 0, 0
		complete := true
		for _, m := range stored[start:] {
			if at < len(tail) && sameForgeRow(m, tail[at], usageOnly) {
				if m.Role == "assistant" {
					replies++
				}
				at++
				continue
			}
			// Compacting also removes attachments, which Forge stores as
			// non-empty prompts, from the tail.
			if m.Role != "user" || m.IsCompactBoundary || m.Content == "" {
				complete = false
				break
			}
		}
		if complete {
			return start
		}
		if replies > 0 && at >= bestMatched {
			bestStart, bestMatched = start, at
		}
	}
	return bestStart
}

// mergeForgeTail keeps archived user attachments that compaction removed from
// the surviving tail while taking fresh content for every matched row.
// Unmatched user rows are flushed only before a later matched row so a rewound
// turn keeps earlier preserved attachments without resurrecting rewound prompts.
func mergeForgeTail(
	keptTail, freshTail []db.Message, session db.Session, options ContentOptions,
) []db.Message {
	if options.ArchiveContent.UsageOnly() || len(keptTail) == 0 || len(freshTail) == 0 || isUsageOnlyForgeRows(keptTail) {
		return freshTail
	}
	_, matchTail := db.ProjectSessionForStoragePolicy(session, freshTail, options.ArchiveContent)
	merged := make([]db.Message, 0, len(keptTail)+len(freshTail))
	var pending []db.Message
	at := 0
	for _, m := range keptTail {
		if at < len(matchTail) && sameForgeRow(m, matchTail[at], false) {
			merged = append(merged, pending...)
			pending = pending[:0]
			merged = append(merged, freshTail[at])
			at++
			continue
		}
		if m.Role != "user" || m.IsCompactBoundary || m.Content == "" {
			break
		}
		pending = append(pending, m)
	}
	if at == 0 {
		return freshTail
	}
	return append(merged, freshTail[at:]...)
}

// isTextlessForgeAssistant reports whether a stored assistant row has no text
// or non-subagent tool calls (as persisted under ArchiveContentUsage or for an
// empty-completion usage row).
func isTextlessForgeAssistant(m db.Message) bool {
	if m.Role != "assistant" || m.Content != "" || m.HasThinking {
		return false
	}
	for _, tc := range m.ToolCalls {
		if tc.Category != "Task" || tc.ToolName != "subagent" {
			return false
		}
	}
	return true
}

func isUsageOnlyForgeRows(rows []db.Message) bool {
	return len(rows) > 0 && !slices.ContainsFunc(rows, func(m db.Message) bool {
		return m.Role != "assistant" || !isTextlessForgeAssistant(m)
	})
}

// sameForgeRow reports whether a source row is the stored row. Forge copies
// the last replaced reasoning into the first reply it keeps, so reasoning is
// not compared.
func sameForgeRow(stored, fresh db.Message, usageOnly bool) bool {
	if stored.Role != fresh.Role || stored.IsCompactBoundary || fresh.IsCompactBoundary {
		return false
	}
	if usageOnly || isTextlessForgeAssistant(stored) {
		return sameForgeUsageRow(stored, fresh)
	}
	return forgeRowText(stored) == forgeRowText(fresh) &&
		slices.EqualFunc(stored.ToolCalls, fresh.ToolCalls, func(a, b db.ToolCall) bool { return a.ToolUseID == b.ToolUseID })
}

func sameForgeUsageRow(stored, fresh db.Message) bool {
	if stored.IsSystem != fresh.IsSystem ||
		db.SanitizeUTF8(stored.Model) != db.SanitizeUTF8(fresh.Model) ||
		db.ClampParsedTokens(stored.OutputTokens) != db.ClampParsedTokens(fresh.OutputTokens) {
		return false
	}
	if (stored.HasContextTokens || fresh.HasContextTokens) &&
		db.ClampParsedTokens(stored.ContextTokens) != db.ClampParsedTokens(fresh.ContextTokens) {
		return false
	}
	if len(stored.TokenUsage) > 0 || len(fresh.TokenUsage) > 0 {
		su := usagefacts.ParseTokenUsage(string(stored.TokenUsage))
		fu := usagefacts.ParseTokenUsage(string(fresh.TokenUsage))
		if su.InputTokens != fu.InputTokens ||
			su.OutputTokens != fu.OutputTokens ||
			su.CacheReadTokens != fu.CacheReadTokens {
			return false
		}
	}
	for _, sc := range stored.ToolCalls {
		if !slices.ContainsFunc(fresh.ToolCalls, func(fc db.ToolCall) bool { return fc.ToolUseID == sc.ToolUseID }) {
			return false
		}
	}
	return true
}

func forgeRowText(m db.Message) string {
	text := db.SanitizeUTF8(m.Content)
	if m.HasThinking {
		text = strings.TrimPrefix(text, "[Thinking]\n"+db.SanitizeUTF8(m.ThinkingText)+"\n[/Thinking]")
	}
	return strings.TrimSpace(text)
}

// uncountedForgeSummary leaves a summary only the tokens that no archived
// reply accounts for. Forge adds the usage of every message it replaces to
// the summary, including replies that were never synced.
func uncountedForgeSummary(m db.Message, counted *usagefacts.ParsedTokenUsage) (db.Message, error) {
	if len(m.TokenUsage) == 0 {
		*counted = usagefacts.ParsedTokenUsage{}
		return m, nil
	}
	usage := usagefacts.ParseUncappedTokenUsage(string(m.TokenUsage))
	remaining := func(total int64, counted *int64) int64 {
		used := min(total, *counted)
		*counted -= used
		return total - used
	}
	payload := map[string]int64{
		"input_tokens":            remaining(usage.InputTokens, &counted.InputTokens),
		"output_tokens":           remaining(usage.OutputTokens, &counted.OutputTokens),
		"cache_read_input_tokens": remaining(usage.CacheReadTokens, &counted.CacheReadTokens),
	}
	m.TokenUsage, m.OutputTokens = nil, int(payload["output_tokens"])
	m.HasOutputTokens = m.OutputTokens > 0
	if payload["input_tokens"]+payload["output_tokens"]+payload["cache_read_input_tokens"] == 0 {
		return m, nil
	}
	raw, err := json.Marshal(payload, json.Deterministic(true))
	m.TokenUsage = raw
	return m, err
}

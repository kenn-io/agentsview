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
	rest := prior.Messages
	if usageOnly {
		// Usage archives hold summaries without their text. Take them, and the
		// tokens that belong to them, from the source again.
		rest = slices.DeleteFunc(slices.Clone(rest), func(m db.Message) bool { return m.Role != "assistant" })
	}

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
			return m.Role != "assistant" && m.Content == db.SanitizeUTF8(fresh[i].Content)
		})
		if at < 0 {
			break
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
		rest = rest[:forgeTailStart(rest, tail, usageOnly)]
		for ; next <= last; next++ {
			if err := ctx.Err(); err != nil {
				return HistoryResult{}, err
			}
			if !fresh[next].IsCompactBoundary {
				// Only prompts stand between the previous summary and the first
				// reply, and Forge keeps them.
				for at := 0; at < len(rest) && rest[at].Role != "assistant"; at++ {
					if sameForgeRow(rest[at], fresh[next], usageOnly) {
						keep(rest[:at])
						rest = rest[at+1:]
						break
					}
				}
				merged = append(merged, fresh[next])
				continue
			}
			evicted := len(rest)
			if next < last && !fresh[next+1].IsCompactBoundary {
				if at := slices.IndexFunc(rest, func(m db.Message) bool { return sameForgeRow(m, fresh[next+1], usageOnly) }); at >= 0 {
					evicted = at
				}
			}
			keep(rest[:evicted])
			rest = rest[evicted:]
			if err := summarize(fresh[next]); err != nil {
				return HistoryResult{}, err
			}
		}
	}
	merged = append(merged, fresh[next:]...)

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
func forgeTailStart(stored, tail []db.Message, usageOnly bool) int {
	if usageOnly {
		tail = slices.DeleteFunc(slices.Clone(tail), func(m db.Message) bool { return m.Role != "assistant" })
	}
	for start := range stored {
		if len(tail) == 0 || !sameForgeRow(stored[start], tail[0], usageOnly) {
			continue
		}
		at := 0
		complete := !slices.ContainsFunc(stored[start:], func(m db.Message) bool {
			if at < len(tail) && sameForgeRow(m, tail[at], usageOnly) {
				at++
				return false
			}
			// Compacting also removes attachments, which Forge stores as
			// prompts, from the tail.
			return m.Role != "user"
		})
		if complete {
			return start
		}
	}
	return len(stored)
}

// sameForgeRow reports whether a source row is the stored row. Forge copies
// the last replaced reasoning into the first reply it keeps, so reasoning is
// not compared.
func sameForgeRow(stored, fresh db.Message, usageOnly bool) bool {
	if stored.Role != fresh.Role || stored.IsCompactBoundary || fresh.IsCompactBoundary {
		return false
	}
	if usageOnly {
		return stored.Model == fresh.Model && stored.OutputTokens == fresh.OutputTokens
	}
	return forgeRowText(stored) == forgeRowText(fresh) &&
		slices.EqualFunc(stored.ToolCalls, fresh.ToolCalls, func(a, b db.ToolCall) bool { return a.ToolUseID == b.ToolUseID })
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
	usage := usagefacts.ParseTokenUsage(string(m.TokenUsage))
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

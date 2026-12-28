package ingest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/deepseektui"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// maxCodeWhaleMovedFront is how many messages CodeWhale moves to the front of
// the copies it keeps.
const maxCodeWhaleMovedFront = 3

// reconcileCompactedArchive keeps the archived messages that an agent removed
// when it compacted a conversation. The summary in the source is the only
// evidence that allows this: without one, the source replaces the archive.
//
// The rule is that a new summary freezes the archive. Every message archived so
// far stays as it is, and the summary and the messages behind it follow. Later
// syncs replace only what follows the last summary. The agents save no message
// IDs, so a message that the agent kept can appear twice. It appears once when a
// whole run of messages is identical (see repeatedRun and unsyncedCopies).
//
// Forge keeps its earlier summaries, and the messages it kept follow the last
// one. CodeWhale has one summary, and the copies it kept stand in front of it.
func reconcileCompactedArchive(
	ctx context.Context, candidate Candidate, prior PriorSession,
	options ContentOptions, result HistoryResult, copiesInFront bool,
) (HistoryResult, error) {
	fresh := candidate.Messages
	last := lastCompactBoundary(fresh)
	if last < 0 {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	archived := prior.Messages
	if len(archived) == 0 {
		return result, ctx.Err()
	}
	usageOnly := options.ArchiveContent.UsageOnly()
	if usageOnly {
		// A usage archive holds replies and summaries. Leave out the prompts of
		// an earlier full archive.
		archived = slices.DeleteFunc(slices.Clone(archived), func(m db.Message) bool {
			return m.Role != "assistant" && !m.IsCompactBoundary
		})
	}

	history := newCompactionHistory(archived, fresh)
	var frozen, live []db.Message
	start := last
	if history.knows(last) {
		frozen, live = archived[:history.lastMark], fresh[last:]
	} else {
		// Compare what the archive would store, so that a changed content
		// policy does not make every message look new.
		stored := compactionKeys(candidate.Session, archived, options)
		source := compactionKeys(candidate.Session, fresh, options)
		kept := source[last+1:]
		if usageOnly {
			kept = slices.DeleteFunc(slices.Clone(kept), func(key string) bool { return !strings.HasPrefix(key, assistantKey) })
		}
		segment := history.lastMark + 1
		frozen = archived
		if copiesInFront {
			start = unsyncedCopies(stored, segment, source[:last])
		} else {
			start = min(last, history.firstNew(stored, source))
			frozen = archived[:len(archived)-repeatedRun(stored[segment:], kept)]
		}
		live = fresh[start:]
	}

	merged := make([]db.Message, 0, len(frozen)+len(live)+1)
	merged = append(merged, frozen...)
	// An archive from before summaries were recognized holds them as prompts.
	for i, m := range merged {
		if at := history.sourceSummary(m); at >= 0 && !m.IsCompactBoundary {
			merged[i] = fresh[at]
		}
	}
	if copiesInFront {
		merged = fillMissingToolResults(merged, fresh[:last])
	} else if first := slices.IndexFunc(fresh, isCompactBoundary); !usageOnly &&
		!slices.ContainsFunc(merged, func(m db.Message) bool { return m.Content != "" }) {
		// A usage archive has no prompts. Take those that the source still has.
		merged = slices.Concat(fresh[:first], merged)
		start = max(start, first)
		live = fresh[start:]
	}
	credit := history.credit(merged, fresh[:start])
	for _, m := range live {
		m, err := credit.uncounted(m)
		if err != nil {
			return HistoryResult{}, err
		}
		merged = append(merged, m)
	}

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
	if prior.Session.FirstMessage != nil {
		candidate.Session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, usageOnly); err != nil {
		return HistoryResult{}, err
	}
	if !copiesInFront { // CodeWhale records no usage per message.
		if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, merged); err != nil {
			return HistoryResult{}, err
		}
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

// compactionHistory relates the summaries in the archive to those in the source.
type compactionHistory struct {
	archived  []db.Message
	summaries []int // positions in the source
	texts     []string
	marks     int // summaries in the archive
	lastMark  int // position of the last one, or -1
}

func newCompactionHistory(archived, fresh []db.Message) *compactionHistory {
	h := &compactionHistory{archived: archived, lastMark: -1}
	for i, m := range fresh {
		if m.IsCompactBoundary {
			h.summaries = append(h.summaries, i)
			h.texts = append(h.texts, db.SanitizeUTF8(m.Content))
		}
	}
	for i, m := range archived {
		if h.isMark(m) {
			h.marks++
			h.lastMark = i
		}
	}
	return h
}

func (h *compactionHistory) isMark(m db.Message) bool {
	return m.IsCompactBoundary || h.sourceSummary(m) >= 0
}

// sourceSummary returns where the source has the summary that m holds, or -1.
func (h *compactionHistory) sourceSummary(m db.Message) int {
	if m.Role == "assistant" || m.Content == "" {
		return -1
	}
	text := strings.TrimSuffix(m.Content, "\n"+deepseektui.CodeWhaleCheckpointMark)
	if i := slices.Index(h.texts, text); i >= 0 {
		return h.summaries[i]
	}
	return -1
}

// latest returns which source summary is the last one in the archive, or -1. A
// usage archive stores no text, so there the position decides.
func (h *compactionHistory) latest() int {
	if h.lastMark < 0 {
		return -1
	}
	if h.archived[h.lastMark].Content == "" {
		return min(h.marks, len(h.summaries)) - 1
	}
	return slices.Index(h.summaries, h.sourceSummary(h.archived[h.lastMark]))
}

func (h *compactionHistory) knows(summary int) bool {
	latest := h.latest()
	return latest >= 0 && h.summaries[latest] == summary
}

// firstNew returns where the source goes on behind the archive's last summary, or
// from the start when the source does not have that summary. It skips the messages
// that both begin with there.
func (h *compactionHistory) firstNew(stored, source []string) int {
	start := 0
	if latest := h.latest(); latest >= 0 {
		start, stored = h.summaries[latest]+1, stored[h.lastMark+1:]
	}
	for _, key := range stored {
		if start == len(source) || source[start] != key {
			break
		}
		start++
	}
	return start
}

// compactionKeys identifies each message by its role, text and tool calls. Forge
// copies the last removed reasoning into the first reply it keeps, so reasoning
// is left out. A usage archive has no text, so there the model and tokens count.
func compactionKeys(session db.Session, messages []db.Message, options ContentOptions) []string {
	usageOnly := options.ArchiveContent.UsageOnly()
	if !usageOnly {
		_, messages = db.ProjectSessionForStoragePolicy(session, messages, options.ArchiveContent)
	}
	keys := make([]string, len(messages))
	for i, m := range messages {
		text := db.SanitizeUTF8(m.Content)
		if m.HasThinking {
			text = strings.TrimPrefix(text, "[Thinking]\n"+db.SanitizeUTF8(m.ThinkingText)+"\n[/Thinking]")
		}
		var key strings.Builder
		if usageOnly {
			usage := usagefacts.ParseTokenUsage(string(m.TokenUsage))
			text = fmt.Sprintf("%s %d %d %d", db.SanitizeUTF8(m.Model), usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens)
		}
		key.WriteString(m.Role + "\x00" + strings.TrimSpace(text))
		for _, call := range m.ToolCalls {
			key.WriteString("\x00" + call.ToolUseID)
		}
		keys[i] = key.String()
	}
	return keys
}

const (
	assistantKey = "assistant\x00"
	userKey      = "user\x00"
)

// isRepeat reports whether an identical run is a repeat of the archived one. A
// lone prompt can be typed again, so a run needs a reply with text, unless it is
// everything since the last summary.
func isRepeat(run, segment []string) bool {
	return len(run) > 0 && (len(run) == len(segment) || slices.ContainsFunc(run, func(key string) bool {
		return strings.HasPrefix(key, assistantKey) && key != assistantKey
	}))
}

// repeatedRun returns how many messages at the end of segment the kept messages
// begin with.
func repeatedRun(segment, kept []string) int {
	for n := min(len(segment), len(kept)); n > 0; n-- {
		if run := segment[len(segment)-n:]; slices.Equal(run, kept[:n]) && isRepeat(run, segment) {
			return n
		}
	}
	return 0
}

// unsyncedCopies returns where the copies in front of a CodeWhale summary go on
// behind the archive. CodeWhale keeps a few messages it moved to the front, older
// prompts, and then every message from some point on. So the copies reach the
// end of the archive, or they hold replies that no sync has seen.
func unsyncedCopies(stored []string, segment int, copies []string) int {
	current := stored[segment:]
	for from := range copies {
		if from > 0 && (!strings.HasPrefix(copies[from-1], userKey) || !slices.Contains(stored, copies[from-1])) {
			break
		}
		for at := range current {
			if n := copiedToEnd(current[at:], copies[from:], copies[:from]); isRepeat(copies[from:from+n], current) {
				return from + n
			}
		}
	}
	// The older prompts keep their order, behind those moved to the front.
	end := 0
	for moved := range min(maxCodeWhaleMovedFront, len(copies)) + 1 {
		if moved > 0 && (!strings.HasPrefix(copies[moved-1], userKey) || !slices.Contains(stored, copies[moved-1])) {
			break
		}
		n, at := moved, 0
		for n < len(copies) && strings.HasPrefix(copies[n], userKey) {
			next := slices.Index(stored[at:], copies[n])
			if next < 0 {
				break
			}
			at += next + 1
			n++
		}
		end = max(end, n)
	}
	// A reply that no sync has seen keeps the prompt in front of it.
	if end > 0 && end < len(copies) && strings.HasPrefix(copies[end], assistantKey) {
		end--
	}
	return end
}

// copiedToEnd returns how many copies repeat archived to its end, or 0. Messages
// that moved to the front are missing in between.
func copiedToEnd(archived, copies, front []string) int {
	n := 0
	for _, key := range archived {
		if n < len(copies) && copies[n] == key {
			n++
		} else if !strings.HasPrefix(key, userKey) || !slices.Contains(front, key) {
			return 0
		}
	}
	return n
}

// compactionCredit is the usage that the archive counted already and that the
// source can report again.
type compactionCredit struct{ usagefacts.ParsedTokenUsage }

// credit adds up the usage of the frozen messages and takes off what the source
// reported in its earlier summaries.
//
// Forge adds the usage of every message it removes to its summary, so a source
// reports all usage of the conversation at any time. Taking the archived usage
// off, in order, therefore keeps the total right without matching messages.
func (h *compactionHistory) credit(frozen, earlier []db.Message) compactionCredit {
	var credit compactionCredit
	summaries := slices.DeleteFunc(slices.Clone(earlier), func(m db.Message) bool { return !m.IsCompactBoundary })
	for _, m := range frozen {
		if len(m.TokenUsage) > 0 {
			usage := usagefacts.ParseTokenUsage(string(m.TokenUsage))
			credit.InputTokens += usage.InputTokens
			credit.OutputTokens += usage.OutputTokens
			credit.CacheReadTokens += usage.CacheReadTokens
		}
		if len(summaries) > 0 && m.IsCompactBoundary &&
			(m.Content == "" || db.SanitizeUTF8(m.Content) == db.SanitizeUTF8(summaries[0].Content)) {
			credit.take(summaries[0])
			summaries = summaries[1:]
		}
	}
	return credit
}

// take uses up the credit for what m reports, and returns the rest of its usage.
// Older versions of Forge left the usage out of a summary. Nothing can report
// the messages in front of such a summary again.
func (c *compactionCredit) take(m db.Message) usagefacts.ParsedTokenUsage {
	if len(m.TokenUsage) == 0 {
		if m.IsCompactBoundary {
			*c = compactionCredit{}
		}
		return usagefacts.ParsedTokenUsage{}
	}
	usage := usagefacts.ParseUncappedTokenUsage(string(m.TokenUsage))
	for _, counter := range []struct{ reported, counted *int64 }{
		{&usage.InputTokens, &c.InputTokens},
		{&usage.OutputTokens, &c.OutputTokens},
		{&usage.CacheReadTokens, &c.CacheReadTokens},
	} {
		used := min(*counter.reported, *counter.counted)
		*counter.reported -= used
		*counter.counted -= used
	}
	return usage
}

// uncounted returns m with only the usage that the archive has not counted.
func (c *compactionCredit) uncounted(m db.Message) (db.Message, error) {
	before := *c
	usage := c.take(m)
	if len(m.TokenUsage) == 0 || *c == before {
		return m, nil
	}
	m.TokenUsage, m.OutputTokens = nil, int(usage.OutputTokens)
	m.HasOutputTokens = m.OutputTokens > 0
	if usage.InputTokens+usage.OutputTokens+usage.CacheReadTokens == 0 {
		return m, nil
	}
	raw, err := json.Marshal(map[string]int64{
		"input_tokens":            usage.InputTokens,
		"output_tokens":           usage.OutputTokens,
		"cache_read_input_tokens": usage.CacheReadTokens,
	}, json.Deterministic(true))
	m.TokenUsage = raw
	return m, err
}

// fillMissingToolResults adds the output of tools that finished after the
// archive was written. The copies in the source are all that shows it.
func fillMissingToolResults(archived, copies []db.Message) []db.Message {
	results := make(map[string]db.ToolCall)
	for _, m := range copies {
		for _, call := range m.ToolCalls {
			if call.ToolUseID != "" && db.ResolveResultContentLength(call.ResultContent, call.ResultContentLength) > 0 {
				results[call.ToolUseID] = call
			}
		}
	}
	if len(results) == 0 {
		return archived
	}
	for i := range archived {
		var calls []db.ToolCall
		for j, call := range archived[i].ToolCalls {
			result, ok := results[call.ToolUseID]
			if !ok || db.ResolveResultContentLength(call.ResultContent, call.ResultContentLength) > 0 {
				continue
			}
			if calls == nil {
				calls = slices.Clone(archived[i].ToolCalls)
			}
			calls[j].ResultContent = result.ResultContent
			calls[j].ResultContentLength = db.ResolveResultContentLength(result.ResultContent, result.ResultContentLength)
			calls[j].ResultEvents = slices.Clone(result.ResultEvents)
		}
		if calls != nil {
			archived[i].ToolCalls = calls
		}
	}
	return archived
}

// reconcileCompactionHistory picks the source layout of the agent.
func reconcileCompactionHistory(
	ctx context.Context, agent parser.AgentType, candidate Candidate, prior PriorSession,
	options ContentOptions, result HistoryResult,
) (HistoryResult, error) {
	copiesInFront := agent == parser.AgentDeepSeekTUI
	// CodeWhale records no usage per message, so a usage archive holds nothing
	// that a compaction could remove.
	if copiesInFront && options.ArchiveContent.UsageOnly() {
		return result, ctx.Err()
	}
	return reconcileCompactedArchive(ctx, candidate, prior, options, result, copiesInFront)
}

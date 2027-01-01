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
	options ContentOptions, result HistoryResult, copiesInFront, legacyPromptSummaries bool,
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

	if legacyPromptSummaries && !slices.ContainsFunc(archived, isCompactBoundary) {
		archived = markPromptSummaries(archived, fresh)
	}
	history := newCompactionHistory(archived, fresh)
	var frozen, live []db.Message
	start := last
	if history.knows(last) {
		frozen, live = archived[:history.lastMark], fresh[last:]
	} else {
		// Compare what the archive would store, so that a changed content
		// policy does not make every message look new.
		stored := compactionKeys(candidate.Session, archived, options, copiesInFront)
		source := compactionKeys(candidate.Session, fresh, options, copiesInFront)
		kept, keptKeys := fresh[last+1:], source[last+1:]
		if usageOnly {
			kept = slices.DeleteFunc(slices.Clone(kept), func(m db.Message) bool { return m.Role != "assistant" })
			keptKeys = compactionKeys(candidate.Session, kept, options, copiesInFront)
		}
		segment := history.lastMark + 1
		frozen = archived
		if copiesInFront {
			start = unsyncedCopies(stored, segment, source[:last])
		} else {
			start = min(last, history.firstNew(stored, source))
			frozen = archived[:len(archived)-repeatedRun(archived[segment:], kept, stored[segment:], keptKeys)]
		}
		live = fresh[start:]
	}

	merged := make([]db.Message, 0, len(frozen)+len(live)+1)
	merged = append(merged, frozen...)
	if copiesInFront {
		restoreCopiedToolCalls(merged, fresh[:start])
		merged = fillMissingToolResults(merged, fresh[:last])
	} else if !usageOnly {
		merged, start = history.restoreText(merged, fresh, start)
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
		reported := candidate.Session
		if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, merged); err != nil {
			return HistoryResult{}, err
		}
		// Forge can report more than its messages hold, and the archive can hold
		// more than Forge reports.
		session := &candidate.Session
		session.TotalOutputTokens = max(session.TotalOutputTokens, reported.TotalOutputTokens)
		session.HasTotalOutputTokens = session.HasTotalOutputTokens || reported.HasTotalOutputTokens
		session.PeakContextTokens = max(session.PeakContextTokens, reported.PeakContextTokens)
		session.HasPeakContextTokens = session.HasPeakContextTokens || reported.HasPeakContextTokens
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

// markPromptSummaries turns the prompts that hold a summary into summaries. An
// archive from before they were recognized needs this. An archive that has a
// summary is newer, and such a prompt in it quotes one.
func markPromptSummaries(archived, fresh []db.Message) []db.Message {
	archived = slices.Clone(archived)
	next := 0
	for i, m := range archived {
		if m.Role != "user" {
			continue
		}
		at := slices.IndexFunc(fresh[next:], func(summary db.Message) bool {
			return summary.IsCompactBoundary && db.SanitizeUTF8(summary.Content) == strings.TrimSuffix(m.Content, codeWhaleMark)
		})
		if at >= 0 {
			archived[i] = fresh[next+at]
			next += at + 1
		} else if strings.HasSuffix(m.Content, codeWhaleMark) {
			archived[i].Role, archived[i].IsSystem, archived[i].IsCompactBoundary = "system", true, true
			archived[i].Content = strings.TrimSuffix(m.Content, codeWhaleMark)
			archived[i].ContentLength = len(archived[i].Content)
		}
	}
	return archived
}

const codeWhaleMark = "\n" + deepseektui.CodeWhaleCheckpointMark

// compactionHistory relates the summaries in the archive to those in the source.
type compactionHistory struct {
	archived   []db.Message
	summaries  []int // positions in the source
	texts      []string
	timestamps []string
	marks      int // summaries in the archive
	lastMark   int // position of the last one, or -1
}

func newCompactionHistory(archived, fresh []db.Message) *compactionHistory {
	h := &compactionHistory{archived: archived, lastMark: lastCompactBoundary(archived)}
	for i, m := range fresh {
		if m.IsCompactBoundary {
			h.summaries = append(h.summaries, i)
			h.texts = append(h.texts, db.SanitizeUTF8(m.Content))
			h.timestamps = append(h.timestamps, m.Timestamp)
		}
	}
	for _, m := range archived {
		if m.IsCompactBoundary {
			h.marks++
		}
	}
	return h
}

// restoreText fills in what the source still has of the messages that a usage
// archive stored without text: the summaries, and the prompts in front of each.
// It returns where the source goes on behind that. The summaries keep their
// archived usage, which leaves out what was counted already.
func (h *compactionHistory) restoreText(frozen, fresh []db.Message, start int) ([]db.Message, int) {
	if !slices.ContainsFunc(frozen, func(m db.Message) bool { return m.Content != "" || len(m.ToolCalls) > 0 }) &&
		!slices.ContainsFunc(frozen, isCompactBoundary) {
		first := h.summaries[0]
		return slices.Concat(fresh[:first], frozen), max(start, first)
	}
	restored := make([]db.Message, 0, len(frozen)+len(fresh))
	segment, next, from := 0, 0, 0
	for i, m := range frozen {
		if !m.IsCompactBoundary {
			continue
		}
		if next == len(h.summaries) {
			break
		}
		at := h.summaries[next]
		if m.Content == "" {
			restored = append(restored, fresh[from:at]...)
			usage := m
			m = fresh[at]
			m.TokenUsage, m.OutputTokens, m.HasOutputTokens = usage.TokenUsage, usage.OutputTokens, usage.HasOutputTokens
		}
		restored = append(append(restored, frozen[segment:i]...), m)
		segment, next, from = i+1, next+1, at+1
	}
	if h.lastMark >= 0 && from < start && h.archived[h.lastMark].Content == "" {
		restored = append(restored, fresh[from:start]...)
	}
	return append(restored, frozen[segment:]...), start
}

// latest returns which source summary is the last one in the archive, or -1. A
// usage archive stores no text, so there the position decides. The position also
// tells summaries with the same text apart.
func (h *compactionHistory) latest() int {
	if h.lastMark < 0 {
		return -1
	}
	text := h.archived[h.lastMark].Content
	ts := h.archived[h.lastMark].Timestamp
	if text == "" {
		return min(h.marks, len(h.summaries)) - 1
	}
	matchTS := func(a, b string) bool {
		return a == "" || b == "" || a == b
	}
	same := 0
	for _, m := range h.archived {
		if m.IsCompactBoundary && m.Content == text && matchTS(m.Timestamp, ts) {
			same++
		}
	}
	latest := -1
	for i, summary := range h.texts {
		if summary == text && matchTS(h.timestamps[i], ts) && same > 0 {
			latest = i
			same--
		}
	}
	return latest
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

// compactionKeys identifies each message by its role, text and tool calls. The
// reasoning counts for CodeWhale only, because Forge copies the last removed
// reasoning into the first reply it keeps. A usage archive has no text, so there
// the model and tokens count.
func compactionKeys(session db.Session, messages []db.Message, options ContentOptions, reasoning bool) []string {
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
		if reasoning && m.HasThinking {
			key.WriteString("\x00" + db.SanitizeUTF8(m.ThinkingText))
		}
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

// maxRepeatedRun limits the search for a repeated run. Agents keep far fewer
// messages. An uploaded session could hold any number of equal ones.
const maxRepeatedRun = 1000

// repeatedRun returns how many messages at the end of the archive the kept
// messages begin with. The source must hold all that the archive has of them,
// because its messages take their place.
func repeatedRun(archived, kept []db.Message, archivedKeys, keptKeys []string) int {
	for n := min(len(archived), len(kept), maxRepeatedRun); n > 0; n-- {
		start := len(archived) - n
		if run := archivedKeys[start:]; slices.Equal(run, keptKeys[:n]) && isRepeat(run, archivedKeys) &&
			slices.EqualFunc(archived[start:], kept[:n], holdsArchived) {
			return n
		}
	}
	return 0
}

// holdsArchived reports whether the source has the reasoning and usage of an
// archived message with the same text. Forge adds the last removed reasoning to
// the first reply it keeps.
func holdsArchived(archived, fresh db.Message) bool {
	return strings.Contains(db.SanitizeUTF8(fresh.ThinkingText), db.SanitizeUTF8(archived.ThinkingText)) &&
		usagefacts.ParseTokenUsage(string(archived.TokenUsage)) == usagefacts.ParseTokenUsage(string(fresh.TokenUsage))
}

// unsyncedCopies returns where the copies in front of a CodeWhale summary go on
// behind the archive. CodeWhale keeps a few messages it moved to the front, older
// prompts, and then every message from some point on. So the copies reach the
// end of the archive, or they hold replies that no sync has seen.
func unsyncedCopies(stored []string, segment int, copies []string) int {
	current := stored[max(segment, len(stored)-maxRepeatedRun):]
	for from := range copies {
		if from > 0 && !isOlderPrompt(stored, copies[from-1]) {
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

// isOlderPrompt reports whether the archive has a kept prompt. CodeWhale cuts the
// oldest one that it keeps to the room that is left.
func isOlderPrompt(stored []string, kept string) bool {
	return strings.HasPrefix(kept, userKey) &&
		slices.ContainsFunc(stored, func(key string) bool { return strings.HasPrefix(key, kept) })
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

// A retained CodeWhale copy can supply the original call for attribution
// and the current storage policy. Keep the archive's timestamps and usage.
func restoreCopiedToolCalls(archived, copies []db.Message) {
	byID := make(map[string][]int)
	for i, m := range copies {
		if len(m.ToolCalls) > 0 && m.ToolCalls[0].ToolUseID != "" {
			id := m.ToolCalls[0].ToolUseID
			byID[id] = append(byID[id], i)
		}
	}
	for i, m := range slices.Backward(archived) {
		if len(m.ToolCalls) == 0 {
			continue
		}
		id := m.ToolCalls[0].ToolUseID
		positions := byID[id]
		if len(positions) == 0 {
			continue
		}
		fresh := copies[positions[len(positions)-1]]
		byID[id] = positions[:len(positions)-1]
		if !m.ToolPayloadStripped() || m.Role != fresh.Role || !holdsArchived(m, fresh) ||
			len(m.ToolCalls) != len(fresh.ToolCalls) || !openClawToolCallsCoverStored(fresh.ToolCalls, m.ToolCalls) {
			continue
		}
		if db.SanitizeUTF8(fresh.Content) == m.Content {
			archived[i].ToolCalls = fresh.ToolCalls
		}
	}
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
	// Forge and CodeWhale historically stored compaction summaries as user
	// prompts before compact boundaries were recognized; Kiro never did.
	legacyPromptSummaries := agent == parser.AgentForge || agent == parser.AgentDeepSeekTUI
	// CodeWhale and Kiro record no usage per message, so a usage archive holds
	// nothing that a compaction could remove.
	if (copiesInFront || agent == parser.AgentKiro) && options.ArchiveContent.UsageOnly() {
		return result, ctx.Err()
	}
	return reconcileCompactedArchive(ctx, candidate, prior, options, result, copiesInFront, legacyPromptSummaries)
}

// reconcileCopilotIncompleteJournal preserves previously archived messages,
// usage events, and peak context when a Copilot CLI session's
// session.journal_link points to a missing or unusable predecessor file.
// Full archives preserve all messages and merge surviving turns without
// discarding unmatched archived turns; usage-only archives preserve earlier
// assistant rows and usage events without restoring transcript text.
func reconcileCopilotIncompleteJournal(
	ctx context.Context, candidate Candidate, prior PriorSession,
	options ContentOptions, result HistoryResult,
) (HistoryResult, error) {
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if err := prior.loadUsageEvents(ctx); err != nil {
		return HistoryResult{}, err
	}
	usageOnly := options.ArchiveContent.UsageOnly()
	archived := prior.Messages
	fresh := candidate.Messages
	if usageOnly {
		archived = slices.DeleteFunc(slices.Clone(archived), func(m db.Message) bool {
			return m.Role != "assistant" && !m.IsCompactBoundary
		})
		_, fresh = db.ProjectSessionForStoragePolicy(candidate.Session, fresh, options.ArchiveContent)
	}
	if len(archived) == 0 && len(prior.UsageEvents) == 0 {
		return result, ctx.Err()
	}

	reportedOut := candidate.Session.TotalOutputTokens
	reportedHasOut := candidate.Session.HasTotalOutputTokens
	reportedPeak := candidate.Session.PeakContextTokens
	reportedHasPeak := candidate.Session.HasPeakContextTokens

	msgMatch := func(a, b db.Message) bool {
		if a.Role != b.Role {
			return false
		}
		if usageOnly {
			return a.Model == b.Model &&
				a.OutputTokens == b.OutputTokens &&
				a.Timestamp != "" && a.Timestamp == b.Timestamp &&
				usagefacts.ParseTokenUsage(string(a.TokenUsage)) == usagefacts.ParseTokenUsage(string(b.TokenUsage))
		}
		return db.SanitizeUTF8(a.Content) == db.SanitizeUTF8(b.Content) &&
			(a.Timestamp == "" || b.Timestamp == "" || a.Timestamp == b.Timestamp)
	}

	var merged []db.Message
	if len(archived) == 0 {
		merged = slices.Clone(fresh)
	} else if len(fresh) == 0 {
		merged = slices.Clone(archived)
	} else {
		// Replace an archived suffix only when fresh covers it completely as a
		// contiguous prefix. Otherwise keep every archived row intact and
		// append only fresh rows not already covered in order (preventing
		// scattered checkpoints from discarding intervening archived turns).
		suffixOverlap := 0
		for k := min(len(archived), len(fresh)); k >= 1; k-- {
			ok := true
			for i := range k {
				if !msgMatch(archived[len(archived)-k+i], fresh[i]) {
					ok = false
					break
				}
			}
			if ok {
				suffixOverlap = k
				break
			}
		}
		if suffixOverlap > 0 {
			merged = make([]db.Message, 0, len(archived)-suffixOverlap+len(fresh))
			merged = append(merged, archived[:len(archived)-suffixOverlap]...)
			merged = append(merged, fresh...)
		} else {
			merged = slices.Clone(archived)
			pos := 0
			for _, m := range fresh {
				found := -1
				for j := pos; j < len(archived); j++ {
					if msgMatch(archived[j], m) {
						found = j
						break
					}
				}
				if found >= 0 {
					pos = found + 1
					continue
				}
				merged = append(merged, m)
			}
		}
	}

	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
		merged[i].SessionID = candidate.Session.ID
	}
	candidate.Messages = merged

	mergedEvents := mergeCopilotIncompleteUsageEvents(candidate.Session.ID, merged, prior.UsageEvents, candidate.Parsed.UsageEvents)
	candidate.Parsed.UsageEvents = mergedEvents

	if usageOnly {
		candidate.Session.MessageCount = max(prior.Session.MessageCount, candidate.Session.MessageCount, len(merged))
		candidate.Session.UserMessageCount = max(prior.Session.UserMessageCount, candidate.Session.UserMessageCount)
		candidate.Parsed.Session.CountsAuthoritative = true
	}
	if prior.Session.FirstMessage != nil {
		candidate.Session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if prior.Session.StartedAt != nil && (candidate.Session.StartedAt == nil || *prior.Session.StartedAt < *candidate.Session.StartedAt) {
		candidate.Session.StartedAt = cloneStringPtr(prior.Session.StartedAt)
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, usageOnly); err != nil {
		return HistoryResult{}, err
	}

	msgOut, msgHasOut, msgPeak, msgHasPeak, err := MessageTokenTotalsContext(ctx, merged)
	if err != nil {
		return HistoryResult{}, err
	}
	evtOut, evtHasOut, _, _ := parser.UsageEventTokenAggregate(mergedEvents)
	contextEvents := slices.DeleteFunc(slices.Clone(mergedEvents), func(ev parser.ParsedUsageEvent) bool {
		return ev.Source == "shutdown"
	})
	_, _, evtPeak, evtHasPeak := parser.UsageEventTokenAggregate(contextEvents)

	out := max(msgOut, evtOut, reportedOut, prior.Session.TotalOutputTokens)
	hasOut := msgHasOut || evtHasOut || reportedHasOut || prior.Session.HasTotalOutputTokens
	peak := max(msgPeak, evtPeak, reportedPeak, prior.Session.PeakContextTokens)
	hasPeak := msgHasPeak || evtHasPeak || reportedHasPeak || prior.Session.HasPeakContextTokens
	candidate.Session.TotalOutputTokens = out
	candidate.Session.HasTotalOutputTokens = hasOut
	candidate.Session.PeakContextTokens = peak
	candidate.Session.HasPeakContextTokens = hasPeak
	return HistoryResult{Candidate: candidate, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
}

type copilotUsageEventKey struct {
	source, model, providerID string
	input, output             int
	cacheCreation, cacheRead  int
	reasoning                 int
	hasCost                   bool
	costMicrodollars          int64
	costStatus, costSource    string
	occurredAt                string
}

func makeCopilotUsageEventKey(ev parser.ParsedUsageEvent) copilotUsageEventKey {
	k := copilotUsageEventKey{
		source:        ev.Source,
		model:         ev.Model,
		providerID:    ev.ProviderID,
		input:         ev.InputTokens,
		output:        ev.OutputTokens,
		cacheCreation: ev.CacheCreationInputTokens,
		cacheRead:     ev.CacheReadInputTokens,
		reasoning:     ev.ReasoningTokens,
		costStatus:    ev.CostStatus,
		costSource:    ev.CostSource,
		occurredAt:    ev.OccurredAt,
	}
	if ev.Cost != nil {
		k.hasCost = true
		k.costMicrodollars = ev.Cost.Microdollars
	}
	return k
}

// mergeCopilotIncompleteUsageEvents retains archived usage events when an older
// Copilot journal segment disappears and usage is not backed by session-store.db.
func mergeCopilotIncompleteUsageEvents(sessionID string, mergedMsgs []db.Message, archived []db.UsageEvent, fresh []parser.ParsedUsageEvent) []parser.ParsedUsageEvent {
	if len(archived) == 0 {
		return fresh
	}
	// session-store.db holds the complete usage ledger for the whole session.
	for _, ev := range fresh {
		if ev.Source == "session-store" {
			return fresh
		}
	}
	merged := make([]parser.ParsedUsageEvent, 0, len(archived)+len(fresh))
	seen := make(map[copilotUsageEventKey]int, len(archived))
	coveredOutByModel := make(map[string]int)
	for _, ev := range archived {
		p := parser.ParsedUsageEvent{
			SessionID:                sessionID,
			MessageOrdinal:           ev.MessageOrdinal,
			Source:                   ev.Source,
			Model:                    ev.Model,
			ProviderID:               ev.ProviderID,
			InputTokens:              ev.InputTokens,
			OutputTokens:             ev.OutputTokens,
			CacheCreationInputTokens: ev.CacheCreationInputTokens,
			CacheReadInputTokens:     ev.CacheReadInputTokens,
			ReasoningTokens:          ev.ReasoningTokens,
			Cost:                     ev.Cost,
			CostStatus:               ev.CostStatus,
			CostSource:               ev.CostSource,
			OccurredAt:               ev.OccurredAt,
		}
		seen[makeCopilotUsageEventKey(p)]++
		if p.Source != "transcript-output-remainder" {
			coveredOutByModel[p.Model] += p.OutputTokens
		}
		merged = append(merged, p)
	}
	var freshRemainders []parser.ParsedUsageEvent
	for _, ev := range fresh {
		if ev.Source == "transcript-output-remainder" {
			freshRemainders = append(freshRemainders, ev)
			continue
		}
		k := makeCopilotUsageEventKey(ev)
		if seen[k] > 0 {
			seen[k]--
			continue
		}
		ev.SessionID = sessionID
		coveredOutByModel[ev.Model] += ev.OutputTokens
		merged = append(merged, ev)
	}
	if len(freshRemainders) > 0 {
		msgOutByModel := make(map[string]int)
		for _, m := range mergedMsgs {
			if m.Role == "assistant" && m.HasOutputTokens && m.OutputTokens > 0 {
				msgOutByModel[m.Model] += m.OutputTokens
			}
		}
		for _, ev := range freshRemainders {
			excess := msgOutByModel[ev.Model] - coveredOutByModel[ev.Model]
			if excess <= 0 {
				continue
			}
			ev.OutputTokens = min(ev.OutputTokens, excess)
			ev.SessionID = sessionID
			coveredOutByModel[ev.Model] += ev.OutputTokens
			merged = append(merged, ev)
		}
	}
	for i := range merged {
		merged[i].DedupKey = fmt.Sprintf("shutdown:%s:%s:%d", sessionID, merged[i].Model, i)
	}
	return merged
}

package ingest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/config"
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
	options ContentOptions, result HistoryResult, copiesInFront, legacyPromptSummaries, hasMessageUsage bool,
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
			start = min(last, history.firstNew(archived, fresh, stored, source))
			trimmed := repeatedRun(archived[segment:], kept, stored[segment:], keptKeys)
			if trimmed == 0 && !usageOnly && slices.ContainsFunc(archived[segment:], isUsageOnlyCompactionRow) {
				// When switching a timestamped compaction archive (e.g. Kiro)
				// from usage-only to full transcripts on a new summary, match
				// textless archived replies against a usage-only projection of
				// retained turns using timestamps so each retained turn restores
				// full text once instead of duplicating its empty archived row.
				usageOpts := options
				usageOpts.ArchiveContent = config.ArchiveContentUsage
				keptReplies := slices.DeleteFunc(slices.Clone(kept), func(m db.Message) bool {
					return m.Role != "assistant"
				})
				if len(keptReplies) > 0 {
					archUsageKeys := compactionKeys(candidate.Session, archived[segment:], usageOpts, false)
					keptUsageKeys := compactionKeys(candidate.Session, keptReplies, usageOpts, false)
					trimmed = repeatedTextlessRun(archived[segment:], keptReplies, archUsageKeys, keptUsageKeys)
				}
			}
			frozen = archived[:len(archived)-trimmed]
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
	archivedUsers := 0
	for _, m := range archived {
		if m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult {
			archivedUsers++
		}
	}
	priorOmittedPrompts := !usageOnly &&
		slices.ContainsFunc(archived, isUsageOnlyCompactionRow) &&
		(prior.Session.UserMessageCount > archivedUsers || prior.Session.MessageCount > len(archived))
	if usageOnly || priorOmittedPrompts {
		// Usage archives (and full archives restored from a prior usage-only
		// compaction) omit earlier prompt rows, so count newly observed turns
		// strictly after the prior archived watermark without losing saved
		// prompt counts or recounting retained rows.
		priorEnd := prior.Session.EndedAt
		for i := range archived {
			if ts := archived[i].Timestamp; ts != "" {
				priorEnd = laterSessionTime(priorEnd, &ts)
			}
		}
		total, users := prior.Session.MessageCount, prior.Session.UserMessageCount
		for i, m := range live {
			ts := m.Timestamp
			isUserPrompt := m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult
			if ts == "" && !m.IsCompactBoundary {
				for _, next := range live[i+1:] {
					if next.Timestamp != "" {
						ts = next.Timestamp
						break
					}
				}
			} else if isUserPrompt {
				// A prompt submitted just before a compaction boundary whose
				// paired assistant reply arrives after priorEnd belongs to the
				// new post-compaction turn and must increment prompt/message
				// counts without double-counting on subsequent syncs.
				for _, next := range live[i+1:] {
					if next.IsCompactBoundary || (next.Role == "user" && !next.IsSystem && next.SourceSubtype != parser.SourceSubtypeToolResult) {
						break
					}
					if next.Role == "assistant" && next.Timestamp != "" {
						if SessionTimeAfter(&next.Timestamp, &ts) {
							ts = next.Timestamp
						}
						break
					}
				}
			}
			if ts == "" || priorEnd == nil || !SessionTimeAfter(&ts, priorEnd) {
				if m.IsCompactBoundary && !history.knows(last) {
					total++
				}
				continue
			}
			total++
			if isUserPrompt {
				users++
			}
		}
		mergedUsers := 0
		for _, m := range merged {
			if m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult {
				mergedUsers++
			}
		}
		candidate.Session.MessageCount = max(total, candidate.Session.MessageCount, len(merged))
		candidate.Session.UserMessageCount = max(users, candidate.Session.UserMessageCount, mergedUsers)
		candidate.Parsed.Session.CountsAuthoritative = true
	}
	if prior.Session.FirstMessage != nil {
		candidate.Session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, candidate.Parsed.Session.CountsAuthoritative); err != nil {
		return HistoryResult{}, err
	}
	if usageOnly || priorOmittedPrompts {
		candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
		candidate.Session.EndedAt = laterSessionTime(prior.Session.EndedAt, candidate.Session.EndedAt)
	}
	if hasMessageUsage { // CodeWhale and Kiro record no usage per message.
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
			// When both the archived marker and the source summary carry
			// timestamps (e.g. Kiro, which keeps only its latest summary),
			// restore text only onto the marker whose timestamp matches so an
			// unavailable older summary is not overwritten by a newer one.
			if m.Timestamp != "" && fresh[at].Timestamp != "" && m.Timestamp != fresh[at].Timestamp {
				restored = append(append(restored, frozen[segment:i]...), m)
				segment = i + 1
				continue
			}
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
// usage archive stores no text, so timestamp decides when available (e.g., Kiro
// replaces its single latest_summary on each compaction) and position decides
// for untimestamped summaries (e.g., Forge).
func (h *compactionHistory) latest() int {
	if h.lastMark < 0 {
		return -1
	}
	text := h.archived[h.lastMark].Content
	ts := h.archived[h.lastMark].Timestamp
	if text == "" {
		if ts == "" {
			return min(h.marks, len(h.summaries)) - 1
		}
		same := 0
		for _, m := range h.archived {
			if m.IsCompactBoundary && m.Timestamp == ts {
				same++
			}
		}
		latest := -1
		for i, sumTS := range h.timestamps {
			if sumTS == ts && same > 0 {
				latest = i
				same--
			}
		}
		return latest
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
func (h *compactionHistory) firstNew(archived, fresh []db.Message, stored, source []string) int {
	start := 0
	archOffset := 0
	if latest := h.latest(); latest >= 0 {
		start = h.summaries[latest] + 1
		archOffset = h.lastMark + 1
		stored = stored[archOffset:]
	}
	for i, key := range stored {
		if start == len(source) || source[start] != key {
			break
		}
		if aTS, fTS := archived[archOffset+i].Timestamp, fresh[start].Timestamp; aTS != "" && fTS != "" && aTS != fTS {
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
		if m.IsCompactBoundary {
			key.WriteString("\x00boundary")
		}
		if reasoning && m.HasThinking {
			key.WriteString("\x00" + db.SanitizeUTF8(m.ThinkingText))
		}
		for _, call := range m.ToolCalls {
			if usageOnly && !db.UsageOnlySubagentCallRequired(call) {
				continue
			}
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

// isUsageOnlyCompactionRow reports whether an archived compaction row is a
// textless usage-only assistant reply or compact boundary.
func isUsageOnlyCompactionRow(m db.Message) bool {
	if m.IsCompactBoundary {
		return m.Content == ""
	}
	return m.Role == "assistant" && m.Content == "" && len(m.ToolCalls) == 0
}

// repeatedTextlessRun matches a suffix of textless archived replies against a
// prefix of retained source replies using matching non-empty timestamps and
// usage keys so switching a timestamped compaction archive from usage-only to
// full transcripts restores retained turns once.
func repeatedTextlessRun(archived, kept []db.Message, archivedKeys, keptKeys []string) int {
	for n := min(len(archived), len(kept), maxRepeatedRun); n > 0; n-- {
		start := len(archived) - n
		if slices.Equal(archivedKeys[start:], keptKeys[:n]) &&
			slices.EqualFunc(archived[start:], kept[:n], func(a, f db.Message) bool {
				return isUsageOnlyCompactionRow(a) &&
					a.Role == "assistant" &&
					a.Timestamp != "" && f.Timestamp != "" &&
					a.Timestamp == f.Timestamp &&
					usagefacts.ParseTokenUsage(string(a.TokenUsage)) == usagefacts.ParseTokenUsage(string(f.TokenUsage))
			}) {
			return n
		}
	}
	return 0
}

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

// holdsArchived reports whether the source has the timestamp, reasoning, and
// usage of an archived message with the same text. Forge adds the last removed
// reasoning to the first reply it keeps.
func holdsArchived(archived, fresh db.Message) bool {
	if archived.Timestamp != "" && fresh.Timestamp != "" && archived.Timestamp != fresh.Timestamp {
		return false
	}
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
	// CodeWhale records no per-message usage or reply timestamps, so a usage
	// archive holds nothing that a compaction could remove. Kiro keeps reply
	// timestamps and user message counts in usage-only archives.
	if copiesInFront && options.ArchiveContent.UsageOnly() {
		return result, ctx.Err()
	}
	hasMessageUsage := !copiesInFront && agent != parser.AgentKiro
	return reconcileCompactedArchive(
		ctx, candidate, prior, options, result,
		copiesInFront, legacyPromptSummaries, hasMessageUsage,
	)
}

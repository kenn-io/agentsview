package ingest

import (
	"context"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

const maxCodeWhaleMovedFront = 3

// reconcileCodeWhaleArchive keeps the archived messages that a CodeWhale
// compaction removed. The checkpoint message in the source is the only
// evidence that allows this: without one, the source is written as usual.
//
// CodeWhale saves copies of some earlier messages, then one checkpoint in
// place of any older one, then the new messages.
func reconcileCodeWhaleArchive(
	ctx context.Context, candidate Candidate, prior PriorSession,
	options ContentOptions, result HistoryResult,
) (HistoryResult, error) {
	fresh := candidate.Messages
	checkpoint := -1
	for i, m := range fresh {
		if m.IsCompactBoundary {
			checkpoint = i
		}
	}
	// CodeWhale records no usage per message, so a usage archive holds
	// nothing here that a compaction could remove.
	if checkpoint < 0 || options.ArchiveContent.UsageOnly() {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 {
		return result, ctx.Err()
	}
	archived := prior.Messages
	_, copies := db.ProjectSessionForStoragePolicy(candidate.Session, fresh[:checkpoint], options.ArchiveContent)
	_, added := db.ProjectSessionForStoragePolicy(candidate.Session, fresh[checkpoint+1:], options.ArchiveContent)

	summary := db.SanitizeUTF8(fresh[checkpoint].Content)
	known := slices.IndexFunc(archived, func(m db.Message) bool {
		return isCodeWhaleCheckpointFor(m, summary)
	})
	var merged []db.Message
	if known >= 0 {
		merged = append(merged, fillCodeWhaleResults(archived[:known], fresh[:checkpoint])...)
	} else {
		if isLegacyCodeWhaleArchive(prior.Session, archived) {
			archived = withoutAppendedRows(archived, added, checkpoint)
		}
		merged = append(merged, fillCodeWhaleResults(archived, fresh[:checkpoint])...)
		merged = append(merged, fresh[unsyncedCopies(archived, copies):checkpoint]...)
	}
	merged = append(merged, fresh[checkpoint:]...)

	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
		merged[i].SessionID = candidate.Session.ID
	}
	candidate.Messages = merged
	if prior.Session.FirstMessage != nil {
		candidate.Session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, false); err != nil {
		return HistoryResult{}, err
	}
	return HistoryResult{Candidate: candidate, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
}

func isCodeWhaleArchivedCheckpoint(m db.Message) bool {
	if m.IsCompactBoundary {
		return true
	}
	return m.Role == "user" && strings.HasSuffix(m.Content, "\n"+parser.CodeWhaleCheckpointMark)
}

func isCodeWhaleCheckpointFor(m db.Message, summary string) bool {
	if m.IsCompactBoundary {
		return m.Content == summary
	}
	// Archives from before checkpoints were recognized stored the checkpoint
	// as a user message ending with the provenance mark.
	text, ok := strings.CutSuffix(m.Content, "\n"+parser.CodeWhaleCheckpointMark)
	return ok && m.Role == "user" && text == summary
}

// isLegacyCodeWhaleArchive reports whether prior was written before AgentsView
// recognized CodeWhale checkpoints and replaced compacted transcripts. Only
// those archives could hold rows from after the checkpoint appended by ordinal.
func isLegacyCodeWhaleArchive(session db.Session, archived []db.Message) bool {
	if session.DataVersion <= 0 || session.DataVersion >= db.CodeWhaleCompactionDataVersion {
		return false
	}
	return !slices.ContainsFunc(archived, func(m db.Message) bool {
		return m.IsCompactBoundary
	})
}

// codeWhaleRowKey identifies a row by its text. Saved messages have no ID.
func codeWhaleRowKey(m db.Message) string {
	var key strings.Builder
	key.WriteString(m.Role + "\x00" + db.SanitizeUTF8(m.Content))
	for _, call := range m.ToolCalls {
		key.WriteString("\x00" + call.ToolUseID)
	}
	return key.String()
}

func codeWhaleRowKeys(rows []db.Message) []string {
	keys := make([]string, len(rows))
	for i, m := range rows {
		keys[i] = codeWhaleRowKey(m)
	}
	return keys
}

func isMovedIndex(moved []bool, idx int) bool {
	return idx < len(moved) && moved[idx]
}

// unsyncedCopies returns where the messages start that CodeWhale kept in
// front of the checkpoint and that no earlier sync archived.
//
// CodeWhale builds the kept prefix from up to three runtime-handoff user
// messages moved to the front, older plain user messages kept in conversation
// order (newest first within budget), and a contiguous recent tail ending at
// any unsynced new messages. Matching by segment and conversation order keeps
// earlier repetitions from consuming newer turns.
func unsyncedCopies(archived, copies []db.Message) int {
	if len(archived) == 0 || len(copies) == 0 {
		return 0
	}
	lastBoundary := -1
	for i, m := range archived {
		if isCodeWhaleArchivedCheckpoint(m) {
			lastBoundary = i
		}
	}
	pre := archived[:max(0, lastBoundary)]
	cur := archived[lastBoundary+1:]
	preKeys := codeWhaleRowKeys(pre)
	curKeys := codeWhaleRowKeys(cur)
	copyKeys := codeWhaleRowKeys(copies)

	if end, ok := matchCodeWhaleTail(pre, preKeys, cur, curKeys, copies, copyKeys); ok {
		return end
	}

	end := matchCodeWhaleUserCopies(pre, preKeys, cur, curKeys, copies, copyKeys)
	// Without a match reaching the end of the archive, an unsynced assistant
	// reply cannot be answering an earlier archived prompt; keep its
	// immediately preceding prompt with it.
	if end > 0 && end < len(copies) && copies[end].Role == "assistant" {
		end--
	}
	return end
}

func matchCodeWhaleMovedPrefix(
	pre []db.Message, preKeys []string,
	cur []db.Message, curKeys []string,
	copies []db.Message, copyKeys []string,
	skip int,
) (movedPre, movedCur []bool, ok bool) {
	if skip == 0 {
		return nil, nil, true
	}
	movedPre = make([]bool, len(pre))
	movedCur = make([]bool, len(cur))
	for i := range skip {
		if copies[i].Role != "user" {
			return nil, nil, false
		}
		key := copyKeys[i]
		found := false
		for j := len(cur) - 1; j >= 0; j-- {
			if !movedCur[j] && curKeys[j] == key {
				movedCur[j] = true
				found = true
				break
			}
		}
		if found {
			continue
		}
		for j := len(pre) - 1; j >= 0; j-- {
			if !movedPre[j] && preKeys[j] == key {
				movedPre[j] = true
				found = true
				break
			}
		}
		if !found {
			return nil, nil, false
		}
	}
	return movedPre, movedCur, true
}

func matchCodeWhaleTail(
	pre []db.Message, preKeys []string,
	cur []db.Message, curKeys []string,
	copies []db.Message, copyKeys []string,
) (int, bool) {
	if len(cur) == 0 {
		return 0, false
	}
	bestFound := false
	bestCurMatches := 0
	bestSkip := 0
	bestEnd := 0
	maxSkip := min(maxCodeWhaleMovedFront, len(copies))
	for skip := 0; skip <= maxSkip; skip++ {
		movedPre, movedCur, ok := matchCodeWhaleMovedPrefix(pre, preKeys, cur, curKeys, copies, copyKeys, skip)
		if !ok {
			break
		}

		for tailStart := range cur {
			if isMovedIndex(movedCur, tailStart) {
				continue
			}
			// A protected tail starts at the beginning of cur, at a user
			// prompt, or right after a moved-to-front user message.
			if tailStart > 0 && cur[tailStart].Role != "user" && !isMovedIndex(movedCur, tailStart-1) {
				continue
			}
			var tailKeys []string
			for j := tailStart; j < len(cur); j++ {
				if !isMovedIndex(movedCur, j) {
					tailKeys = append(tailKeys, curKeys[j])
				}
			}
			if len(tailKeys) == 0 {
				continue
			}
			for copyTailStart := skip; copyTailStart+len(tailKeys) <= len(copies); copyTailStart++ {
				if !slices.Equal(copyKeys[copyTailStart:copyTailStart+len(tailKeys)], tailKeys) {
					continue
				}
				curPrefixMatches, ok := matchCodeWhalePrefixBeforeTail(
					pre, preKeys, movedPre,
					cur[:tailStart], curKeys[:tailStart], movedCur,
					copies[skip:copyTailStart], copyKeys[skip:copyTailStart],
					tailStart == 0,
				)
				if !ok {
					continue
				}
				curMatches := curPrefixMatches + len(tailKeys)
				end := copyTailStart + len(tailKeys)
				if !bestFound || curMatches > bestCurMatches ||
					(curMatches == bestCurMatches && (skip < bestSkip || (skip == bestSkip && end < bestEnd))) {
					bestFound = true
					bestCurMatches = curMatches
					bestSkip = skip
					bestEnd = end
				}
			}
		}
	}
	return bestEnd, bestFound
}

func matchCodeWhalePrefixBeforeTail(
	pre []db.Message, preKeys []string, movedPre []bool,
	curPrefix []db.Message, curPrefixKeys []string, movedCur []bool,
	middle []db.Message, middleKeys []string,
	allowPreAssistant bool,
) (int, bool) {
	prePos := 0
	for s := 0; s <= len(middle); s++ {
		if s > 0 {
			if !allowPreAssistant && middle[s-1].Role != "user" {
				break
			}
			idx := findNextCodeWhaleMatch(pre, preKeys, movedPre, prePos, middleKeys[s-1], !allowPreAssistant)
			if idx < 0 {
				break
			}
			prePos = idx + 1
		}
		if matchAllCodeWhaleUsersInOrder(curPrefix, curPrefixKeys, movedCur, middle[s:], middleKeys[s:]) {
			return len(middle) - s, true
		}
	}
	return 0, false
}

func matchCodeWhaleUserCopies(
	pre []db.Message, preKeys []string,
	cur []db.Message, curKeys []string,
	copies []db.Message, copyKeys []string,
) int {
	if len(cur) == 0 {
		return greedyCodeWhaleUserMatches(pre, preKeys, nil, copies, copyKeys)
	}
	bestCurMatches := 0
	bestEnd := 0
	maxSkip := min(maxCodeWhaleMovedFront, len(copies))
	for skip := 0; skip <= maxSkip; skip++ {
		movedPre, movedCur, ok := matchCodeWhaleMovedPrefix(pre, preKeys, cur, curKeys, copies, copyKeys, skip)
		if !ok {
			break
		}
		prePos := 0
		for s := skip; s <= len(copies); s++ {
			if s > skip {
				if copies[s-1].Role != "user" {
					break
				}
				idx := findNextCodeWhaleMatch(pre, preKeys, movedPre, prePos, copyKeys[s-1], true)
				if idx < 0 {
					break
				}
				prePos = idx + 1
			}
			curMatches := greedyCodeWhaleUserMatches(cur, curKeys, movedCur, copies[s:], copyKeys[s:])
			if curMatches == 0 {
				continue
			}
			end := s + curMatches
			if curMatches > bestCurMatches || (curMatches == bestCurMatches && end < bestEnd) {
				bestCurMatches = curMatches
				bestEnd = end
			}
		}
	}
	// When no row from the current segment survived in copies, avoid letting
	// arbitrary earlier prompts consume uncertain new turns; still deduplicate
	// a kept copy of the opening prompt.
	if bestCurMatches == 0 && len(pre) > 0 && copies[0].Role == "user" && copyKeys[0] == preKeys[0] {
		return 1
	}
	return bestEnd
}

func findNextCodeWhaleMatch(
	rows []db.Message, keys []string, moved []bool,
	from int, targetKey string, userOnly bool,
) int {
	for i := from; i < len(rows); i++ {
		if isMovedIndex(moved, i) {
			continue
		}
		if userOnly && rows[i].Role != "user" {
			continue
		}
		if keys[i] == targetKey {
			return i
		}
	}
	return -1
}

func greedyCodeWhaleUserMatches(
	rows []db.Message, rowKeys []string, moved []bool,
	copies []db.Message, copyKeys []string,
) int {
	pos := 0
	for i, m := range copies {
		if m.Role != "user" {
			return i
		}
		idx := findNextCodeWhaleMatch(rows, rowKeys, moved, pos, copyKeys[i], true)
		if idx < 0 {
			return i
		}
		pos = idx + 1
	}
	return len(copies)
}

func matchAllCodeWhaleUsersInOrder(
	rows []db.Message, rowKeys []string, moved []bool,
	copies []db.Message, copyKeys []string,
) bool {
	return greedyCodeWhaleUserMatches(rows, rowKeys, moved, copies, copyKeys) == len(copies)
}

// withoutAppendedRows drops rows at the end of an older-version archive that
// were appended by ordinal from after the checkpoint. Because older sync wrote
// only ordinals >= the prior archive length, any appended suffix must start
// after the checkpoint and match the exact same ordinals in added.
func withoutAppendedRows(archived, added []db.Message, checkpoint int) []db.Message {
	base := checkpoint + 1
	if len(archived) <= base || len(archived) > base+len(added) {
		return archived
	}
	old := codeWhaleRowKeys(archived)
	next := codeWhaleRowKeys(added)
	for start := base; start < len(old); start++ {
		if slices.Equal(old[start:], next[start-base:len(old)-base]) {
			return archived[:start]
		}
	}
	return archived
}

// fillCodeWhaleResults adds tool output that arrived after the last sync and
// that only the kept copies hold.
func fillCodeWhaleResults(archived, copies []db.Message) []db.Message {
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
	filled := slices.Clone(archived)
	for i := range filled {
		var calls []db.ToolCall
		for j, call := range filled[i].ToolCalls {
			result, ok := results[call.ToolUseID]
			if !ok || db.ResolveResultContentLength(call.ResultContent, call.ResultContentLength) > 0 {
				continue
			}
			if calls == nil {
				calls = slices.Clone(filled[i].ToolCalls)
			}
			calls[j].ResultContent = result.ResultContent
			calls[j].ResultContentLength = db.ResolveResultContentLength(result.ResultContent, result.ResultContentLength)
			calls[j].ResultEvents = slices.Clone(result.ResultEvents)
		}
		if calls != nil {
			filled[i].ToolCalls = calls
		}
	}
	return filled
}

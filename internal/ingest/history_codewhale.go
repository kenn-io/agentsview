package ingest

import (
	"context"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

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

	var merged []db.Message
	known := slices.IndexFunc(archived, func(m db.Message) bool {
		// Archives from before checkpoints were recognized hold the mark too.
		return m.Role != "assistant" &&
			strings.TrimSuffix(m.Content, "\n"+parser.CodeWhaleCheckpointMark) == db.SanitizeUTF8(fresh[checkpoint].Content)
	})
	if known >= 0 {
		merged = append(merged, archived[:known]...)
	} else {
		archived = withoutAppendedRows(archived, added)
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

// codeWhaleRowKey identifies a row by its text. Saved messages have no ID.
func codeWhaleRowKey(m db.Message) string {
	var key strings.Builder
	key.WriteString(m.Role + "\x00" + db.SanitizeUTF8(m.Content))
	for _, call := range m.ToolCalls {
		key.WriteString("\x00" + call.ToolUseID)
	}
	return key.String()
}

// unsyncedCopies returns where the messages start that CodeWhale kept in
// front of the checkpoint and that no earlier sync archived. They are the
// newest, so they follow the last copy of an archived message.
func unsyncedCopies(archived, copies []db.Message) int {
	counts := make(map[string]int, len(archived))
	for _, m := range archived {
		counts[codeWhaleRowKey(m)]++
	}
	start := 0
	for i, m := range copies {
		key := codeWhaleRowKey(m)
		if counts[key] > 0 {
			counts[key]--
			start = i + 1
		}
	}
	return start
}

// withoutAppendedRows drops the new messages at the end of an archive from
// before checkpoints were recognized. Sync appended the rows of a compacted
// source by position, so some of them follow the older ones.
func withoutAppendedRows(archived, added []db.Message) []db.Message {
	keys := func(rows []db.Message) []string {
		keys := make([]string, len(rows))
		for i, m := range rows {
			keys[i] = codeWhaleRowKey(m)
		}
		return keys
	}
	old, next := keys(archived), keys(added)
	for start := max(0, len(old)-len(next)); start < len(old); start++ {
		tail := old[start:]
		for at := range len(next) - len(tail) + 1 {
			if slices.Equal(tail, next[at:at+len(tail)]) {
				return archived[:start]
			}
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
			if call.ToolUseID != "" && call.ResultContentLength > 0 {
				results[call.ToolUseID] = call
			}
		}
	}
	filled := slices.Clone(archived)
	for i := range filled {
		for j, call := range filled[i].ToolCalls {
			result, ok := results[call.ToolUseID]
			if !ok || call.ResultContentLength > 0 {
				continue
			}
			filled[i].ToolCalls = slices.Clone(filled[i].ToolCalls)
			filled[i].ToolCalls[j].ResultContent = result.ResultContent
			filled[i].ToolCalls[j].ResultContentLength = result.ResultContentLength
		}
	}
	return filled
}

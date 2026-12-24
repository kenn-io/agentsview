package ingest

import (
	"context"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func reconcileOpenClawSQLiteArchive(
	ctx context.Context,
	candidate Candidate,
	prior PriorSession,
	options ContentOptions,
	result HistoryResult,
) (HistoryResult, error) {
	if !candidate.Parsed.Session.HasOpenClawStrippedNavigation {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 {
		return result, ctx.Err()
	}

	filteredPrior, blockedChanged := ApplyBlockedResultCategories(
		prior.Messages, options.BlockedResultCategories,
	)
	filteredPrior, imageChanged := dropOpenClawToolResultImages(
		filteredPrior, options,
	)
	if !openClawSQLiteArchiveLooksIncomplete(candidate, filteredPrior, options) {
		return result, ctx.Err()
	}

	if !blockedChanged && !imageChanged {
		result.Candidate.Session = prior.Session
		result.Candidate.Messages = prior.Messages
		result.Action = HistoryPreserve
		result.PriorContributed = true
		return result, ctx.Err()
	}

	candidate.Messages = filteredPrior
	if prior.Session.FirstMessage != nil {
		candidate.Session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if candidate.Session.SessionName == nil && prior.Session.SessionName != nil {
		candidate.Session.SessionName = cloneStringPtr(prior.Session.SessionName)
	}
	candidate.Session.StartedAt = earlierSessionTime(prior.Session.StartedAt, candidate.Session.StartedAt)
	candidate.Session.EndedAt = laterSessionTime(prior.Session.EndedAt, candidate.Session.EndedAt)
	if err := ApplySessionMessageDerivedFieldsContext(
		ctx, &candidate.Session, filteredPrior,
		candidate.Parsed.Session.CountsAuthoritative,
	); err != nil {
		return HistoryResult{}, err
	}
	if err := ApplySessionTokenTotalsFromMessagesContext(
		ctx, &candidate.Session, filteredPrior,
	); err != nil {
		return HistoryResult{}, err
	}
	result.Candidate = candidate
	result.Action = HistoryMerge
	result.PriorContributed = true
	return result, ctx.Err()
}

// openClawSQLiteArchiveLooksIncomplete reports whether parsed lost archived
// content, tool calls, tool results, or usage relative to stored. Because
// OpenClaw SQLite rows carry no stable persisted message UUID, every stored
// row must remain covered in order by a parsed row that is at least as
// complete under the active storage policy; otherwise sync preserves the
// archived session whole instead of attempting heuristic row-by-row merges.
func openClawSQLiteArchiveLooksIncomplete(
	candidate Candidate, stored []db.Message, options ContentOptions,
) bool {
	if len(stored) == 0 {
		return false
	}
	if len(candidate.Messages) == 0 {
		return true
	}
	policySession := db.Session{Agent: string(parser.AgentOpenClaw)}
	projectedParsed, _ := projectOpenClawToolResultImagesForComparison(candidate.Messages, options)
	projectedStored, _ := projectOpenClawToolResultImagesForComparison(stored, options)
	_, cur := db.ProjectSessionForStoragePolicy(policySession, projectedParsed, options.ArchiveContent)
	_, prev := db.ProjectSessionForStoragePolicy(policySession, projectedStored, options.ArchiveContent)
	var collapsed []db.Message
	if options.ArchiveContent == config.ArchiveContentTranscripts {
		// Finalize and the archive writer both project transcript-only rows.
		// The writer can collapse a tool rendering once its input is removed,
		// while rows archived before this policy keep the target path.
		_, collapsed = db.ProjectSessionForStoragePolicy(policySession, cur, options.ArchiveContent)
	}
	if len(cur) < len(prev) {
		return true
	}
	rawResults := make(map[string]string)
	for _, message := range candidate.Parsed.Messages {
		for _, result := range message.ToolResults {
			rawResults[result.ToolUseID] = result.ContentRaw
		}
	}
	usageOnly := options.ArchiveContent.UsageOnly()
	j := 0
	for _, sm := range prev {
		matched := false
		for j < len(cur) {
			matched = openClawMessageCoversStored(cur[j], sm, usageOnly, rawResults) ||
				(j < len(collapsed) && openClawMessageCoversStored(collapsed[j], sm, usageOnly, rawResults))
			j++
			if matched {
				break
			}
		}
		if !matched {
			return true
		}
	}
	return false
}

func openClawMessageCoversStored(
	cur, stored db.Message, usageOnly bool, rawResults map[string]string,
) bool {
	if cur.Role != stored.Role {
		return false
	}
	if !stored.IsSystem && cur.IsSystem {
		return false
	}
	if stored.SourceUUID != "" && cur.SourceUUID != "" && cur.SourceUUID != stored.SourceUUID {
		return false
	}
	if stored.Timestamp != "" && cur.Timestamp != stored.Timestamp {
		return false
	}
	if stored.HasOutputTokens &&
		(!cur.HasOutputTokens || cur.OutputTokens < stored.OutputTokens) {
		return false
	}
	if stored.HasContextTokens &&
		(!cur.HasContextTokens || cur.ContextTokens < stored.ContextTokens) {
		return false
	}
	if !openClawUsageCoversStored(cur, stored) {
		return false
	}
	if usageOnly {
		return openClawToolCallsCoverStored(cur.ToolCalls, stored.ToolCalls, rawResults)
	}
	storedContent := db.SanitizeUTF8(stored.Content)
	curContent := db.SanitizeUTF8(cur.Content)
	if len(curContent) < len(storedContent) {
		return false
	}
	if strings.TrimSpace(storedContent) != "" &&
		curContent != storedContent &&
		!strings.HasPrefix(curContent, storedContent) {
		return false
	}
	if stored.HasThinking {
		if !cur.HasThinking {
			return false
		}
		storedThinking := db.SanitizeUTF8(stored.ThinkingText)
		curThinking := db.SanitizeUTF8(cur.ThinkingText)
		if len(curThinking) < len(storedThinking) ||
			(strings.TrimSpace(storedThinking) != "" &&
				curThinking != storedThinking &&
				!strings.HasPrefix(curThinking, storedThinking)) {
			return false
		}
	}
	return openClawToolCallsCoverStored(cur.ToolCalls, stored.ToolCalls, rawResults)
}

func openClawUsageCoversStored(cur, stored db.Message) bool {
	if stored.Model != "" && cur.Model == "" {
		return false
	}
	if stored.ProviderID != "" && cur.ProviderID == "" {
		return false
	}
	if len(stored.TokenUsage) == 0 {
		return true
	}
	if len(cur.TokenUsage) == 0 {
		return false
	}
	curUsage := usagefacts.ParseTokenUsage(string(cur.TokenUsage))
	storedUsage := usagefacts.ParseTokenUsage(string(stored.TokenUsage))
	if curUsage.InputTokens < storedUsage.InputTokens ||
		curUsage.OutputTokens < storedUsage.OutputTokens ||
		curUsage.ReasoningTokens < storedUsage.ReasoningTokens ||
		curUsage.CacheCreationTokens < storedUsage.CacheCreationTokens ||
		curUsage.CacheCreation1hTokens < storedUsage.CacheCreation1hTokens ||
		curUsage.CacheReadTokens < storedUsage.CacheReadTokens ||
		curUsage.WebSearchRequests < storedUsage.WebSearchRequests {
		return false
	}
	if storedUsage.RecordedCostMicrodollars != nil {
		if curUsage.RecordedCostMicrodollars == nil ||
			*curUsage.RecordedCostMicrodollars < *storedUsage.RecordedCostMicrodollars {
			return false
		}
	}
	return true
}

func openClawToolCallsCoverStored(
	cur, stored []db.ToolCall, rawResults map[string]string,
) bool {
	if len(cur) < len(stored) {
		return false
	}
	if len(stored) == 0 {
		return true
	}
	used := make([]bool, len(cur))
	for _, sc := range stored {
		matchIdx := -1
		for i, cc := range cur {
			if used[i] {
				continue
			}
			if sc.ToolUseID != "" {
				if cc.ToolUseID != sc.ToolUseID {
					continue
				}
			} else if cc.ToolName != sc.ToolName {
				continue
			}
			if openClawToolCallCoversStored(cc, sc, rawResults[cc.ToolUseID]) {
				matchIdx = i
				break
			}
		}
		if matchIdx < 0 {
			return false
		}
		used[matchIdx] = true
	}
	return true
}

func openClawToolCallCoversStored(
	cur, stored db.ToolCall, rawResult string,
) bool {
	if stored.SubagentSessionID != "" && cur.SubagentSessionID != stored.SubagentSessionID {
		return false
	}
	if stored.FilePath != "" && cur.FilePath != stored.FilePath {
		return false
	}
	if stored.InputJSON != "" &&
		db.SanitizeUTF8(cur.InputJSON) != db.SanitizeUTF8(stored.InputJSON) {
		return false
	}
	if !openClawResultEventsCoverStored(cur.ResultEvents, stored.ResultEvents) {
		return false
	}
	withheld := stored.ResultContent == ""
	body := db.SanitizeUTF8(stored.ResultContent)
	if withheld {
		if stored.ResultContentLength <= 0 || cur.ResultContentLength == stored.ResultContentLength {
			return true
		}
	} else if db.SanitizeUTF8(cur.ResultContent) == body {
		return true
	}
	caption, blocked, ok := parser.OpenClawLegacyImageCaption(rawResult)
	if !ok || cur.ResultContentLength == 0 {
		return false
	}
	matches := func(result string) bool {
		if withheld {
			return len(result) == stored.ResultContentLength
		}
		return db.SanitizeUTF8(result) == body
	}
	if matches(caption) || (withheld && blocked == stored.ResultContentLength) {
		return true
	}
	// An earlier sync may have kept, dropped, or offloaded the same image.
	// Compare the entire projected result, including captions and asset refs.
	return slices.ContainsFunc(openClawStoredImageResults(rawResult), matches)
}

// openClawStoredImageResults lists the forms image-policy changes can leave an
// inline result in. Dropping an offloaded image keeps its digest; dropping an
// inline one does not.
func openClawStoredImageResults(rawResult string) []string {
	project := func(content string, policy config.ToolResultImages) string {
		projected, _ := projectOpenClawToolResultImagesForComparison(
			[]db.Message{{ToolCalls: []db.ToolCall{{ResultContent: content}}}}, ContentOptions{ToolResultImages: policy},
		)
		return projected[0].ToolCalls[0].ResultContent
	}
	inline := parser.DecodeContent(rawResult)
	offloaded := project(inline, config.ToolResultImagesOffload)
	return []string{
		inline, project(inline, config.ToolResultImagesDrop),
		offloaded, project(offloaded, config.ToolResultImagesDrop),
	}
}

func openClawResultEventsCoverStored(cur, stored []db.ToolResultEvent) bool {
	if len(cur) < len(stored) {
		return false
	}
	j := 0
	for _, se := range stored {
		matched := false
		for j < len(cur) {
			ce := cur[j]
			j++
			if se.ToolUseID != "" && ce.ToolUseID != se.ToolUseID {
				continue
			}
			if se.Source != "" && ce.Source != se.Source {
				continue
			}
			if se.Content != "" {
				if db.SanitizeUTF8(ce.Content) != db.SanitizeUTF8(se.Content) {
					continue
				}
			} else if se.ContentLength > 0 && ce.ContentLength != se.ContentLength {
				continue
			}
			matched = true
			break
		}
		if !matched {
			return false
		}
	}
	return true
}

// ApplyBlockedResultCategories removes result text while retaining its length.
func ApplyBlockedResultCategories(
	messages []db.Message, blocked map[string]bool,
) ([]db.Message, bool) {
	if len(messages) == 0 {
		return []db.Message{}, false
	}
	if len(blocked) == 0 {
		return messages, false
	}
	var out []db.Message
	for mi := range messages {
		msg := messages[mi]
		var calls []db.ToolCall
		for ci := range msg.ToolCalls {
			call := msg.ToolCalls[ci]
			if !blocked[call.Category] {
				continue
			}
			callChanged := false
			if call.ResultContent != "" {
				call.ResultContentLength = db.ResolveResultContentLength(
					call.ResultContent, call.ResultContentLength,
				)
				call.ResultContent = ""
				callChanged = true
			}
			var events []db.ToolResultEvent
			for ei := range call.ResultEvents {
				ev := call.ResultEvents[ei]
				if ev.Content == "" {
					continue
				}
				if events == nil {
					events = append([]db.ToolResultEvent(nil), call.ResultEvents...)
				}
				ev.ContentLength = db.ResolveResultContentLength(
					ev.Content, ev.ContentLength,
				)
				ev.Content = ""
				events[ei] = ev
				callChanged = true
			}
			if events != nil {
				call.ResultEvents = events
			}
			if !callChanged {
				continue
			}
			if calls == nil {
				calls = append([]db.ToolCall(nil), msg.ToolCalls...)
			}
			calls[ci] = call
		}
		if calls == nil {
			continue
		}
		if out == nil {
			out = append([]db.Message(nil), messages...)
		}
		msg.ToolCalls = calls
		out[mi] = msg
	}
	if out == nil {
		return messages, false
	}
	return out, true
}

func dropOpenClawToolResultImages(
	messages []db.Message, options ContentOptions,
) ([]db.Message, bool) {
	if len(messages) == 0 {
		return []db.Message{}, false
	}
	if options.ToolResultImages != config.ToolResultImagesDrop ||
		options.ArchiveContent.OmitsToolContent() {
		return messages, false
	}
	projected, stats := db.ProjectToolResultImagesWithoutWriting(
		messages, options.ToolResultImages, "",
	)
	return projected, stats.Payloads > 0
}

func projectOpenClawToolResultImagesForComparison(
	messages []db.Message, options ContentOptions,
) ([]db.Message, bool) {
	if len(messages) == 0 {
		return []db.Message{}, false
	}
	if (options.ToolResultImages != config.ToolResultImagesDrop &&
		options.ToolResultImages != config.ToolResultImagesOffload) ||
		options.ArchiveContent.OmitsToolContent() {
		return messages, false
	}
	assetsDir := ""
	if options.ToolResultImages == config.ToolResultImagesOffload {
		assetsDir = "."
	}
	projected, stats := db.ProjectToolResultImagesWithoutWriting(
		messages, options.ToolResultImages, assetsDir,
	)
	return projected, stats.Payloads > 0
}

// BlockedCategorySet converts a slice of category names into a
// set for O(1) lookup. Returns nil when the slice is empty.
// Entries retain their spelling and gain uppercase and title-cased forms for parser categories.
func BlockedCategorySet(cats []string) map[string]bool {
	if len(cats) == 0 {
		return nil
	}
	m := make(map[string]bool, len(cats))
	for _, c := range cats {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		m[c], m[strings.ToUpper(c)] = true, true
		m[strings.ToUpper(c[:1])+strings.ToLower(c[1:])] = true
	}
	return m
}

// BlockedResultFilter creates a filter for the configured categories.
func BlockedResultFilter(categories []string) func([]db.Message) []db.Message {
	blocked := BlockedCategorySet(categories)
	return func(messages []db.Message) []db.Message {
		filtered, _ := ApplyBlockedResultCategories(messages, blocked)
		return filtered
	}
}

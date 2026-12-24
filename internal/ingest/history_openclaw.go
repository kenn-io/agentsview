package ingest

import (
	"context"
	"encoding/json/v2"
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
	if options.ArchiveContent == config.ArchiveContentTranscripts {
		// Finalize and the archive writer both project transcript-only rows.
		// The writer can collapse a tool rendering once its input is removed.
		_, cur = db.ProjectSessionForStoragePolicy(policySession, cur, options.ArchiveContent)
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
			cm := cur[j]
			j++
			if openClawMessageCoversStored(cm, sm, usageOnly, rawResults, options) {
				matched = true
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
	options ContentOptions,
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
		return openClawToolCallsCoverStored(cur.ToolCalls, stored.ToolCalls, rawResults, options)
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
	return openClawToolCallsCoverStored(cur.ToolCalls, stored.ToolCalls, rawResults, options)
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
	cur, stored []db.ToolCall, rawResults map[string]string, options ContentOptions,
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
			if openClawToolCallCoversStored(cc, sc, rawResults[cc.ToolUseID], options) {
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
	cur, stored db.ToolCall, rawResult string, options ContentOptions,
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
	if stored.ResultContent != "" {
		if openClawResultContentCoversStored(cur.ResultContent, stored.ResultContent) {
			return true
		}
		return rawResult != "" &&
			openClawLegacyResultCoversStored(rawResult, stored.ResultContent, options)
	}
	if stored.ResultContentLength <= 0 || cur.ResultContentLength == stored.ResultContentLength {
		return true
	}
	// A withheld stored body can carry the caption length an older blocked
	// build measured, so compare the legacy lengths whether the parsed result
	// is populated or still withheld; OpenClawLegacyImageResultLengths demands
	// a qualifying raw image and the match is exact, which keeps unrelated
	// results from covering the stored row.
	if rawResult == "" {
		return false
	}
	transcriptLength, blockedLength := parser.OpenClawLegacyImageResultLengths(rawResult)
	return stored.ResultContentLength == transcriptLength ||
		stored.ResultContentLength == blockedLength
}

// openClawLegacyResultCoversStored reports whether a stored result body
// matches what a pre-normalization build saved from the same raw result:
// nested-source images decoded into input_image blocks with native image
// blocks omitted, projected under the same image policy as the stored body.
// Archives written by such builds keep retained image JSON, and the caption
// fallback in openClawResultContentCoversStored cannot match it, so without
// this comparison a reparsed session is preserved whole and its recovered
// native images and appended turns stay hidden.
func openClawLegacyResultCoversStored(raw, stored string, options ContentOptions) bool {
	legacy := parser.OpenClawLegacyImageResultContent(raw)
	if !strings.Contains(legacy, `"input_image"`) {
		return false
	}
	projected, _ := projectOpenClawToolResultImagesForComparison(
		[]db.Message{{ToolCalls: []db.ToolCall{{ResultContent: legacy}}}}, options,
	)
	got := projected[0].ToolCalls[0].ResultContent
	return got != "" && db.SanitizeUTF8(got) == db.SanitizeUTF8(stored)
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
				if !openClawResultContentCoversStored(ce.Content, se.Content) {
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

func openClawResultContentCoversStored(cur, stored string) bool {
	cur, stored = db.SanitizeUTF8(cur), db.SanitizeUTF8(stored)
	if cur == stored {
		return true
	}
	if !strings.HasPrefix(cur, "[") {
		return false
	}

	// Older parsers concatenated the captions and omitted native inline images.
	var blocks []struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		ImageURL  string `json:"image_url"`
		MediaType string `json:"media_type"`
	}
	if err := json.Unmarshal([]byte(cur), &blocks); err != nil {
		return false
	}
	var caption strings.Builder
	hasImage := false
	for _, block := range blocks {
		switch block.Type {
		case "text":
			caption.WriteString(block.Text)
		case "input_image":
			if !strings.HasPrefix(block.ImageURL, "data:image/") {
				return false
			}
			hasImage = true
		case "agentsview_image":
			if !strings.HasPrefix(block.MediaType, "image/") {
				return false
			}
			hasImage = true
		default:
			return false
		}
	}
	// JSON decoding restores control runes that SanitizeUTF8 stripped from
	// the stored caption, so sanitize the decoded captions the same way before
	// comparing; otherwise unchanged captions with escaped controls fail the
	// comparison and the whole session is preserved without its images.
	return hasImage && db.SanitizeUTF8(caption.String()) == stored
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

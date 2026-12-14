package ingest

import (
	"context"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
	"go.kenn.io/agentsview/internal/usagefacts"
)

// HistoryAction describes how a candidate relates to its same-source prior
// projection.
type HistoryAction uint8

const (
	HistoryReplace HistoryAction = iota
	HistoryPreserve
	HistoryMerge
)

// PriorSession is the normalized state previously accepted from this exact
// source member. Callers own loading it and surfacing any read error.
type PriorSession struct {
	Session  db.Session
	Messages []db.Message
	// LoadMessages optionally supplies retained rows only when a history policy
	// needs them. It takes precedence over Messages; callers own read errors
	// and any caching needed across reconciliation and later preservation.
	LoadMessages func(context.Context) ([]db.Message, error)
}

func (p *PriorSession) loadMessages(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.LoadMessages == nil {
		return nil
	}
	messages, err := p.LoadMessages(ctx)
	if err != nil {
		return err
	}
	p.Messages = messages
	p.LoadMessages = nil
	return nil
}

// HistoryResult contains the effective rows and the decision a storage caller
// must apply. PriorContributed tells provenance writers to retain the prior
// accepted source generation.
type HistoryResult struct {
	Candidate        Candidate
	Action           HistoryAction
	PriorContributed bool
}

// ReconcileProviderHistory applies provider-specific archive preservation to
// explicitly supplied current and same-source prior rows. Only policies that
// inspect retained content invoke the caller's optional message loader.
func ReconcileProviderHistory(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
) (HistoryResult, error) {
	result := HistoryResult{Candidate: candidate, Action: HistoryReplace}
	if err := ctx.Err(); err != nil || prior == nil {
		return result, err
	}
	// Loading rows must not change the caller's history input.
	previous := *prior
	prior = &previous
	// Apply source-owned write intent before finalization and content hashing.
	// Immutable projection rows cannot inherit these fields through an upsert.
	if candidate.Session.PreserveSessionName {
		candidate.Session.SessionName = prior.Session.SessionName
		result.Candidate = candidate
		result.PriorContributed = true
	}
	if candidate.Parsed.Session.KeepStoredGroupKey {
		candidate.Session.GroupKey = prior.Session.GroupKey
		result.Candidate = candidate
		result.PriorContributed = true
	}
	agent := candidate.Parsed.Session.Agent
	if agent == "" {
		agent = parser.AgentType(candidate.Session.Agent)
	}
	// Icodemate uses OpenCode storage for its VSCode-extension path and the
	// shared Claude transcript layout for its CLI path, so an icodemate
	// candidate can match both predicates; the file path (not the agent
	// alone) decides which family this candidate belongs to.
	if RestoresPersistedToolResults(agent, candidate.Parsed.Session.File.Path) {
		if IsClaudeFormatTranscript(agent, candidate.Parsed.Session.File.Path) &&
			candidate.Parsed.Session.IsTruncated {
			preserve, err := shouldPreserveTruncatedClaudeArchive(
				ctx, candidate, prior, options,
			)
			if err != nil {
				return HistoryResult{}, err
			}
			if preserve {
				result.Candidate.Session = prior.Session
				result.Candidate.Messages = prior.Messages
				result.Action = HistoryPreserve
				result.PriorContributed = true
				return result, ctx.Err()
			}
		}
		return reconcileClaudePersistedToolResults(
			ctx, candidate, *prior, options, result,
		)
	}
	if IsOpenCodeFormatStorageAgent(agent) {
		preserve, err := shouldPreserveOpenCodeFormatArchive(
			ctx, agent, candidate, prior, options,
		)
		if err != nil {
			return HistoryResult{}, err
		}
		if preserve {
			result.Candidate.Session = prior.Session
			result.Candidate.Messages = prior.Messages
			result.Action = HistoryPreserve
			result.PriorContributed = true
		}
		return result, ctx.Err()
	}

	switch agent {
	case parser.AgentOpenClaw:
		return reconcileOpenClawSQLiteArchive(
			ctx, candidate, *prior, options, result,
		)
	case parser.AgentCodeBuddy:
		if prior.Session.FilePath != nil &&
			RestoresPersistedToolResults(parser.AgentCodeBuddy, *prior.Session.FilePath) {
			result.Candidate.Session = prior.Session
			result.Candidate.Messages = prior.Messages
			result.Action = HistoryPreserve
			result.PriorContributed = true
		}
		return result, ctx.Err()
	case parser.AgentRooCode, parser.AgentKiloLegacy, parser.AgentCline:
		if len(candidate.Messages) != 0 {
			return result, ctx.Err()
		}
		if err := prior.loadMessages(ctx); err != nil {
			return HistoryResult{}, err
		}
		if len(prior.Messages) > 0 {
			result.Candidate.Session = prior.Session
			result.Candidate.Messages = prior.Messages
			result.Action = HistoryPreserve
			result.PriorContributed = true
		}
		return result, ctx.Err()
	case parser.AgentVSCopilot:
		if err := prior.loadMessages(ctx); err != nil {
			return HistoryResult{}, err
		}
		decision := visualStudioCopilotArchiveDecision(
			candidate.Messages, prior.Messages,
		)
		if decision.preserve {
			decision.merged = prior.Messages
		}
		if decision.merged == nil {
			return result, ctx.Err()
		}
		parsedMessages := candidate.Messages
		merged := dropToolResultImagesIfPolicy(decision.merged, options)
		candidate.Messages = merged
		applyVisualStudioCopilotArchiveSessionFields(
			&candidate.Session, &prior.Session, parsedMessages, merged,
		)
		if err := ApplySessionMessageDerivedFieldsContext(
			ctx, &candidate.Session, merged,
			candidate.Parsed.Session.CountsAuthoritative,
		); err != nil {
			return HistoryResult{}, err
		}
		if err := ApplySessionTokenTotalsFromMessagesContext(
			ctx, &candidate.Session, merged,
		); err != nil {
			return HistoryResult{}, err
		}
		result.Candidate = candidate
		result.Action = HistoryMerge
		result.PriorContributed = true
		return result, ctx.Err()
	default:
		return result, ctx.Err()
	}
}

// toolResultEventIdentity ties a current tool_result event to its archived
// counterpart. ToolUseID alone can repeat across a resumed session's
// retries and branch reorders, so Source and Timestamp must agree too.
type toolResultEventIdentity struct {
	toolUseID string
	source    string
	timestamp string
}

// reconcileClaudePersistedToolResults restores, from the archived session,
// any current tool_result event whose persisted-output side file could not
// be resolved while parsing (parser.ParsedToolResult.PersistedOutputUnresolved).
// A flagged current event is matched to its one archived counterpart by
// ToolUseID, Source, and Timestamp all agreeing — never by array position —
// so an incremental dedup collapse or a retry/branch reorder that shifts
// position can never pair the wrong occurrence; no unique match leaves the
// event untouched. A later, unflagged occurrence of the same tool_use_id is
// never touched, so a correction already in the transcript stays the one
// the call's summary reflects. An identity shared by more than one current
// event is ambiguous on the current side too, so none of them is restored;
// this caps every archived occurrence to one restore and keeps a repeated
// identity from multiplying one archived payload.
func reconcileClaudePersistedToolResults(
	ctx context.Context, candidate Candidate, prior PriorSession,
	options ContentOptions, result HistoryResult,
) (HistoryResult, error) {
	flagged := flaggedPersistedToolResultIdentities(candidate.Parsed.Messages)
	if len(flagged) == 0 {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	archived := archivedToolResultEventsByIdentity(prior.Messages)
	currentCounts := currentToolResultIdentityCounts(candidate.Messages)
	type callPos struct{ mi, ci int }
	var touched []callPos
	for mi := range candidate.Messages {
		for ci := range candidate.Messages[mi].ToolCalls {
			call := &candidate.Messages[mi].ToolCalls[ci]
			for ei := range call.ResultEvents {
				if err := ctx.Err(); err != nil {
					return HistoryResult{}, err
				}
				event := &call.ResultEvents[ei]
				key := toolResultEventIdentity{
					toolUseID: event.ToolUseID, source: event.Source,
					timestamp: event.Timestamp,
				}
				if !flagged[key] || currentCounts[key] != 1 {
					continue
				}
				matches := archived[key]
				if len(matches) != 1 {
					continue
				}
				pos := callPos{mi, ci}
				if restoreClaudeToolResultEvent(event, matches[0]) &&
					!slices.Contains(touched, pos) {
					touched = append(touched, pos)
				}
			}
		}
	}
	if len(touched) == 0 {
		return result, ctx.Err()
	}
	// A restored event can reintroduce image bytes the live policy drops, the
	// same risk VSCopilot's own merge above guards against, so reapply the
	// policy here too before anything downstream reads the restored content.
	candidate.Messages = dropToolResultImagesIfPolicy(candidate.Messages, options)
	// Recompute summaries only for restored calls, resolved by position
	// because the policy above may have cloned the messages. A blocked
	// call is only re-blanked: its length was set by the first pass, which
	// saw every event, and recomputing from the now-blank events would
	// overwrite it with the restored event's length.
	for _, pos := range touched {
		call := &candidate.Messages[pos.mi].ToolCalls[pos.ci]
		if options.BlockedResultCategories[call.Category] {
			call.ResultContent = ""
			for k := range call.ResultEvents {
				call.ResultEvents[k].Content = ""
			}
			continue
		}
		if err := pairToolCallResultSummaryContext(
			ctx, call, options.BlockedResultCategories,
		); err != nil {
			return HistoryResult{}, err
		}
	}
	result.Candidate = candidate
	result.Action = HistoryMerge
	result.PriorContributed = true
	return result, ctx.Err()
}

// restoreClaudeToolResultEvent writes archived's content onto event when the
// archive held real text. When the archive held only a length without text
// (an ArchiveContentTranscripts/ArchiveContentUsage policy, or a blocked
// category), event is left alone: restoring a bare length would reproduce
// the same "blank content, kept length" shape the read side already uses to
// mean a deduped summary, and there is no way to tell the two apart later.
// Accepted limit: once the side file for such an event ages out, its
// archived length cannot be recovered on a later reparse; event keeps
// whatever length the current placeholder text itself resolves to, not the
// archived length.
func restoreClaudeToolResultEvent(
	event *db.ToolResultEvent, archived db.ToolResultEvent,
) bool {
	if archived.Content == "" {
		return false
	}
	if event.Content == archived.Content &&
		event.ContentLength == archived.ContentLength {
		return false
	}
	event.Content = archived.Content
	event.ContentLength = archived.ContentLength
	event.RawContentDigest = archived.RawContentDigest
	return true
}

// flaggedPersistedToolResultIdentities returns the identity of every
// current tool_result whose parser flag is set.
func flaggedPersistedToolResultIdentities(
	messages []parser.ParsedMessage,
) map[toolResultEventIdentity]bool {
	var flagged map[toolResultEventIdentity]bool
	for _, message := range messages {
		for _, toolResult := range message.ToolResults {
			if !toolResult.PersistedOutputUnresolved {
				continue
			}
			if flagged == nil {
				flagged = make(map[toolResultEventIdentity]bool)
			}
			flagged[toolResultEventIdentity{
				toolUseID: toolResult.ToolUseID, source: toolResult.Source,
				timestamp: timeutil.Format(message.Timestamp),
			}] = true
		}
	}
	return flagged
}

// currentToolResultIdentityCounts tallies how many current tool_result
// events share each identity.
func currentToolResultIdentityCounts(
	messages []db.Message,
) map[toolResultEventIdentity]int {
	counts := make(map[toolResultEventIdentity]int)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			for _, event := range call.ResultEvents {
				counts[toolResultEventIdentity{
					toolUseID: event.ToolUseID, source: event.Source,
					timestamp: event.Timestamp,
				}]++
			}
		}
	}
	return counts
}

// archivedToolResultEventsByIdentity indexes every archived tool_result
// event by identity. A repeated identity lists every match, so a caller can
// require the match to be unique before restoring from it.
func archivedToolResultEventsByIdentity(
	messages []db.Message,
) map[toolResultEventIdentity][]db.ToolResultEvent {
	var archived map[toolResultEventIdentity][]db.ToolResultEvent
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			for _, event := range call.ResultEvents {
				if archived == nil {
					archived = make(map[toolResultEventIdentity][]db.ToolResultEvent)
				}
				key := toolResultEventIdentity{
					toolUseID: event.ToolUseID, source: event.Source,
					timestamp: event.Timestamp,
				}
				archived[key] = append(archived[key], event)
			}
		}
	}
	return archived
}

// shouldPreserveTruncatedClaudeArchive reports whether a Claude-format parse
// flagged IsTruncated (an incomplete trailing JSON record without a terminating
// newline) would discard archived transcript content after an unchanged prefix.
// Complete edits (IsTruncated == false), diverged prefixes / branch changes,
// longer parses, and equal-length parses that advance the tail message are
// always accepted.
func shouldPreserveTruncatedClaudeArchive(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
) (bool, error) {
	if err := prior.loadMessages(ctx); err != nil {
		return false, err
	}
	if len(prior.Messages) == 0 {
		return false, nil
	}
	cur := candidate.Messages
	prev := prior.Messages
	usageOnly := options.ArchiveContent.UsageOnly()
	if usageOnly || options.ArchiveContent == config.ArchiveContentTranscripts {
		agent := candidate.Parsed.Session.Agent
		if agent == "" {
			agent = parser.AgentType(candidate.Session.Agent)
		}
		policySession := db.Session{Agent: string(agent)}
		_, cur = db.ProjectSessionForStoragePolicy(
			policySession, cur, options.ArchiveContent,
		)
		_, prev = db.ProjectSessionForStoragePolicy(
			policySession, prev, options.ArchiveContent,
		)
	}
	if len(prev) == 0 || len(cur) > len(prev) {
		return false, nil
	}
	if len(cur) == 0 {
		return true, nil
	}
	last := len(cur) - 1
	for i := range last {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !claudePrefixMessageMatches(cur[i], prev[i], usageOnly) {
			return false, nil
		}
	}
	if len(cur) < len(prev) {
		return claudePrefixMessageMatches(cur[last], prev[last], usageOnly) ||
			claudeAssistantStrictlyLessComplete(cur[last], prev[last], usageOnly), nil
	}
	return claudeAssistantStrictlyLessComplete(cur[last], prev[last], usageOnly), nil
}

func claudePrefixMessageMatches(cur, prev db.Message, usageOnly bool) bool {
	if cur.Role != prev.Role ||
		cur.IsSystem != prev.IsSystem ||
		cur.SourceType != prev.SourceType ||
		cur.SourceSubtype != prev.SourceSubtype ||
		cur.Timestamp != prev.Timestamp ||
		cur.ClaudeMessageID != prev.ClaudeMessageID ||
		cur.SourceUUID != prev.SourceUUID {
		return false
	}
	if !claudeMessageUsageEqual(cur, prev) {
		return false
	}
	if !claudeToolCallIdentitiesEqual(cur.ToolCalls, prev.ToolCalls) {
		return false
	}
	if usageOnly {
		return true
	}
	return db.SanitizeUTF8(cur.Content) == db.SanitizeUTF8(prev.Content) &&
		db.SanitizeUTF8(cur.ThinkingText) == db.SanitizeUTF8(prev.ThinkingText)
}

// claudeAssistantStrictlyLessComplete reports whether cur is a strictly earlier
// streaming snapshot of the same Claude assistant message as prev. Every
// monotonic dimension (timestamp, causal parent link, token usage, tool calls,
// dialogue/content, thinking) must show cur is no further along than prev, and
// at least one must show prev is strictly further along so newer snapshots are
// never discarded.
func claudeAssistantStrictlyLessComplete(
	cur, prev db.Message, usageOnly bool,
) bool {
	if cur.Role != string(parser.RoleAssistant) ||
		prev.Role != string(parser.RoleAssistant) ||
		cur.IsSystem != prev.IsSystem ||
		cur.SourceType != prev.SourceType ||
		cur.SourceSubtype != prev.SourceSubtype ||
		cur.ClaudeMessageID == "" ||
		cur.ClaudeMessageID != prev.ClaudeMessageID {
		return false
	}

	strictlyLess := false

	curTS, curTSOK := db.ParseStoredTimestamp(cur.Timestamp)
	prevTS, prevTSOK := db.ParseStoredTimestamp(prev.Timestamp)
	if curTSOK && prevTSOK {
		if curTS.After(prevTS) {
			return false
		}
		if curTS.Before(prevTS) {
			strictlyLess = true
		}
	}

	if cur.SourceParentUUID != "" && cur.SourceParentUUID == prev.SourceUUID {
		return false
	}
	if prev.SourceParentUUID != "" && prev.SourceParentUUID == cur.SourceUUID {
		strictlyLess = true
	}

	curHasCtx, curHasOut := cur.TokenPresence()
	prevHasCtx, prevHasOut := prev.TokenPresence()
	if curHasOut {
		if !prevHasOut || cur.OutputTokens > prev.OutputTokens {
			return false
		}
		if cur.OutputTokens < prev.OutputTokens {
			strictlyLess = true
		}
	} else if prevHasOut {
		strictlyLess = true
	}
	if curHasCtx {
		if !prevHasCtx || cur.ContextTokens > prev.ContextTokens {
			return false
		}
		if cur.ContextTokens < prev.ContextTokens {
			strictlyLess = true
		}
	} else if prevHasCtx {
		strictlyLess = true
	}

	curUsage := usagefacts.ParseTokenUsage(string(cur.TokenUsage))
	prevUsage := usagefacts.ParseTokenUsage(string(prev.TokenUsage))
	if curUsage.InputTokens > prevUsage.InputTokens ||
		curUsage.OutputTokens > prevUsage.OutputTokens ||
		curUsage.ReasoningTokens > prevUsage.ReasoningTokens ||
		curUsage.CacheCreationTokens > prevUsage.CacheCreationTokens ||
		curUsage.CacheCreation1hTokens > prevUsage.CacheCreation1hTokens ||
		curUsage.CacheReadTokens > prevUsage.CacheReadTokens ||
		curUsage.WebSearchRequests > prevUsage.WebSearchRequests {
		return false
	}
	if curUsage.InputTokens < prevUsage.InputTokens ||
		curUsage.OutputTokens < prevUsage.OutputTokens ||
		curUsage.ReasoningTokens < prevUsage.ReasoningTokens ||
		curUsage.CacheCreationTokens < prevUsage.CacheCreationTokens ||
		curUsage.CacheCreation1hTokens < prevUsage.CacheCreation1hTokens ||
		curUsage.CacheReadTokens < prevUsage.CacheReadTokens ||
		curUsage.WebSearchRequests < prevUsage.WebSearchRequests {
		strictlyLess = true
	}
	if curUsage.RecordedCostMicrodollars != nil {
		if prevUsage.RecordedCostMicrodollars == nil ||
			*curUsage.RecordedCostMicrodollars > *prevUsage.RecordedCostMicrodollars {
			return false
		}
		if *curUsage.RecordedCostMicrodollars < *prevUsage.RecordedCostMicrodollars {
			strictlyLess = true
		}
	} else if prevUsage.RecordedCostMicrodollars != nil {
		strictlyLess = true
	}

	if len(cur.ToolCalls) > len(prev.ToolCalls) {
		return false
	}
	for i := range cur.ToolCalls {
		if cur.ToolCalls[i].ToolUseID != prev.ToolCalls[i].ToolUseID ||
			cur.ToolCalls[i].ToolName != prev.ToolCalls[i].ToolName {
			return false
		}
	}
	if len(cur.ToolCalls) < len(prev.ToolCalls) {
		strictlyLess = true
	}

	if !usageOnly {
		if cur.DialogueText != nil && prev.DialogueText != nil {
			curDialogue := db.SanitizeUTF8(*cur.DialogueText)
			prevDialogue := db.SanitizeUTF8(*prev.DialogueText)
			if !strings.HasPrefix(prevDialogue, curDialogue) {
				return false
			}
			if len(curDialogue) < len(prevDialogue) {
				strictlyLess = true
			}
		} else {
			curContent := db.SanitizeUTF8(cur.Content)
			prevContent := db.SanitizeUTF8(prev.Content)
			if !strings.HasPrefix(prevContent, curContent) {
				return false
			}
			if len(curContent) < len(prevContent) {
				strictlyLess = true
			}
		}
		curThinking := db.SanitizeUTF8(cur.ThinkingText)
		prevThinking := db.SanitizeUTF8(prev.ThinkingText)
		if !strings.HasPrefix(prevThinking, curThinking) {
			return false
		}
		if len(curThinking) < len(prevThinking) {
			strictlyLess = true
		}
	}

	return strictlyLess
}

func claudeToolCallIdentitiesEqual(cur, prev []db.ToolCall) bool {
	if len(cur) != len(prev) {
		return false
	}
	for i := range cur {
		if cur[i].ToolUseID != prev[i].ToolUseID || cur[i].ToolName != prev[i].ToolName {
			return false
		}
	}
	return true
}

func claudeMessageUsageEqual(cur, prev db.Message) bool {
	if db.SanitizeUTF8(cur.Model) != db.SanitizeUTF8(prev.Model) {
		return false
	}
	curHasCtx, curHasOut := cur.TokenPresence()
	prevHasCtx, prevHasOut := prev.TokenPresence()
	if curHasOut != prevHasOut || curHasCtx != prevHasCtx {
		return false
	}
	if curHasOut && cur.OutputTokens != prev.OutputTokens {
		return false
	}
	if curHasCtx && cur.ContextTokens != prev.ContextTokens {
		return false
	}
	curUsage := usagefacts.ParseTokenUsage(string(cur.TokenUsage))
	prevUsage := usagefacts.ParseTokenUsage(string(prev.TokenUsage))
	return curUsage.InputTokens == prevUsage.InputTokens &&
		curUsage.OutputTokens == prevUsage.OutputTokens &&
		curUsage.ReasoningTokens == prevUsage.ReasoningTokens &&
		curUsage.CacheCreationTokens == prevUsage.CacheCreationTokens &&
		curUsage.CacheCreation1hTokens == prevUsage.CacheCreation1hTokens &&
		curUsage.CacheReadTokens == prevUsage.CacheReadTokens &&
		curUsage.WebSearchRequests == prevUsage.WebSearchRequests &&
		equalInt64Ptr(curUsage.RecordedCostMicrodollars, prevUsage.RecordedCostMicrodollars)
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

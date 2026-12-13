package ingest

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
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
	case parser.AgentGrok:
		if !parser.IsGrokAgentHostSourcePath(candidate.Parsed.Session.File.Path) {
			if prior.Session.FilePath != nil &&
				parser.IsGrokAgentHostSourcePath(*prior.Session.FilePath) {
				result.Candidate.Session = prior.Session
				result.Candidate.Messages = prior.Messages
				result.Action = HistoryPreserve
				result.PriorContributed = true
			}
			return result, ctx.Err()
		}
		if candidate.Parsed.Session.TranscriptFidelity == parser.TranscriptFidelitySummary {
			return reconcileGrokAgentHostSummaryArchive(ctx, candidate, *prior, options, result)
		}
		if grokMessagesHaveCompactBoundary(candidate.Messages) {
			return reconcileGrokAgentHostCompactionArchive(ctx, candidate, *prior, options, result)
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

func grokMessagesHaveCompactBoundary(messages []db.Message) bool {
	for i := range messages {
		if messages[i].IsCompactBoundary {
			return true
		}
	}
	return false
}

// reconcileGrokAgentHostSummaryArchive retains an archived Grok CLI 2.x
// transcript when a later parse falls back to summary-only metadata (for
// example during refreshes or forced reparses after session.sqlite is absent
// or holds an empty root). Fresh metadata and usage from meta.json/usage.json
// still apply, while retained rows keep transcript fidelity, counts, signals,
// and secret findings intact.
func reconcileGrokAgentHostSummaryArchive(
	ctx context.Context,
	candidate Candidate,
	prior PriorSession,
	options ContentOptions,
	result HistoryResult,
) (HistoryResult, error) {
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 &&
		(!options.ArchiveContent.UsageOnly() ||
			prior.Session.TranscriptFidelity == parser.TranscriptFidelitySummary ||
			prior.Session.MessageCount == 0) {
		return result, ctx.Err()
	}
	if prior.Session.TranscriptFidelity == parser.TranscriptFidelitySummary &&
		len(prior.Messages) <= len(candidate.Messages) {
		return result, ctx.Err()
	}

	merged, _ := ApplyBlockedResultCategories(prior.Messages, options.BlockedResultCategories)
	merged = dropToolResultImagesIfPolicy(merged, options)
	candidate.Messages = merged
	preserveCounts := options.ArchiveContent.UsageOnly() || prior.Session.MessageCount > len(merged)
	applyGrokAgentHostMergedSessionFields(&candidate, &prior.Session, merged, true)
	if preserveCounts {
		candidate.Session.MessageCount = prior.Session.MessageCount
		candidate.Session.UserMessageCount = prior.Session.UserMessageCount
		candidate.Parsed.Session.CountsAuthoritative = true
	}
	if err := ApplySessionMessageDerivedFieldsContext(
		ctx, &candidate.Session, merged, preserveCounts,
	); err != nil {
		return HistoryResult{}, err
	}
	result.Candidate = candidate
	result.Action = HistoryMerge
	result.PriorContributed = true
	return result, ctx.Err()
}

// reconcileGrokAgentHostCompactionArchive stitches a compacted Grok CLI 2.x
// snapshot onto retained pre-compaction messages and renumbers ordinals from 0
// so ordinary sync imports the compaction boundary and post-compaction turns
// without losing archived pre-compaction history.
func reconcileGrokAgentHostCompactionArchive(
	ctx context.Context,
	candidate Candidate,
	prior PriorSession,
	options ContentOptions,
	result HistoryResult,
) (HistoryResult, error) {
	if prior.Session.TranscriptFidelity == parser.TranscriptFidelitySummary {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 {
		return result, ctx.Err()
	}

	firstBoundaryIdx := -1
	for i := range candidate.Messages {
		if candidate.Messages[i].IsCompactBoundary {
			firstBoundaryIdx = i
			break
		}
	}
	if firstBoundaryIdx < 0 {
		return result, ctx.Err()
	}
	boundary := candidate.Messages[firstBoundaryIdx]

	// Locate the same compaction boundary in prior when refreshing an already-
	// compacted session so the post-boundary suffix is replaced idempotently.
	priorBoundaryIdx := -1
	for i := range prior.Messages {
		pm := prior.Messages[i]
		if !pm.IsCompactBoundary {
			continue
		}
		if boundary.SourceUUID != "" && pm.SourceUUID != "" {
			if pm.SourceUUID == boundary.SourceUUID {
				priorBoundaryIdx = i
				break
			}
			continue
		}
		if pm.Content == boundary.Content {
			priorBoundaryIdx = i
			break
		}
	}

	prefix := prior.Messages
	suffix := candidate.Messages
	if priorBoundaryIdx >= 0 {
		prefix = prior.Messages[:priorBoundaryIdx]
		suffix = candidate.Messages[firstBoundaryIdx:]
	}
	if len(prefix) == 0 {
		return result, ctx.Err()
	}

	prefixAllUUIDCounts := make(map[string]int, len(prefix))
	prefixUserUUIDCounts := make(map[string]int, len(prefix))
	replyCounts := make(map[string]int)
	for i := range prefix {
		uuid := prefix[i].SourceUUID
		if uuid == "" {
			continue
		}
		prefixAllUUIDCounts[uuid]++
		if prefix[i].Role == "user" && !prefix[i].IsSystem {
			prefixUserUUIDCounts[uuid]++
		} else if prefix[i].Role == "assistant" {
			base, _, _ := strings.Cut(uuid, "#")
			replyCounts[base]++
		}
	}

	// After a boundary only user prompts are replayed. Keep identical
	// replies and continue the parser's occurrence numbering across the
	// archive join so a pin on the original reply remains unambiguous.
	boundaryOffset := 0
	if priorBoundaryIdx < 0 {
		boundaryOffset = firstBoundaryIdx
	}
	merged := make([]db.Message, 0, len(prefix)+len(suffix))
	merged = append(merged, prefix...)
	for i := range suffix {
		m := suffix[i]
		if m.SourceUUID != "" {
			if i < boundaryOffset {
				if prefixAllUUIDCounts[m.SourceUUID] > 0 {
					prefixAllUUIDCounts[m.SourceUUID]--
					continue
				}
			} else if m.Role == "user" && !m.IsSystem && prefixUserUUIDCounts[m.SourceUUID] > 0 {
				prefixUserUUIDCounts[m.SourceUUID]--
				continue
			}
			if m.Role == "assistant" {
				base, _, _ := strings.Cut(m.SourceUUID, "#")
				replyCounts[base]++
				if n := replyCounts[base]; n > 1 {
					m.SourceUUID = base + "#" + strconv.Itoa(n)
				}
			}
		}
		merged = append(merged, m)
	}
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	merged = dropToolResultImagesIfPolicy(merged, options)
	for i := range merged {
		merged[i].Ordinal = i
		merged[i].SessionID = candidate.Session.ID
	}

	candidate.Messages = merged
	applyGrokAgentHostMergedSessionFields(&candidate, &prior.Session, merged, false)
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, merged, false); err != nil {
		return HistoryResult{}, err
	}
	result.Candidate = candidate
	result.Action = HistoryMerge
	result.PriorContributed = true
	return result, ctx.Err()
}

func applyGrokAgentHostMergedSessionFields(
	candidate *Candidate, prior *db.Session, merged []db.Message, preserveVersion bool,
) {
	if preserveVersion {
		candidate.Session.TranscriptFidelity = prior.TranscriptFidelity
		if prior.SourceVersion != "" {
			candidate.Session.SourceVersion = prior.SourceVersion
		}
	}
	if prior.FirstMessage != nil {
		candidate.Session.FirstMessage = cloneStringPtr(prior.FirstMessage)
	}
	if stringPtrEmpty(candidate.Session.SessionName) && prior.SessionName != nil {
		candidate.Session.SessionName = cloneStringPtr(prior.SessionName)
	}
	if candidate.Session.Cwd == "" && prior.Cwd != "" {
		candidate.Session.Cwd = prior.Cwd
		if candidate.Session.Project == "" || candidate.Session.Project == "unknown" {
			candidate.Session.Project = prior.Project
		}
	}
	candidate.Session.NextOrdinal = max(prior.NextOrdinal, len(merged))
	for _, m := range slices.Backward(merged) {
		if m.SourceUUID != "" {
			candidate.Session.LastEntryUUID = new(m.SourceUUID)
			break
		}
	}
	candidate.Session.StartedAt = earlierSessionTime(prior.StartedAt, candidate.Session.StartedAt)
	candidate.Session.EndedAt = laterSessionTime(prior.EndedAt, candidate.Session.EndedAt)
	candidate.Parsed.Session.CountsAuthoritative = false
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

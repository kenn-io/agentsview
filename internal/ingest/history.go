package ingest

import (
	"context"
	"encoding/json/v2"
	"reflect"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/config"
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
	// A torn Claude rewrite must not discard a same-source archived tail.
	if agent == parser.AgentClaude && candidate.Parsed.Session.IsTruncated {
		_, projected := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages, options.ArchiveContent)
		if err := prior.loadMessages(ctx); err != nil {
			return HistoryResult{}, err
		}
		prior.LoadMessages = nil
		if claudeIncompleteLosesHistory(ctx, projected, prior.Messages, candidate.Parsed.Session.File.Size, prior.Session.FileSize, options.ArchiveContent) {
			result.Candidate.Session = prior.Session
			result.Candidate.Messages = prior.Messages
			result.Action = HistoryPreserve
			result.PriorContributed = true
			return result, ctx.Err()
		}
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

// claudeIncompleteLosesHistory compares the retained prefix before treating a
// truncated parse as a replacement. A shorter source and stable tool identities
// provide evidence when rendered tool input makes text prefixes incomparable.
func claudeIncompleteLosesHistory(ctx context.Context, current, prior []db.Message, size int64, oldSize *int64, policy config.ArchiveContent) bool {
	if len(current) > len(prior) {
		return false
	}
	shrunk := oldSize != nil && size < *oldSize
	lost := len(current) < len(prior)
	for i, raw := range current {
		if ctx.Err() != nil {
			return false
		}
		msg, old := sanitizedForArchiveCompare(raw), prior[i]
		if msg.Role != old.Role {
			return false
		}
		last := i == len(current)-1
		if msg.Content == old.Content && msg.SourceUUID == old.SourceUUID {
			if ((shrunk || oldSize == nil) && claudeMissingResults(ctx, msg, old)) || (shrunk && msg.OutputTokens < old.OutputTokens) {
				lost = true
			}
			continue
		}
		if !last || msg.ClaudeMessageID == "" || msg.ClaudeMessageID != old.ClaudeMessageID {
			return false
		}
		prefix := strings.HasPrefix(old.Content, msg.Content)
		if shrunk && policy == config.ArchiveContentTranscripts && len(msg.ToolCalls) > 0 && msg.DialogueText != nil && old.DialogueText != nil {
			prefix = claudeToolPrefix(ctx, msg, old, policy)
		} else if !prefix && shrunk {
			prefix = claudeToolPrefix(ctx, msg, old, policy)
		}
		if !prefix {
			return false
		}
		if len(msg.Content) < len(old.Content) || ((shrunk || oldSize == nil) && claudeMissingResults(ctx, msg, old)) {
			lost = true
		}
		if msg.SourceUUID != old.SourceUUID && msg.SourceUUID != "" && old.SourceUUID != "" {
			// Usage distinguishes an advancing append from an earlier snapshot.
			if msg.OutputTokens < old.OutputTokens {
				lost = true
			} else if msg.OutputTokens == old.OutputTokens && (shrunk || oldSize == nil) {
				lost = true
			}
		}
	}
	return lost
}

func claudeMissingResults(ctx context.Context, current, prior db.Message) bool {
	calls := make(map[string]db.ToolCall, len(current.ToolCalls))
	for _, call := range current.ToolCalls {
		if ctx.Err() != nil {
			return false
		}
		if call.ToolUseID != "" {
			if prev, ok := calls[call.ToolUseID]; ok {
				call.ResultContentLength = min(call.ResultContentLength, prev.ResultContentLength)
				if len(prev.ResultEvents) < len(call.ResultEvents) {
					call.ResultEvents = prev.ResultEvents
				}
			}
			calls[call.ToolUseID] = call
		}
	}
	for _, old := range prior.ToolCalls {
		if ctx.Err() != nil {
			return false
		}
		if call, ok := calls[old.ToolUseID]; ok &&
			(old.ResultContentLength > call.ResultContentLength || len(old.ResultEvents) > len(call.ResultEvents)) {
			return true
		}
	}
	return false
}

func claudeToolPrefix(ctx context.Context, current, prior db.Message, policy config.ArchiveContent) bool {
	if len(current.ToolCalls) == 0 || len(current.ToolCalls) > len(prior.ToolCalls) {
		return false
	}
	for i, call := range current.ToolCalls {
		if ctx.Err() != nil {
			return false
		}
		old := prior.ToolCalls[i]
		if call.ToolUseID == "" || call.ToolUseID != old.ToolUseID || call.ToolName != old.ToolName ||
			call.FilePath != old.FilePath || !claudeInputPrefix(call.InputJSON, old.InputJSON) {
			return false
		}
	}
	if policy == config.ArchiveContentTranscripts && current.DialogueText != nil && prior.DialogueText != nil {
		return strings.HasPrefix(*prior.DialogueText, *current.DialogueText)
	}
	// Rendered tool input may change in the middle of a cumulative response.
	name := current.ToolCalls[0].ToolName
	if name == "" {
		return false
	}
	a := strings.Index(current.Content, parser.ToolUseRendering(name, current.ToolCalls[0].InputJSON))
	b := strings.Index(prior.Content, parser.ToolUseRendering(name, prior.ToolCalls[0].InputJSON))
	return a >= 0 && b >= 0 && strings.HasPrefix(strings.TrimSpace(prior.Content[:b]), strings.TrimSpace(current.Content[:a]))
}

// Streaming tool inputs add fields and extend strings across snapshots.
func claudeInputPrefix(current, prior string) bool {
	if current == "" || prior == "" {
		return current == prior
	}
	var a, b any
	if json.Unmarshal([]byte(current), &a) != nil || json.Unmarshal([]byte(prior), &b) != nil {
		return false
	}
	return claudeValuePrefix(a, b)
}

func claudeValuePrefix(current, prior any) bool {
	switch a := current.(type) {
	case string:
		b, ok := prior.(string)
		return ok && strings.HasPrefix(b, a)
	case map[string]any:
		b, ok := prior.(map[string]any)
		if !ok {
			return false
		}
		for key, value := range a {
			other, exists := b[key]
			if !exists || !claudeValuePrefix(value, other) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(current, prior)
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

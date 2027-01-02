package ingest

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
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

// IsEmptiedTranscript identifies message-free parses that need the saved
// transcript. Codex forks reconcile their own history after trimming replay.
func IsEmptiedTranscript(c Candidate) bool {
	s := c.Parsed.Session
	if len(c.Messages) != 0 || s.CodexFork != nil || s.HasOpenClawStrippedNavigation {
		return false
	}
	agent := cmp.Or(s.Agent, parser.AgentType(c.Session.Agent))
	switch agent {
	case parser.AgentHermes, parser.AgentAugureDesktop:
		// Database rollbacks can come from Windows clients on a Unix host.
		_, _, member := parser.ParseVirtualSourcePathForBase(strings.ReplaceAll(s.File.Path, `\`, "/"), "state.db")
		return !member
	case parser.AgentFactory, parser.AgentCodeBuddy, parser.AgentGrok, parser.AgentJunie, parser.AgentTau:
		return false
	default:
		return true
	}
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
	if agent == parser.AgentQwenPaw && candidate.Parsed.Session.SourceVersion == "qwenpaw-2" {
		if err := prior.loadMessages(ctx); err != nil {
			return HistoryResult{}, err
		}
		return mergeQwenPawHistory(ctx, candidate, prior, options)
	}
	if IsEmptiedTranscript(candidate) {
		emptied := prior.Session.NextOrdinal > 0 || (candidate.Session.MessageCount == 0 && prior.Session.MessageCount > 0 &&
			agent != parser.AgentCodebuff && agent != parser.AgentFreebuff)
		var err error
		if !emptied {
			err = prior.loadMessages(ctx)
		}
		if emptied || err != nil || len(prior.Messages) > 0 {
			if err == nil && agent == parser.AgentPrimeAgent {
				return reconcileTruncatedPrimeArchive(ctx, candidate, prior, options, nil)
			}
			result.Candidate.Session, result.Candidate.Messages = prior.Session, prior.Messages
			result.Action, result.PriorContributed = HistoryPreserve, true
			return result, cmp.Or(err, ctx.Err())
		}
	}
	if agent == parser.AgentPrimeAgent {
		return reconcilePrimeArchiveHistory(ctx, candidate, prior, options)
	}
	// Icodemate uses OpenCode storage for its VSCode-extension path and the
	// shared Claude transcript layout for its CLI path, so an icodemate
	// candidate can match both predicates; the file path (not the agent
	// alone) decides which family this candidate belongs to.
	if RestoresPersistedToolResults(agent, candidate.Parsed.Session.File.Path) {
		if IsClaudeFormatTranscript(agent, candidate.Parsed.Session.File.Path) &&
			candidate.Parsed.Session.IsTruncated {
			preserve, err := shouldPreserveTruncatedClaudeArchive(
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
	case parser.AgentForge, parser.AgentDeepSeekTUI:
		return reconcileCompactionHistory(ctx, agent, candidate, *prior, options, result)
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
		return reconcileGrokAgentHostTranscript(ctx, candidate, *prior, options, result)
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
		merged := decision.merged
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

// reconcileGrokAgentHostTranscript matches legacy pins on migration. Only
// compacted snapshots need to retain unmatched pre-compaction messages.
func reconcileGrokAgentHostTranscript(
	ctx context.Context,
	candidate Candidate,
	prior PriorSession,
	options ContentOptions,
	result HistoryResult,
) (HistoryResult, error) {
	if prior.Session.TranscriptFidelity == parser.TranscriptFidelitySummary {
		return result, ctx.Err()
	}
	compacted := slices.ContainsFunc(candidate.Messages, func(m db.Message) bool { return m.IsCompactBoundary })
	if !compacted && prior.Session.SourceVersion != "grok-chat-v1" {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 {
		return result, ctx.Err()
	}

	// A previous import may start at a later summary. Replace the tail
	// from the first shared summary, including anything newly recovered
	// before it. Without a shared summary only the first segment overlaps.
	fresh := candidate.Messages
	boundaries := make(map[string]int)
	cut := len(fresh)
	for i, m := range fresh {
		if m.IsCompactBoundary {
			cut = min(cut, i)
			boundaries[m.SourceUUID] = i
		}
	}
	prefix := prior.Messages
	for i, m := range prefix {
		if at, ok := boundaries[m.SourceUUID]; m.IsCompactBoundary && ok {
			prefix, cut = prefix[:i], at
			break
		}
	}
	if len(prefix) == 0 {
		return result, ctx.Err()
	}

	// Prefer fresh rows (including completed tools) at each overlap.
	// Legacy rows lack blob IDs. Match their stored text in order, once
	// per occurrence, retaining any archive-only rows between matches.
	byID := make(map[string]int, cut)
	type textKey struct{ role, content string }
	byText := make(map[textKey][]int)
	legacy := !options.ArchiveContent.UsageOnly() && slices.ContainsFunc(prefix, func(m db.Message) bool { return m.SourceUUID == "" })
	// Match the stored rendering (which may omit tool arguments), but
	// keep the original rows for ingestion and pin restoration.
	match, stored := fresh[:cut], prefix
	if legacy {
		_, match = db.ProjectSessionForStoragePolicy(candidate.Session, match, options.ArchiveContent)
		_, stored = db.ProjectSessionForStoragePolicy(prior.Session, prefix, options.ArchiveContent)
	}
	for i, m := range match {
		byID[m.SourceUUID] = i
		if legacy {
			key := textKey{m.Role, db.SanitizeUTF8(m.Content)}
			byText[key] = append(byText[key], i)
		}
	}
	var merged []db.Message
	if compacted {
		merged = make([]db.Message, 0, len(fresh))
	}
	next := 0
	for i := range stored {
		old := prefix[i]
		at, found := byID[old.SourceUUID]
		if old.SourceUUID == "" {
			if options.ArchiveContent.UsageOnly() && cut > 0 {
				continue // 1.x usage rows have neither text nor identity.
			}
			key := textKey{old.Role, stored[i].Content}
			positions := byText[key]
			for len(positions) > 0 && positions[0] < next {
				positions = positions[1:]
			}
			byText[key] = positions
			found = false
			if len(positions) > 0 {
				at, found = positions[0], true
			}
		}
		if found && at >= next {
			if old.SourceUUID == "" && !old.IsSystem {
				db.SetLegacyPinOrdinal(&fresh[at], old.Ordinal)
				if old.Content != stored[i].Content {
					fresh[at].PriorContent = old.Content
				}
			}
			if compacted {
				merged = append(merged, fresh[next:at+1]...)
			}
			next = at + 1
		} else if compacted {
			merged = append(merged, old)
		}
	}
	if !compacted {
		return result, ctx.Err()
	}
	merged = append(merged, fresh[next:cut]...)

	// A shortened snapshot can replay an old prompt after the summary.
	// Identical replies are separate occurrences, including across a join.
	prompts := make(map[string]bool)
	replies := make(map[string]int)
	for _, m := range merged {
		if m.Role == "user" && !m.IsSystem {
			prompts[m.SourceUUID] = true
		} else if m.Role == "assistant" {
			base, _, _ := strings.Cut(m.SourceUUID, "#")
			replies[base]++
		}
	}
	for _, m := range fresh[cut:] {
		if m.Role == "user" && !m.IsSystem && prompts[m.SourceUUID] {
			continue
		}
		if m.Role == "assistant" && m.SourceUUID != "" {
			base, _, _ := strings.Cut(m.SourceUUID, "#")
			replies[base]++
			if n := replies[base]; n > 1 {
				m.SourceUUID = base + "#" + strconv.Itoa(n)
			}
		}
		merged = append(merged, m)
	}
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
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
	// Recompute summaries only for restored calls, resolved by position
	// because blocking above may have cloned the messages. A blocked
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
// longer parses, and equal-length parses whose file grew are always accepted.
func shouldPreserveTruncatedClaudeArchive(
	ctx context.Context,
	agent parser.AgentType,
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
	if options.ArchiveContent.OmitsToolContent() {
		policySession := db.Session{Agent: string(agent)}
		_, cur = db.ProjectSessionForStoragePolicy(
			policySession, cur, options.ArchiveContent,
		)
		_, prev = db.ProjectSessionForStoragePolicy(
			policySession, prev, options.ArchiveContent,
		)
	}
	// The candidate's prompt images were already dropped when it was read.
	if options.ToolResultImages == config.ToolResultImagesDrop {
		prev = db.StripUserMessageImages(prev)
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
	curSize := claudeCandidateFileSize(candidate)
	prevSize := derefInt64(prior.Session.FileSize)
	shorterFile := curSize > 0 && prevSize > 0 && curSize < prevSize
	tailMatch := claudePrefixMessageMatches(cur[last], prev[last], usageOnly)
	if len(cur) < len(prev) {
		return tailMatch || (shorterFile && claudeSameAssistantResponse(cur[last], prev[last])), nil
	}
	return shorterFile && (tailMatch || claudeSameAssistantResponse(cur[last], prev[last])), nil
}

func claudeCandidateFileSize(candidate Candidate) int64 {
	if candidate.Parsed.Session.File.Size > 0 {
		return candidate.Parsed.Session.File.Size
	}
	return derefInt64(candidate.Session.FileSize)
}

func claudeToolCallSameIdentity(a, b db.ToolCall) bool {
	return a.ToolUseID == b.ToolUseID && a.ToolName == b.ToolName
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
	if !claudePrefixUsageMatches(cur, prev) {
		return false
	}
	if !slices.EqualFunc(cur.ToolCalls, prev.ToolCalls, claudeToolCallSameIdentity) {
		return false
	}
	if usageOnly {
		return true
	}
	// Standalone tool output can expire independently of the surrounding
	// dialogue. Its envelope and usage above still identify the row.
	if prev.Content == "" && prev.ToolPayloadStripped() && len(prev.ToolCalls) == 0 {
		cur.Content = ""
	}
	return db.SanitizeUTF8(cur.Content) == db.SanitizeUTF8(prev.Content) &&
		db.SanitizeUTF8(cur.ThinkingText) == db.SanitizeUTF8(prev.ThinkingText)
}

// claudeSameAssistantResponse reports whether cur and prev belong to the same
// Claude assistant response (matching non-empty message.id and envelope).
// Paired with curSize < prevSize, this recognizes a shorter truncated rewrite
// that stopped inside the archived tail response.
func claudeSameAssistantResponse(cur, prev db.Message) bool {
	return cur.Role == string(parser.RoleAssistant) &&
		prev.Role == string(parser.RoleAssistant) &&
		cur.IsSystem == prev.IsSystem &&
		cur.SourceType == prev.SourceType &&
		cur.SourceSubtype == prev.SourceSubtype &&
		cur.ClaudeMessageID != "" &&
		cur.ClaudeMessageID == prev.ClaudeMessageID
}

// claudePrefixUsageMatches reports whether cur's token usage matches prev's.
// WebSearchRequests allows cur <= prev because Claude annotates response-wide
// search totals from later tool_result lines; a truncated rewrite cut off
// before a later WebSearch result lowers the count on earlier unchanged
// messages of the same response.
func claudePrefixUsageMatches(cur, prev db.Message) bool {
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
		curUsage.CacheCreationTokens == prevUsage.CacheCreationTokens &&
		curUsage.CacheCreation1hTokens == prevUsage.CacheCreation1hTokens &&
		curUsage.CacheReadTokens == prevUsage.CacheReadTokens &&
		curUsage.WebSearchRequests <= prevUsage.WebSearchRequests
}

func qwenPawOutputLength(call db.ToolCall) int {
	if strings.HasPrefix(call.ResultContent, "[scroll folded]") {
		return 0
	}
	return call.ResultContentLength
}

func restoreQwenPawToolOutputs(old db.Message, fresh *db.Message) {
	calls := slices.Clone(old.ToolCalls)
	for _, call := range fresh.ToolCalls {
		i := slices.IndexFunc(calls, func(c db.ToolCall) bool { return c.ToolUseID == call.ToolUseID })
		if i < 0 {
			calls = append(calls, call)
		} else {
			// A cleared body still records its length. Keep that metadata
			// for folded output, but never replace a real result with it.
			if old, n := calls[i], qwenPawOutputLength(call); (old.ResultContent != "" || n == 0) && qwenPawOutputLength(old) > n {
				call.ResultContent, call.ResultContentLength, call.ResultEvents = old.ResultContent, old.ResultContentLength, old.ResultEvents
			}
			calls[i] = call
		}
	}
	fresh.ToolCalls = calls
	fresh.HasToolUse = len(calls) > 0
}

// restoreQwenPawContent keeps what a compacted copy of a message dropped.
func restoreQwenPawContent(old db.Message, fresh *db.Message) {
	restoreQwenPawToolOutputs(old, fresh)
	fresh.ThinkingText = joinQwenPawText(old.ThinkingText, db.SanitizeUTF8(fresh.ThinkingText))
	fresh.HasThinking = fresh.HasThinking || old.HasThinking
	if old.SourceUUID == "" {
		return
	}
	fresh.Content = joinQwenPawText(old.Content, db.SanitizeUTF8(fresh.Content))
	fresh.ContentLength = len(fresh.Content)
}

// joinQwenPawText joins saved and fresh on the lines ending one and starting
// the other. A value that contains the other replaces it; empty keeps saved.
func joinQwenPawText(saved, fresh string) string {
	if strings.Contains(saved, fresh) {
		return saved
	}
	if strings.Contains(fresh, saved) || matchesQwenPawLines(saved, fresh) {
		return fresh
	}
	old, lines := strings.Split(saved, "\n"), strings.Split(fresh, "\n")
	overlap := min(len(old), len(lines))
	for overlap > 0 && !slices.Equal(old[len(old)-overlap:], lines[:overlap]) {
		overlap--
	}
	return strings.Join(append(old, lines[overlap:]...), "\n")
}

func qwenPawFirstMessage(messages []db.Message, fallback *string) *string {
	for _, m := range messages {
		if m.Role == "user" && !m.IsSystem && strings.TrimSpace(m.Content) != "" {
			return new(stringutil.TruncateRunes(m.Content, 300, ""))
		}
	}
	return cloneStringPtr(fallback)
}

func matchesQwenPawLines(saved, converted string) bool {
	if saved == converted || saved == "" {
		return true
	}
	lines := strings.Split(saved, "\n")
	for line := range strings.SplitSeq(converted, "\n") {
		if line == lines[0] {
			lines = lines[1:]
			if len(lines) == 0 {
				return true
			}
		}
	}
	return false
}

// QwenPaw 2 saves a sliding window. Keep gaps in the archive, replacing
// each overlapping message with its latest version.
func mergeQwenPawHistory(ctx context.Context, candidate Candidate, prior *PriorSession, options ContentOptions) (HistoryResult, error) {
	fresh := candidate.Messages
	byID := make(map[string]int, len(fresh))
	for i, m := range fresh {
		byID[m.SourceUUID] = i
	}
	usageOnly := options.ArchiveContent.UsageOnly()
	merged := make([]db.Message, 0, max(len(prior.Messages), len(fresh)))
	next := 0
	sameToolID := func(a, b db.ToolCall) bool { return a.ToolUseID == b.ToolUseID }
	for i, old := range prior.Messages {
		at, found := byID[old.SourceUUID]
		if old.SourceUUID == "" {
			at = next + slices.IndexFunc(fresh[next:], func(m db.Message) bool {
				if old.Timestamp == "" || m.Timestamp != old.Timestamp || m.Role != old.Role {
					return false
				}
				// Only the first 2.x conversion rewrites lines of ID-less rows.
				return usageOnly || (old.Content == db.SanitizeUTF8(m.Content) || prior.Session.SourceVersion != "qwenpaw-2" && matchesQwenPawLines(old.Content, db.SanitizeUTF8(m.Content))) &&
					slices.EqualFunc(old.ToolCalls, m.ToolCalls, sameToolID)
			})
			found = at >= next
			// Leave a partial match for a later archived row that matches exactly.
			if found && !usageOnly {
				m := fresh[at]
				content := db.SanitizeUTF8(m.Content)
				if old.Content != content {
					found = !slices.ContainsFunc(prior.Messages[i+1:], func(row db.Message) bool {
						return row.SourceUUID == "" && row.Timestamp == m.Timestamp && row.Role == m.Role && row.Content == content &&
							slices.EqualFunc(row.ToolCalls, m.ToolCalls, sameToolID)
					})
				}
			}
			if found {
				db.SetLegacyPinOrdinal(&fresh[at], old.Ordinal)
				if fresh[at].Content != old.Content {
					fresh[at].PriorContent = old.Content
				}
			}
		}
		if !found {
			merged = append(merged, old)
		} else if at >= next {
			if !usageOnly {
				restoreQwenPawContent(old, &fresh[at])
			}
			merged = append(merged, fresh[next:at+1]...)
			next = at + 1
		}
	}
	merged = append(merged, fresh[next:]...)
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
	}
	candidate.Messages = merged
	session := &candidate.Session
	session.StartedAt = earlierSessionTime(prior.Session.StartedAt, session.StartedAt)
	session.EndedAt = laterSessionTime(prior.Session.EndedAt, session.EndedAt)
	session.FirstMessage = qwenPawFirstMessage(merged, cmp.Or(prior.Session.FirstMessage, session.FirstMessage))
	if usageOnly {
		// Usage archives omit user rows, so merged rows give only a lower bound.
		total, users := prior.Session.MessageCount, prior.Session.UserMessageCount
		for _, m := range fresh {
			if prior.Session.EndedAt == nil || !sessionTimeAfter(&m.Timestamp, prior.Session.EndedAt) {
				continue
			}
			total++
			if m.Role == "user" && !m.IsSystem {
				users++
			}
		}
		session.MessageCount = max(total, session.MessageCount, len(merged))
		session.UserMessageCount = max(users, session.UserMessageCount)
		candidate.Parsed.Session.CountsAuthoritative = true
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, session, merged, usageOnly); err != nil {
		return HistoryResult{}, err
	}
	return HistoryResult{Candidate: candidate, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
}

func primeMessagesMatch(priorMsg, candMsg db.Message, usageOnly, isSubagent bool) bool {
	if priorMsg.Role != candMsg.Role {
		return false
	}
	if priorMsg.SourceUUID != "" && candMsg.SourceUUID != "" {
		if priorMsg.SourceUUID != candMsg.SourceUUID {
			return false
		}
		if priorMsg.Timestamp != "" && candMsg.Timestamp != "" && priorMsg.Timestamp != candMsg.Timestamp {
			return false
		}
		return true
	}
	if priorMsg.Timestamp != candMsg.Timestamp {
		return false
	}
	if !usageOnly && priorMsg.Content != candMsg.Content {
		return false
	}
	if usageOnly && isSubagent && priorMsg.Role == "assistant" {
		pu := parser.ParsePrimeTokenUsageJSON(priorMsg.TokenUsage)
		cu := parser.ParsePrimeTokenUsageJSON(candMsg.TokenUsage)
		if pu.NonZero() && cu.NonZero() && pu != cu {
			return false
		}
	}
	return true
}

func primeTokenUsageMax(a, b parser.PrimeTokenUsage) parser.PrimeTokenUsage {
	return parser.PrimeTokenUsage{
		Input:      max(a.Input, b.Input),
		Output:     max(a.Output, b.Output),
		CacheRead:  max(a.CacheRead, b.CacheRead),
		CacheWrite: max(a.CacheWrite, b.CacheWrite),
	}
}

func marshalPrimeTokenUsageJSON(u parser.PrimeTokenUsage) []byte {
	normalized := map[string]int64{
		"input_tokens":                u.Input,
		"output_tokens":               u.Output,
		"cache_read_input_tokens":     u.CacheRead,
		"cache_creation_input_tokens": u.CacheWrite,
	}
	j, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return nil
	}
	return j
}

func applyPrimeTokenUsageToDBMessage(msg *db.Message, u parser.PrimeTokenUsage) {
	msg.TokenUsage = marshalPrimeTokenUsageJSON(u)
	msg.OutputTokens = int(u.Output)
	msg.HasOutputTokens = true
	msg.ContextTokens = int(u.Input + u.CacheRead + u.CacheWrite)
	msg.HasContextTokens = true
}

func applyPrimeTokenUsageToParsedMessage(msg *parser.ParsedMessage, u parser.PrimeTokenUsage) {
	msg.TokenUsage = marshalPrimeTokenUsageJSON(u)
	msg.OutputTokens = int(u.Output)
	msg.HasOutputTokens = true
	msg.ContextTokens = int(u.Input + u.CacheRead + u.CacheWrite)
	msg.HasContextTokens = true
}

// primeRetargetedUsageByTarget returns, per target message ID, the amount of
// on-disk attributed usage that was already archived in stored on another
// target (for example when a removed turn's attribution record was retargeted
// onto a surviving earlier turn). Subtracting this before taking componentwise
// max prevents double-counting the archived attribution on both turns.
func primeRetargetedUsageByTarget(stored, disk parser.PrimeParentAttribution) map[string]parser.PrimeTokenUsage {
	if !stored.TotalDelta.NonZero() || !disk.TotalDelta.NonZero() {
		return nil
	}
	for _, se := range stored.Entries {
		if se.TargetID == "" {
			return nil
		}
	}
	diskByTarget := make(map[string]parser.PrimeTokenUsage)
	for _, de := range disk.Entries {
		if de.TargetID != "" {
			diskByTarget[de.TargetID] = diskByTarget[de.TargetID].Add(de.Usage)
		}
	}
	if len(diskByTarget) == 0 {
		return nil
	}
	storedByTarget := make(map[string]parser.PrimeTokenUsage)
	for _, se := range stored.Entries {
		storedByTarget[se.TargetID] = storedByTarget[se.TargetID].Add(se.Usage)
	}
	newByTarget := make(map[string]parser.PrimeTokenUsage)
	for _, ne := range parser.PrimeNewDiskAttributionEntries(stored, disk) {
		if ne.TargetID != "" {
			newByTarget[ne.TargetID] = newByTarget[ne.TargetID].Add(ne.Usage)
		}
	}
	var retargeted map[string]parser.PrimeTokenUsage
	for tid, du := range diskByTarget {
		r := du.SubClamped(storedByTarget[tid]).SubClamped(newByTarget[tid])
		if r.NonZero() {
			if retargeted == nil {
				retargeted = make(map[string]parser.PrimeTokenUsage)
			}
			retargeted[tid] = r
		}
	}
	return retargeted
}

func reconcilePrimeArchiveHistory(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
) (HistoryResult, error) {
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	usageOnly := options.ArchiveContent == config.ArchiveContentUsage
	isSubagent := candidate.Session.RelationshipType == string(parser.RelSubagent)

	priorMatched := make([]bool, len(prior.Messages))
	candMatched := make([]bool, len(candidate.Messages))
	priorForCand := make([]int, len(candidate.Messages))
	for i := range priorForCand {
		priorForCand[i] = -1
	}
	for pi, pm := range prior.Messages {
		for ci, cm := range candidate.Messages {
			if candMatched[ci] {
				continue
			}
			if primeMessagesMatch(pm, cm, usageOnly, isSubagent) {
				priorMatched[pi] = true
				candMatched[ci] = true
				priorForCand[ci] = pi
				break
			}
		}
	}

	missingPrior := 0
	for _, matched := range priorMatched {
		if !matched {
			missingPrior++
		}
	}

	var newCandIndexes []int
	for ci, cm := range candidate.Messages {
		if candMatched[ci] {
			continue
		}
		if usageOnly && cm.Role != "assistant" {
			continue
		}
		newCandIndexes = append(newCandIndexes, ci)
	}

	// Pure truncation (archived messages missing, no genuinely new replies):
	// preserve the archived transcript (and for children, apply any newly
	// matched archived parent attribution without overwriting archived rows;
	// for parents, merge any new disk attributions targeting surviving turns).
	if (missingPrior > 0 || candidate.Session.MessageCount < prior.Session.MessageCount) &&
		len(newCandIndexes) == 0 {
		return reconcileTruncatedPrimeArchive(ctx, candidate, prior, options, priorForCand)
	}

	// Divergent rewrite (archived messages missing AND genuinely new replies
	// appended, such as truncation followed by a different reply restoring the
	// original message count): keep all archived messages and append only the
	// new unmatched replies with fresh sequential ordinals.
	if missingPrior > 0 && len(newCandIndexes) > 0 {
		merged := candidate
		merged.Session = prior.Session
		merged.Session.FileSize = candidate.Session.FileSize
		merged.Session.FileMtime = candidate.Session.FileMtime
		merged.Session.FileHash = candidate.Session.FileHash
		if candidate.Session.EndedAt != nil &&
			(merged.Session.EndedAt == nil || *candidate.Session.EndedAt > *merged.Session.EndedAt) {
			ended := *candidate.Session.EndedAt
			merged.Session.EndedAt = &ended
		}
		merged.Messages = slices.Clone(prior.Messages)
		nextOrd := prior.Session.NextOrdinal
		for _, m := range merged.Messages {
			if m.Ordinal >= nextOrd {
				nextOrd = m.Ordinal + 1
			}
		}

		priorOrds, priorUsage, priorPerOrd, _, priorHasChildAttr := parser.ParsePrimeChildAttributionDetails(prior.Session.SourceVersion)
		candOrds, _, candAll, candHasChildAttr := parser.ParsePrimeChildAttributionSourceVersion(candidate.Session.SourceVersion)
		origByOrd := make(map[int]parser.PrimeChildOriginalMessageUsage, len(candidate.Parsed.Session.PrimeChildOriginalUsage))
		for _, orig := range candidate.Parsed.Session.PrimeChildOriginalUsage {
			origByOrd[orig.Ordinal] = orig
		}
		var allOrds []int
		for ord := range priorOrds {
			allOrds = append(allOrds, ord)
		}
		allPerOrd := make(map[int]parser.PrimeTokenUsage, len(priorPerOrd))
		maps.Copy(allPerOrd, priorPerOrd)
		totalSuppressed := priorUsage
		newSuppressed := false

		var storedAttr, diskAttr parser.PrimeParentAttribution
		var hasStored bool
		if !isSubagent {
			storedAttr, hasStored = parser.ParsePrimeParentAttributionSourceVersion(prior.Session.SourceVersion)
			if candidate.Parsed.Session.PrimeAttribution != nil {
				diskAttr = *candidate.Parsed.Session.PrimeAttribution
			}
		}
		retargetedByTarget := primeRetargetedUsageByTarget(storedAttr, diskAttr)

		var gainedOverPrior parser.PrimeTokenUsage
		gainedByIdx := make(map[int]parser.PrimeTokenUsage)
		matchedIdxByUUID := make(map[string]int)
		parentTargetIdx := -1
		parentFallbackIdx := -1
		if !isSubagent {
			for ci, pi := range priorForCand {
				if pi < 0 || merged.Messages[pi].Role != "assistant" {
					continue
				}
				if merged.Messages[pi].SourceUUID != "" {
					matchedIdxByUUID[merged.Messages[pi].SourceUUID] = pi
				}
				if parentFallbackIdx < 0 {
					parentFallbackIdx = pi
				}
				pmUsage := parser.ParsePrimeTokenUsageJSON(merged.Messages[pi].TokenUsage)
				cmUsage := parser.ParsePrimeTokenUsageJSON(candidate.Messages[ci].TokenUsage)
				if r, ok := retargetedByTarget[merged.Messages[pi].SourceUUID]; ok {
					cmUsage = cmUsage.SubClamped(r)
				}
				maxUsage := primeTokenUsageMax(pmUsage, cmUsage)
				if maxUsage != pmUsage {
					delta := maxUsage.SubClamped(pmUsage)
					gainedOverPrior = gainedOverPrior.Add(delta)
					gainedByIdx[pi] = gainedByIdx[pi].Add(delta)
					applyPrimeTokenUsageToDBMessage(&merged.Messages[pi], maxUsage)
					if parentTargetIdx < 0 {
						parentTargetIdx = pi
					}
				} else if cmUsage != pmUsage && parentTargetIdx < 0 {
					parentTargetIdx = pi
				}
			}
		}

		var newAsstUsages []parser.PrimeTokenUsage
		newAsstUUIDs := make(map[string]struct{})
		for _, ci := range newCandIndexes {
			cm := candidate.Messages[ci]
			if !isSubagent && cm.Role == "assistant" {
				if u := parser.ParsePrimeTokenUsageJSON(cm.TokenUsage); u.NonZero() {
					newAsstUsages = append(newAsstUsages, u)
				}
				if cm.SourceUUID != "" {
					newAsstUUIDs[cm.SourceUUID] = struct{}{}
				}
			}
			origOrd := cm.Ordinal
			cm.Ordinal = nextOrd
			nextOrd++
			if isSubagent && candHasChildAttr && (candAll || candOrds[origOrd]) {
				allOrds = append(allOrds, cm.Ordinal)
				if orig, ok := origByOrd[origOrd]; ok {
					origUsage := parser.ParsePrimeTokenUsageJSON(orig.TokenUsage)
					totalSuppressed = totalSuppressed.Add(origUsage)
					if origUsage.NonZero() {
						allPerOrd[cm.Ordinal] = origUsage
					}
				}
				newSuppressed = true
			}
			merged.Messages = append(merged.Messages, cm)
		}
		merged.Session.NextOrdinal = nextOrd
		if isSubagent {
			switch {
			case newSuppressed:
				merged.Session.SourceVersion = parser.FormatPrimeChildAttributionSourceVersionWithDetails(allOrds, totalSuppressed, allPerOrd)
			case priorHasChildAttr:
				merged.Session.SourceVersion = prior.Session.SourceVersion
			}
			merged.Parsed.Session.SourceVersion = merged.Session.SourceVersion
		} else {
			switch {
			case hasStored && diskAttr.TotalDelta.NonZero():
				mergedAttr := parser.MergePrimeParentAttribution(storedAttr, diskAttr)
				if parser.PrimeParentAttributionRicher(storedAttr, diskAttr) &&
					parser.PrimeParentAttributionRicher(diskAttr, storedAttr) {
					mustLiveOnIdx := make(map[int]parser.PrimeTokenUsage)
					var untargetedMustLive parser.PrimeTokenUsage
					for _, de := range parser.PrimeNewDiskAttributionEntries(storedAttr, diskAttr) {
						if de.TargetID != "" {
							if _, onNew := newAsstUUIDs[de.TargetID]; onNew {
								continue
							}
							if idx, onMatched := matchedIdxByUUID[de.TargetID]; onMatched {
								mustLiveOnIdx[idx] = mustLiveOnIdx[idx].Add(de.Usage)
								continue
							}
						}
						coveredByNew := false
						for _, nu := range newAsstUsages {
							if nu.Covers(de.Usage) {
								coveredByNew = true
								break
							}
						}
						if !coveredByNew {
							untargetedMustLive = untargetedMustLive.Add(de.Usage)
						}
					}
					remainingGained := gainedOverPrior
					for idx, mustLive := range mustLiveOnIdx {
						g := gainedByIdx[idx]
						remainingGained = remainingGained.SubClamped(g)
						if shortfall := mustLive.SubClamped(g); shortfall.NonZero() {
							cur := parser.ParsePrimeTokenUsageJSON(merged.Messages[idx].TokenUsage)
							applyPrimeTokenUsageToDBMessage(&merged.Messages[idx], cur.Add(shortfall))
						}
					}
					if shortfall := untargetedMustLive.SubClamped(remainingGained); shortfall.NonZero() {
						idx := parentTargetIdx
						if idx < 0 {
							idx = parentFallbackIdx
						}
						if idx >= 0 {
							cur := parser.ParsePrimeTokenUsageJSON(merged.Messages[idx].TokenUsage)
							applyPrimeTokenUsageToDBMessage(&merged.Messages[idx], cur.Add(shortfall))
						}
					}
				}
				merged.Session.SourceVersion = parser.FormatPrimeParentAttributionSourceVersion(mergedAttr)
				merged.Parsed.Session.SourceVersion = merged.Session.SourceVersion
				merged.Parsed.Session.PrimeAttribution = &mergedAttr
			case diskAttr.TotalDelta.NonZero():
				merged.Session.SourceVersion = parser.FormatPrimeParentAttributionSourceVersion(diskAttr)
				merged.Parsed.Session.SourceVersion = merged.Session.SourceVersion
				attrCopy := diskAttr
				merged.Parsed.Session.PrimeAttribution = &attrCopy
			case hasStored:
				merged.Session.SourceVersion = prior.Session.SourceVersion
				merged.Parsed.Session.SourceVersion = prior.Session.SourceVersion
				attrCopy := storedAttr
				merged.Parsed.Session.PrimeAttribution = &attrCopy
			}
		}
		if usageOnly {
			addedTotal := len(newCandIndexes)
			addedUsers := 0
			candUsers := 0
			for ci, cm := range candidate.Messages {
				if cm.Role == "user" && !cm.IsSystem {
					candUsers++
				}
				if candMatched[ci] || cm.Role != "user" {
					continue
				}
				if prior.Session.EndedAt != nil && cm.Timestamp != "" {
					if !sessionTimeAfter(&cm.Timestamp, prior.Session.EndedAt) {
						continue
					}
				} else if cm.Ordinal < prior.Session.NextOrdinal {
					continue
				}
				addedTotal++
				if !cm.IsSystem {
					addedUsers++
				}
			}
			merged.Session.MessageCount = max(prior.Session.MessageCount+addedTotal, len(merged.Messages))
			merged.Session.UserMessageCount = max(prior.Session.UserMessageCount+addedUsers, candUsers)
			merged.Parsed.Session.CountsAuthoritative = true
		} else {
			total, users := 0, 0
			for _, m := range merged.Messages {
				total++
				if m.Role == "user" && !m.IsSystem {
					users++
				}
			}
			merged.Session.MessageCount = total
			merged.Session.UserMessageCount = users
		}
		if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &merged.Session, merged.Messages); err != nil {
			return HistoryResult{}, err
		}
		syncPrimeParsedTotals(&merged)
		return HistoryResult{Candidate: merged, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
	}

	// All archived messages are still present in candidate (normal append or
	// rewrite of parent attribution). If a Prime parent lost archived
	// child_usage_attributed entries (even while appending new turns), carry
	// forward the archived attributed usage on matched assistant messages and
	// preserve the archived parent attribution metadata.
	if !isSubagent {
		storedAttr, hasStored := parser.ParsePrimeParentAttributionSourceVersion(prior.Session.SourceVersion)
		var diskAttr parser.PrimeParentAttribution
		if candidate.Parsed.Session.PrimeAttribution != nil {
			diskAttr = *candidate.Parsed.Session.PrimeAttribution
		}
		if hasStored && parser.PrimeParentAttributionRicher(storedAttr, diskAttr) {
			if candidate.Session.MessageCount == prior.Session.MessageCount &&
				len(newCandIndexes) == 0 &&
				!parser.PrimeParentAttributionRicher(diskAttr, storedAttr) {
				return reconcileTruncatedPrimeArchive(ctx, candidate, prior, options, priorForCand)
			}
			merged := candidate
			merged.Messages = slices.Clone(candidate.Messages)
			merged.Parsed.Messages = slices.Clone(candidate.Parsed.Messages)
			mergedAttr := parser.MergePrimeParentAttribution(storedAttr, diskAttr)
			retargetedByTarget := primeRetargetedUsageByTarget(storedAttr, diskAttr)
			var totalRetargeted parser.PrimeTokenUsage
			var recoveredOverDisk parser.PrimeTokenUsage
			targetIdx := -1
			fallbackIdx := -1
			for ci, pi := range priorForCand {
				if pi < 0 {
					continue
				}
				pm := prior.Messages[pi]
				if pm.Role != "assistant" {
					continue
				}
				if fallbackIdx < 0 {
					fallbackIdx = ci
				}
				pmUsage := parser.ParsePrimeTokenUsageJSON(pm.TokenUsage)
				rawCmUsage := parser.ParsePrimeTokenUsageJSON(merged.Messages[ci].TokenUsage)
				cmUsage := rawCmUsage
				if r, ok := retargetedByTarget[merged.Messages[ci].SourceUUID]; ok {
					cmUsage = cmUsage.SubClamped(r)
					totalRetargeted = totalRetargeted.Add(rawCmUsage.SubClamped(cmUsage))
				}
				maxUsage := primeTokenUsageMax(pmUsage, cmUsage)
				if maxUsage != cmUsage {
					recoveredOverDisk = recoveredOverDisk.Add(maxUsage.SubClamped(cmUsage))
				}
				if maxUsage != rawCmUsage {
					applyPrimeTokenUsageToDBMessage(&merged.Messages[ci], maxUsage)
					if ci < len(merged.Parsed.Messages) {
						applyPrimeTokenUsageToParsedMessage(&merged.Parsed.Messages[ci], maxUsage)
					}
					if targetIdx < 0 {
						targetIdx = ci
					}
				} else if cmUsage != pmUsage && targetIdx < 0 {
					targetIdx = ci
				}
			}
			missingFromDisk := mergedAttr.TotalDelta.SubClamped(diskAttr.TotalDelta.SubClamped(totalRetargeted))
			if shortfall := missingFromDisk.SubClamped(recoveredOverDisk); shortfall.NonZero() {
				idx := targetIdx
				if idx < 0 {
					idx = fallbackIdx
				}
				if idx >= 0 {
					cur := parser.ParsePrimeTokenUsageJSON(merged.Messages[idx].TokenUsage)
					updated := cur.Add(shortfall)
					applyPrimeTokenUsageToDBMessage(&merged.Messages[idx], updated)
					if idx < len(merged.Parsed.Messages) {
						applyPrimeTokenUsageToParsedMessage(&merged.Parsed.Messages[idx], updated)
					}
				}
			}
			merged.Session.SourceVersion = parser.FormatPrimeParentAttributionSourceVersion(mergedAttr)
			merged.Parsed.Session.SourceVersion = merged.Session.SourceVersion
			merged.Parsed.Session.PrimeAttribution = &mergedAttr
			if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &merged.Session, merged.Messages); err != nil {
				return HistoryResult{}, err
			}
			syncPrimeParsedTotals(&merged)
			return HistoryResult{Candidate: merged, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
		}
	}

	// Preserve established Prime Agent per-ordinal parent attribution when
	// the parent transcript is pruned or truncated on disk while the
	// archived parent still owns the rolled-up usage. Only previously
	// attributed ordinals are suppressed so partial attribution and new
	// child turns appended after pruning keep their own tokens.
	if isSubagent && candidate.Session.SourceVersion == "prime-parent-missing" {
		return reconcilePrimeMissingParent(ctx, candidate, prior)
	}
	return HistoryResult{Candidate: candidate, Action: HistoryReplace}, ctx.Err()
}

func reconcileTruncatedPrimeArchive(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
	priorForCand []int,
) (HistoryResult, error) {
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	merged := candidate
	merged.Session = prior.Session
	merged.Session.FileSize = candidate.Session.FileSize
	merged.Session.FileMtime = candidate.Session.FileMtime
	merged.Session.FileHash = candidate.Session.FileHash
	merged.Messages = append([]db.Message(nil), prior.Messages...)
	if options.ArchiveContent == config.ArchiveContentUsage {
		merged.Parsed.Session.CountsAuthoritative = true
	}
	if candidate.Session.RelationshipType != string(parser.RelSubagent) {
		storedAttr, hasStored := parser.ParsePrimeParentAttributionSourceVersion(prior.Session.SourceVersion)
		var diskAttr parser.PrimeParentAttribution
		if candidate.Parsed.Session.PrimeAttribution != nil {
			diskAttr = *candidate.Parsed.Session.PrimeAttribution
		}
		changed := false
		retargetedByTarget := primeRetargetedUsageByTarget(storedAttr, diskAttr)
		var gainedOverPrior parser.PrimeTokenUsage
		targetIdx := -1
		fallbackIdx := -1
		for ci, pi := range priorForCand {
			if pi < 0 || pi >= len(merged.Messages) || merged.Messages[pi].Role != "assistant" {
				continue
			}
			if fallbackIdx < 0 {
				fallbackIdx = pi
			}
			pmUsage := parser.ParsePrimeTokenUsageJSON(merged.Messages[pi].TokenUsage)
			cmUsage := parser.ParsePrimeTokenUsageJSON(candidate.Messages[ci].TokenUsage)
			if r, ok := retargetedByTarget[merged.Messages[pi].SourceUUID]; ok {
				cmUsage = cmUsage.SubClamped(r)
			}
			maxUsage := primeTokenUsageMax(pmUsage, cmUsage)
			if maxUsage != pmUsage {
				gainedOverPrior = gainedOverPrior.Add(maxUsage.SubClamped(pmUsage))
				applyPrimeTokenUsageToDBMessage(&merged.Messages[pi], maxUsage)
				changed = true
				if targetIdx < 0 {
					targetIdx = pi
				}
			} else if cmUsage != pmUsage && targetIdx < 0 {
				targetIdx = pi
			}
		}
		var mergedAttr parser.PrimeParentAttribution
		attrChanged := false
		switch {
		case hasStored && parser.PrimeParentAttributionRicher(diskAttr, storedAttr):
			mergedAttr = parser.MergePrimeParentAttribution(storedAttr, diskAttr)
			attrChanged = true
		case !hasStored && diskAttr.TotalDelta.NonZero():
			mergedAttr = diskAttr
			attrChanged = true
		}
		if attrChanged {
			addedFromDisk := mergedAttr.TotalDelta.SubClamped(storedAttr.TotalDelta)
			if shortfall := addedFromDisk.SubClamped(gainedOverPrior); shortfall.NonZero() {
				idx := targetIdx
				if idx < 0 {
					idx = fallbackIdx
				}
				if idx >= 0 {
					cur := parser.ParsePrimeTokenUsageJSON(merged.Messages[idx].TokenUsage)
					applyPrimeTokenUsageToDBMessage(&merged.Messages[idx], cur.Add(shortfall))
				}
			}
			merged.Session.SourceVersion = parser.FormatPrimeParentAttributionSourceVersion(mergedAttr)
			merged.Parsed.Session.SourceVersion = merged.Session.SourceVersion
			merged.Parsed.Session.PrimeAttribution = &mergedAttr
			changed = true
		}
		if changed {
			if candidate.Session.EndedAt != nil &&
				(merged.Session.EndedAt == nil || *candidate.Session.EndedAt > *merged.Session.EndedAt) {
				ended := *candidate.Session.EndedAt
				merged.Session.EndedAt = &ended
			}
			if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &merged.Session, merged.Messages); err != nil {
				return HistoryResult{}, err
			}
			syncPrimeParsedTotals(&merged)
			return HistoryResult{Candidate: merged, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
		}
	}
	if candidate.Session.RelationshipType == string(parser.RelSubagent) &&
		candidate.Parsed.Session.PrimeChildParentAttr != nil &&
		candidate.Parsed.Session.PrimeChildParentAttr.TotalDelta.NonZero() {
		attr := *candidate.Parsed.Session.PrimeChildParentAttr
		priorOrds, priorUsage, priorPerOrd, priorAll, _ := parser.ParsePrimeChildAttributionDetails(prior.Session.SourceVersion)
		self := parser.PrimeChildUsageSummary{
			ID:                            merged.Session.ID,
			AlreadyAttributed:             priorAll,
			AlreadyAttributedOrdinals:     priorOrds,
			AlreadyAttributedUsage:        priorUsage,
			AlreadyAttributedOrdinalUsage: priorPerOrd,
		}
		if merged.Session.FilePath != nil {
			self.Path = *merged.Session.FilePath
		}
		for _, m := range merged.Messages {
			if m.Role != "assistant" {
				continue
			}
			u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
			if !u.NonZero() && !priorAll && !priorOrds[m.Ordinal] {
				continue
			}
			self.Messages = append(self.Messages, parser.PrimeChildMessageUsage{
				Ordinal:   m.Ordinal,
				Usage:     u,
				Timestamp: parser.ParseTimestamp(m.Timestamp),
			})
		}
		summaries := make([]parser.PrimeChildUsageSummary, 0, 1+len(candidate.Parsed.Session.PrimeChildSiblings))
		summaries = append(summaries, self)
		summaries = append(summaries, candidate.Parsed.Session.PrimeChildSiblings...)
		matched := parser.MatchPrimeChildAttributions(attr, summaries)
		ordinals := matched[self.ID]
		if ordinals == nil && self.Path != "" {
			ordinals = matched[self.Path]
		}
		if len(ordinals) > 0 {
			var allOrds []int
			for ord := range priorOrds {
				allOrds = append(allOrds, ord)
			}
			allPerOrd := make(map[int]parser.PrimeTokenUsage, len(priorPerOrd))
			maps.Copy(allPerOrd, priorPerOrd)
			totalSuppressed := priorUsage
			changed := false
			for i := range merged.Messages {
				if !ordinals[merged.Messages[i].Ordinal] {
					continue
				}
				u := parser.ParsePrimeTokenUsageJSON(merged.Messages[i].TokenUsage)
				if !u.NonZero() {
					continue
				}
				changed = true
				allOrds = append(allOrds, merged.Messages[i].Ordinal)
				totalSuppressed = totalSuppressed.Add(u)
				allPerOrd[merged.Messages[i].Ordinal] = u
				merged.Messages[i].TokenUsage = nil
				merged.Messages[i].OutputTokens = 0
				merged.Messages[i].HasOutputTokens = false
				merged.Messages[i].ContextTokens = 0
				merged.Messages[i].HasContextTokens = false
			}
			if changed {
				merged.Session.SourceVersion = parser.FormatPrimeChildAttributionSourceVersionWithDetails(allOrds, totalSuppressed, allPerOrd)
				merged.Parsed.Session.SourceVersion = merged.Session.SourceVersion
				if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &merged.Session, merged.Messages); err != nil {
					return HistoryResult{}, err
				}
				syncPrimeParsedTotals(&merged)
				return HistoryResult{Candidate: merged, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
			}
		}
	}
	return HistoryResult{Candidate: merged, Action: HistoryPreserve, PriorContributed: true}, ctx.Err()
}

func reconcilePrimeMissingParent(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
) (HistoryResult, error) {
	ordinals, _, allMessages, ok := parser.ParsePrimeChildAttributionSourceVersion(prior.Session.SourceVersion)
	if !ok {
		candidate.Session.SourceVersion = ""
		candidate.Parsed.Session.SourceVersion = ""
		return HistoryResult{Candidate: candidate, Action: HistoryReplace}, ctx.Err()
	}
	var suppressedOrds []int
	var suppressedUsage parser.PrimeTokenUsage
	suppressedPerOrd := make(map[int]parser.PrimeTokenUsage)
	for i := range candidate.Messages {
		ord := candidate.Messages[i].Ordinal
		match := ordinals[ord] || (allMessages && (prior.Session.NextOrdinal == 0 || ord < prior.Session.NextOrdinal))
		if !match {
			continue
		}
		u := parser.ParsePrimeTokenUsageJSON(candidate.Messages[i].TokenUsage)
		if u.NonZero() {
			suppressedOrds = append(suppressedOrds, ord)
			suppressedUsage = suppressedUsage.Add(u)
			suppressedPerOrd[ord] = u
		}
		candidate.Messages[i].TokenUsage = nil
		candidate.Messages[i].OutputTokens = 0
		candidate.Messages[i].HasOutputTokens = false
		candidate.Messages[i].ContextTokens = 0
		candidate.Messages[i].HasContextTokens = false
	}
	for i := range candidate.Parsed.Messages {
		ord := candidate.Parsed.Messages[i].Ordinal
		match := ordinals[ord] || (allMessages && (prior.Session.NextOrdinal == 0 || ord < prior.Session.NextOrdinal))
		if !match {
			continue
		}
		candidate.Parsed.Messages[i].TokenUsage = nil
		candidate.Parsed.Messages[i].OutputTokens = 0
		candidate.Parsed.Messages[i].HasOutputTokens = false
		candidate.Parsed.Messages[i].ContextTokens = 0
		candidate.Parsed.Messages[i].HasContextTokens = false
	}
	if len(suppressedOrds) > 0 {
		candidate.Session.SourceVersion = parser.FormatPrimeChildAttributionSourceVersionWithDetails(suppressedOrds, suppressedUsage, suppressedPerOrd)
	} else {
		candidate.Session.SourceVersion = prior.Session.SourceVersion
	}
	candidate.Parsed.Session.SourceVersion = candidate.Session.SourceVersion
	if err := ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, candidate.Messages); err != nil {
		return HistoryResult{}, err
	}
	syncPrimeParsedTotals(&candidate)
	return HistoryResult{Candidate: candidate, Action: HistoryMerge, PriorContributed: true}, ctx.Err()
}

func syncPrimeParsedTotals(candidate *Candidate) {
	candidate.Parsed.Session.TotalOutputTokens = candidate.Session.TotalOutputTokens
	candidate.Parsed.Session.HasTotalOutputTokens = candidate.Session.HasTotalOutputTokens
	candidate.Parsed.Session.PeakContextTokens = candidate.Session.PeakContextTokens
	candidate.Parsed.Session.HasPeakContextTokens = candidate.Session.HasPeakContextTokens
	candidate.Parsed.Session.UsageEvents = nil
	candidate.Parsed.UsageEvents = nil
}

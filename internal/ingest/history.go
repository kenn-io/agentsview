package ingest

import (
	"cmp"
	"context"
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
	// UsageEvents and LoadUsageEvents optionally supply retained usage events
	// when a provider history policy must verify that independent usage or
	// reported charges were not lost from a shortened rotated journal.
	UsageEvents     []db.UsageEvent
	LoadUsageEvents func(context.Context) ([]db.UsageEvent, error)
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

func (p *PriorSession) loadUsageEvents(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.LoadUsageEvents == nil {
		return nil
	}
	events, err := p.LoadUsageEvents(ctx)
	if err != nil {
		return err
	}
	p.UsageEvents = events
	p.LoadUsageEvents = nil
	return nil
}

// HistoryResult contains the effective rows and the decision a storage caller
// must apply. PriorContributed tells provenance writers to retain the prior
// accepted source generation.
type HistoryResult struct {
	Candidate        Candidate
	Action           HistoryAction
	PriorContributed bool
	// TruncatedCopilot* fields describe updates from
	// reconcileTruncatedCopilotHistory so sessionwrite can merge usage,
	// reconcile per-message coverage, and skip no-op writes when nothing changed.
	TruncatedCopilotMerged          bool
	TruncatedCopilotPriorStart      *string
	TruncatedCopilotPriorEnd        *string
	TruncatedCopilotPriorMessages   []db.Message
	TruncatedCopilotPrefixCount     int
	TruncatedCopilotTailStart       int
	TruncatedCopilotUserPromptTimes []string
	TruncatedCopilotContentChanged  bool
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
	case parser.AgentCopilot:
		// An incomplete or rotated head segment may hold only late tool
		// completions, late usage/shutdown events, or workspace metadata
		// updates (such as a renamed workspace.yaml); let
		// reconcileTruncatedCopilotHistory merge those updates instead of
		// short-circuiting as an emptied transcript.
		if s.IsTruncated || s.HasRotatedJournal {
			return false
		}
		return true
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
			result.Candidate.Session, result.Candidate.Messages = prior.Session, prior.Messages
			result.Action, result.PriorContributed = HistoryPreserve, true
			return result, cmp.Or(err, ctx.Err())
		}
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
	case parser.AgentForge, parser.AgentDeepSeekTUI, parser.AgentKiro:
		return reconcileCompactionHistory(ctx, agent, candidate, *prior, options, result)
	case parser.AgentCopilot:
		hasPrior := prior.Session.MessageCount > 0 || prior.Session.NextOrdinal > 0 || prior.Session.TotalOutputTokens > 0
		if hasPrior && candidate.Parsed.Session.IsTruncated {
			return reconcileTruncatedCopilotHistory(ctx, candidate, prior, options)
		}
		if hasPrior && candidate.Parsed.Session.HasRotatedJournal {
			if err := prior.loadMessages(ctx); err != nil {
				return HistoryResult{}, err
			}
			if err := prior.loadUsageEvents(ctx); err != nil {
				return HistoryResult{}, err
			}
			if !copilotCandidateRetainsPrior(
				prior.Session, prior.Messages, prior.UsageEvents,
				candidate.Session, candidate.Messages, candidate.Parsed.UsageEvents,
				options,
			) {
				return reconcileTruncatedCopilotHistory(ctx, candidate, prior, options)
			}
		}
		return result, ctx.Err()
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

func copilotToolCallIDsMatch(a, b []db.ToolCall) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ToolUseID != b[i].ToolUseID || a[i].ToolName != b[i].ToolName {
			return false
		}
	}
	return true
}

func copilotTruncatedMessageMatches(cur, prev db.Message, usageOnly bool) bool {
	if cur.Role != prev.Role ||
		cur.Timestamp != prev.Timestamp ||
		cur.IsCompactBoundary != prev.IsCompactBoundary ||
		db.SanitizeUTF8(cur.Model) != db.SanitizeUTF8(prev.Model) {
		return false
	}
	if usageOnly {
		return cur.OutputTokens == prev.OutputTokens &&
			cur.ContextTokens == prev.ContextTokens
	}
	return db.SanitizeUTF8(cur.Content) == db.SanitizeUTF8(prev.Content) &&
		copilotToolCallIDsMatch(cur.ToolCalls, prev.ToolCalls)
}

func copilotToolCallsRetainPrior(cand, prior []db.ToolCall, omitContent bool) bool {
	if len(cand) != len(prior) {
		return false
	}
	for i := range prior {
		p := prior[i]
		c := cand[i]
		if c.ToolUseID != p.ToolUseID || c.ToolName != p.ToolName {
			return false
		}
		if p.SubagentSessionID != "" && c.SubagentSessionID != p.SubagentSessionID {
			return false
		}
		if !omitContent {
			pLen := db.ResolveResultContentLength(p.ResultContent, p.ResultContentLength)
			cLen := db.ResolveResultContentLength(c.ResultContent, c.ResultContentLength)
			if pLen > 0 && cLen < pLen {
				return false
			}
		}
		for _, pEv := range p.ResultEvents {
			if !slices.ContainsFunc(c.ResultEvents, func(cEv db.ToolResultEvent) bool {
				return copilotResultEventMatches(cEv, pEv, omitContent)
			}) {
				return false
			}
		}
	}
	return true
}

func copilotPriorEndTime(prior *PriorSession) *string {
	end := cloneStringPtr(prior.Session.EndedAt)
	for i := range prior.Messages {
		ts := prior.Messages[i].Timestamp
		if ts != "" {
			end = laterSessionTime(end, &ts)
		}
	}
	return end
}

func copilotPriorStartTime(prior *PriorSession) *string {
	var start *string
	for i := range prior.Messages {
		ts := prior.Messages[i].Timestamp
		if ts != "" {
			start = earlierSessionTime(start, &ts)
		}
	}
	if start != nil {
		return start
	}
	return cloneStringPtr(prior.Session.StartedAt)
}

func copilotCandidateRetainsPrior(
	priorSess db.Session, priorMsgs []db.Message, priorUsage []db.UsageEvent,
	candSess db.Session, candMsgs []db.Message, candUsage []parser.ParsedUsageEvent,
	options ContentOptions,
) bool {
	if priorSess.TotalOutputTokens > candSess.TotalOutputTokens {
		return false
	}
	if !copilotCandidateRetainsUsage(priorUsage, candUsage) {
		return false
	}
	if len(priorMsgs) == 0 {
		return true
	}
	usageOnly := options.ArchiveContent.UsageOnly()
	omitContent := options.ArchiveContent.OmitsToolContent()
	_, projPrior := db.ProjectSessionForStoragePolicy(priorSess, priorMsgs, options.ArchiveContent)
	_, projCand := db.ProjectSessionForStoragePolicy(candSess, candMsgs, options.ArchiveContent)
	if len(projPrior) == 0 {
		return true
	}
	if len(projCand) == 0 {
		return false
	}
	if len(projCand) < len(projPrior) {
		return false
	}
	j := 0
	for i := range projPrior {
		for j < len(projCand) && !copilotTruncatedMessageMatches(projCand[j], projPrior[i], usageOnly) {
			j++
		}
		if j == len(projCand) {
			return false
		}
		if !usageOnly && !copilotToolCallsRetainPrior(projCand[j].ToolCalls, projPrior[i].ToolCalls, omitContent) {
			return false
		}
		j++
	}
	return true
}

func copilotCandidateRetainsUsage(priorUsage []db.UsageEvent, candUsage []parser.ParsedUsageEvent) bool {
	if len(priorUsage) == 0 {
		return true
	}
	var priorCostMicros int64
	var latestPriorReportedAt string
	var priorEventOut, priorEventIn int
	priorReceipts := 0
	for _, ev := range priorUsage {
		if ev.Source == "transcript-output-remainder" {
			continue
		}
		priorEventOut += ev.OutputTokens
		priorEventIn += ev.InputTokens + ev.CacheCreationInputTokens + ev.CacheReadInputTokens
		if ev.Source == "usage-record" || ev.Source == "session-store" {
			priorReceipts++
		}
		if (ev.CostSource == parser.CopilotReportedCostSource || ev.CostSource == "copilot-settled") && ev.Cost != nil {
			priorCostMicros += ev.Cost.Microdollars
			if ev.OccurredAt != "" && (latestPriorReportedAt == "" || SessionTimeAfter(&ev.OccurredAt, &latestPriorReportedAt)) {
				latestPriorReportedAt = ev.OccurredAt
			}
		}
	}

	var candCostMicros int64
	var candEventOut, candEventIn int
	candReceipts := 0
	candHasStore := false
	candHasPostReportedReceipt := false
	for _, ev := range candUsage {
		if ev.Source == "transcript-output-remainder" {
			continue
		}
		candEventOut += ev.OutputTokens
		candEventIn += ev.InputTokens + ev.CacheCreationInputTokens + ev.CacheReadInputTokens
		switch ev.Source {
		case "session-store":
			candHasStore = true
			candReceipts++
		case "usage-record":
			candReceipts++
		}
		if (ev.Source == "usage-record" || ev.Source == "session-store") &&
			latestPriorReportedAt != "" && ev.OccurredAt != "" &&
			SessionTimeAfter(&ev.OccurredAt, &latestPriorReportedAt) {
			candHasPostReportedReceipt = true
		}
		if (ev.CostSource == parser.CopilotReportedCostSource || ev.CostSource == "copilot-settled") && ev.Cost != nil {
			candCostMicros += ev.Cost.Microdollars
		}
	}
	if priorCostMicros > 0 && candCostMicros < priorCostMicros && !candHasPostReportedReceipt {
		return false
	}
	if !candHasStore {
		if priorReceipts > candReceipts {
			return false
		}
		if priorEventOut > candEventOut || priorEventIn > candEventIn {
			return false
		}
	}
	return true
}

func copilotResultEventMatches(a, b db.ToolResultEvent, omitContent bool) bool {
	if a.ToolUseID != b.ToolUseID ||
		a.Source != b.Source ||
		a.Status != b.Status ||
		a.Timestamp != b.Timestamp {
		return false
	}
	if omitContent {
		return true
	}
	return db.SanitizeUTF8(a.Content) == db.SanitizeUTF8(b.Content)
}

type copilotToolUpdate struct {
	resultContent       string
	resultContentLength int
	subagentSessionID   string
	events              []db.ToolResultEvent
}

// mergeCopilotArchivedToolUpdates propagates late tool completions, starts, and
// subagent links from a truncated journal into already-archived Copilot
// messages, covering both paired tool calls on messages still present in the
// head segment and unpaired tool.execution_start/complete events whose
// assistant call lived in a missing predecessor.
func mergeCopilotArchivedToolUpdates(priorMsgs []db.Message, candidate Candidate, omitContent bool) ([]db.Message, bool) {
	updates := make(map[string]*copilotToolUpdate)
	addUpdate := func(toolUseID, content string, contentLen int, subagentID string, events []db.ToolResultEvent) {
		if toolUseID == "" {
			return
		}
		u := updates[toolUseID]
		if u == nil {
			u = &copilotToolUpdate{}
			updates[toolUseID] = u
		}
		if contentLen > u.resultContentLength || (u.resultContent == "" && content != "") {
			u.resultContent = content
			u.resultContentLength = max(contentLen, len(content))
		}
		if u.subagentSessionID == "" && subagentID != "" {
			u.subagentSessionID = subagentID
		}
		for _, ev := range events {
			if !slices.ContainsFunc(u.events, func(existing db.ToolResultEvent) bool {
				return copilotResultEventMatches(existing, ev, omitContent)
			}) {
				u.events = append(u.events, ev)
			}
		}
	}
	for _, m := range candidate.Messages {
		for _, tc := range m.ToolCalls {
			if tc.ToolUseID == "" {
				continue
			}
			resLen := db.ResolveResultContentLength(tc.ResultContent, tc.ResultContentLength)
			if resLen > 0 || len(tc.ResultEvents) > 0 || tc.SubagentSessionID != "" {
				addUpdate(tc.ToolUseID, tc.ResultContent, resLen, tc.SubagentSessionID, tc.ResultEvents)
			}
		}
	}
	for _, pm := range candidate.Parsed.Messages {
		ts := timeutil.Format(pm.Timestamp)
		for _, tr := range pm.ToolResults {
			if tr.ToolUseID == "" {
				continue
			}
			var events []db.ToolResultEvent
			if tr.Status != "" || tr.Source != "" {
				events = []db.ToolResultEvent{{
					ToolUseID:     tr.ToolUseID,
					Source:        cmp.Or(tr.Source, "tool_execution"),
					Status:        cmp.Or(tr.Status, "completed"),
					Content:       tr.ContentText,
					ContentLength: max(tr.ContentLength, len(tr.ContentText)),
					Timestamp:     ts,
				}}
			}
			addUpdate(tr.ToolUseID, tr.ContentText, max(tr.ContentLength, len(tr.ContentText)), "", events)
		}
	}
	if len(updates) == 0 {
		return priorMsgs, false
	}

	var out []db.Message
	changed := false
	for i := range priorMsgs {
		var calls []db.ToolCall
		for j, tc := range priorMsgs[i].ToolCalls {
			u := updates[tc.ToolUseID]
			if u == nil {
				continue
			}
			next := tc
			callChanged := false
			for _, ev := range u.events {
				if slices.ContainsFunc(next.ResultEvents, func(existing db.ToolResultEvent) bool {
					return copilotResultEventMatches(existing, ev, omitContent)
				}) {
					continue
				}
				if !callChanged {
					next.ResultEvents = slices.Clone(next.ResultEvents)
				}
				ev.EventIndex = len(next.ResultEvents)
				next.ResultEvents = append(next.ResultEvents, ev)
				callChanged = true
			}
			existingLen := db.ResolveResultContentLength(next.ResultContent, next.ResultContentLength)
			if existingLen == 0 && (u.resultContentLength > 0 || u.resultContent != "") {
				next.ResultContent = u.resultContent
				next.ResultContentLength = max(u.resultContentLength, len(u.resultContent))
				callChanged = true
			}
			if next.SubagentSessionID == "" && u.subagentSessionID != "" {
				next.SubagentSessionID = u.subagentSessionID
				callChanged = true
			}
			if callChanged {
				if calls == nil {
					calls = slices.Clone(priorMsgs[i].ToolCalls)
				}
				calls[j] = next
				changed = true
			}
		}
		if calls != nil {
			if out == nil {
				out = slices.Clone(priorMsgs)
			}
			out[i].ToolCalls = calls
		}
	}
	if !changed {
		return priorMsgs, false
	}
	return out, true
}

// reconcileTruncatedCopilotHistory preserves already-archived Copilot history
// when a rotated journal chain is incomplete (deleted, torn, shortened, or
// unreadable predecessor, or >64 rotated files) while still prepending restored
// earlier segments, appending genuinely new tail turns (including equal-timestamp
// continuations), propagating late tool starts/completions, applying workspace
// renames, and allowing late usage/shutdown updates.
func reconcileTruncatedCopilotHistory(
	ctx context.Context,
	candidate Candidate,
	prior *PriorSession,
	options ContentOptions,
) (HistoryResult, error) {
	preserve := HistoryResult{
		Candidate:        candidate,
		Action:           HistoryPreserve,
		PriorContributed: true,
	}
	preserve.Candidate.Session = prior.Session
	preserve.Candidate.Messages = prior.Messages

	isSubagent := strings.Contains(candidate.Session.ID, ":subagent:")
	metadataChanged := prior.Session.DataVersion == 0
	if !isSubagent && !stringPtrEmpty(candidate.Session.SessionName) {
		if stringPtrEmpty(prior.Session.SessionName) || *candidate.Session.SessionName != *prior.Session.SessionName {
			metadataChanged = true
		}
	}

	if len(candidate.Messages) == 0 && len(candidate.Parsed.Messages) == 0 &&
		len(candidate.Parsed.UsageEvents) == 0 && !metadataChanged {
		return preserve, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	preserve.Candidate.Messages = prior.Messages

	priorStart := copilotPriorStartTime(prior)
	priorEnd := copilotPriorEndTime(prior)
	usageOnly := options.ArchiveContent.UsageOnly()

	var userPromptTimes []string
	for _, m := range candidate.Messages {
		if m.Role == "user" && !m.IsSystem && m.Timestamp != "" {
			userPromptTimes = append(userPromptTimes, m.Timestamp)
		}
	}

	// Detect restored intermediate segments whose messages precede the earliest
	// archived turn (e.g. events.2.jsonl restored while events.1.jsonl remains missing).
	var prefix []db.Message
	prefixLimit := len(candidate.Messages)
	prefixMatched := false
	if len(prior.Messages) > 0 && len(candidate.Messages) > 0 {
		firstPrior := prior.Messages[0]
		if !usageOnly {
			_, matchCand := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages, options.ArchiveContent)
			_, matchPrior := db.ProjectSessionForStoragePolicy(prior.Session, prior.Messages, options.ArchiveContent)
			if len(matchCand) == len(candidate.Messages) && len(matchPrior) > 0 {
				target := matchPrior[0]
				for j, m := range matchCand {
					if copilotTruncatedMessageMatches(m, target, false) {
						prefixLimit = j
						prefixMatched = true
						break
					}
				}
			}
		} else {
			for j := range candidate.Messages {
				_, projected := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages[j:j+1], options.ArchiveContent)
				if len(projected) == 1 && copilotTruncatedMessageMatches(projected[0], firstPrior, true) {
					prefixLimit = j
					prefixMatched = true
					break
				}
			}
		}
	}
	if prefixMatched {
		for _, m := range candidate.Messages[:prefixLimit] {
			if priorStart == nil || m.Timestamp == "" || !SessionTimeAfter(&m.Timestamp, priorStart) {
				prefix = append(prefix, m)
			}
		}
	} else if priorStart != nil {
		for _, m := range candidate.Messages[:prefixLimit] {
			if m.Timestamp != "" && SessionTimeAfter(priorStart, &m.Timestamp) {
				prefix = append(prefix, m)
			}
		}
	}

	cut := len(candidate.Messages)
	matched := false
	if len(prior.Messages) > 0 && len(candidate.Messages) > 0 {
		lastPrior := prior.Messages[len(prior.Messages)-1]
		if !usageOnly {
			_, matchCand := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages, options.ArchiveContent)
			_, matchPrior := db.ProjectSessionForStoragePolicy(prior.Session, prior.Messages, options.ArchiveContent)
			if len(matchCand) == len(candidate.Messages) && len(matchPrior) > 0 {
				target := matchPrior[len(matchPrior)-1]
				for j, m := range slices.Backward(matchCand) {
					if copilotTruncatedMessageMatches(m, target, false) {
						cut = j + 1
						matched = true
						break
					}
				}
			}
		} else {
			for j := range slices.Backward(candidate.Messages) {
				_, projected := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages[j:j+1], options.ArchiveContent)
				if len(projected) == 1 && copilotTruncatedMessageMatches(projected[0], lastPrior, true) {
					cut = j + 1
					matched = true
					break
				}
			}
		}
	}
	// Track already-archived messages at priorEnd so newly arriving events with
	// timestamp == priorEnd are appended without duplicating archived ones.
	var priorAtEnd []db.Message
	if !matched {
		for j, m := range candidate.Messages {
			if m.Timestamp != "" && (priorEnd == nil || !SessionTimeAfter(priorEnd, &m.Timestamp)) {
				cut = j
				break
			}
		}
		if priorEnd != nil {
			for _, m := range prior.Messages {
				if m.Timestamp == *priorEnd {
					priorAtEnd = append(priorAtEnd, m)
				}
			}
		}
	}

	var tail []db.Message
	for j, m := range candidate.Messages[cut:] {
		if priorEnd != nil && m.Timestamp != "" && SessionTimeAfter(priorEnd, &m.Timestamp) {
			continue
		}
		if usageOnly && m.Role != "assistant" {
			// Usage-only archives do not retain prompt rows, so prior.Messages
			// ends at the last assistant reply even when a pending prompt was
			// already counted and advanced priorEnd. Only count prompts whose
			// timestamp is strictly after priorEnd.
			if m.Timestamp == "" || (priorEnd != nil && !SessionTimeAfter(&m.Timestamp, priorEnd)) {
				continue
			}
		}
		if !matched && priorEnd != nil && m.Timestamp == *priorEnd && len(priorAtEnd) > 0 {
			candMsg := candidate.Messages[cut+j]
			_, proj := db.ProjectSessionForStoragePolicy(candidate.Session, []db.Message{candMsg}, options.ArchiveContent)
			if len(proj) == 1 {
				candMsg = proj[0]
			}
			if idx := slices.IndexFunc(priorAtEnd, func(prev db.Message) bool {
				return copilotTruncatedMessageMatches(candMsg, prev, usageOnly)
			}); idx >= 0 {
				priorAtEnd = slices.Delete(priorAtEnd, idx, idx+1)
				continue
			}
		}
		tail = append(tail, m)
	}

	updatedPrior, toolsUpdated := mergeCopilotArchivedToolUpdates(prior.Messages, candidate, options.ArchiveContent.OmitsToolContent())
	contentChanged := len(prefix) > 0 || len(tail) > 0 || toolsUpdated || metadataChanged
	if !contentChanged && len(candidate.Parsed.UsageEvents) == 0 {
		return preserve, ctx.Err()
	}

	addedUsers := 0
	for _, m := range prefix {
		if m.Role == "user" && !m.IsSystem {
			addedUsers++
		}
	}
	for _, m := range tail {
		if m.Role == "user" && !m.IsSystem {
			addedUsers++
		}
	}

	merged := make([]db.Message, 0, len(prefix)+len(updatedPrior)+len(tail))
	merged = append(merged, prefix...)
	merged = append(merged, updatedPrior...)
	merged = append(merged, tail...)
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
		merged[i].SessionID = candidate.Session.ID
	}

	projPrefixCount := len(prefix)
	projPriorCount := len(updatedPrior)
	if usageOnly {
		_, pp := db.ProjectSessionForStoragePolicy(candidate.Session, prefix, options.ArchiveContent)
		_, pu := db.ProjectSessionForStoragePolicy(candidate.Session, updatedPrior, options.ArchiveContent)
		projPrefixCount = len(pp)
		projPriorCount = len(pu)
	}

	candidate.Messages = merged
	session := &candidate.Session
	session.StartedAt = earlierSessionTime(prior.Session.StartedAt, session.StartedAt)
	session.EndedAt = laterSessionTime(prior.Session.EndedAt, session.EndedAt)
	if len(prefix) > 0 {
		if firstPrompt := firstNonEmptyUserMessage(prefix); firstPrompt != "" {
			session.FirstMessage = &firstPrompt
		} else if prior.Session.FirstMessage != nil {
			session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
		}
	} else if prior.Session.FirstMessage != nil {
		session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if stringPtrEmpty(session.SessionName) && prior.Session.SessionName != nil {
		session.SessionName = cloneStringPtr(prior.Session.SessionName)
	}
	if session.Cwd == "" && prior.Session.Cwd != "" {
		session.Cwd = prior.Session.Cwd
		if session.Project == "" || session.Project == "unknown" {
			session.Project = prior.Session.Project
		}
	}
	if !stringPtrEmpty(prior.Session.ParentSessionID) {
		// When launch history lived in a missing predecessor, the parser falls
		// back to the root conversation ID for nested subagents. Preserve the
		// archived parent relationship whenever the candidate lacks a nested
		// parent confirmation.
		if stringPtrEmpty(session.ParentSessionID) || !strings.Contains(*session.ParentSessionID, ":subagent:") {
			session.ParentSessionID = cloneStringPtr(prior.Session.ParentSessionID)
			session.RelationshipType = prior.Session.RelationshipType
		}
	}
	session.IsAutomated = session.IsAutomated || prior.Session.IsAutomated
	session.NextOrdinal = max(prior.Session.NextOrdinal, len(merged))

	if usageOnly {
		session.MessageCount = prior.Session.MessageCount + len(prefix) + len(tail)
		session.UserMessageCount = prior.Session.UserMessageCount + addedUsers
		candidate.Parsed.Session.CountsAuthoritative = true
	} else {
		candidate.Parsed.Session.CountsAuthoritative = false
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, session, merged, usageOnly); err != nil {
		return HistoryResult{}, err
	}
	return HistoryResult{
		Candidate:                       candidate,
		Action:                          HistoryMerge,
		PriorContributed:                true,
		TruncatedCopilotMerged:          true,
		TruncatedCopilotPriorStart:      priorStart,
		TruncatedCopilotPriorEnd:        priorEnd,
		TruncatedCopilotPriorMessages:   prior.Messages,
		TruncatedCopilotPrefixCount:     projPrefixCount,
		TruncatedCopilotTailStart:       projPrefixCount + projPriorCount,
		TruncatedCopilotUserPromptTimes: userPromptTimes,
		TruncatedCopilotContentChanged:  contentChanged,
	}, ctx.Err()
}

func firstNonEmptyUserMessage(msgs []db.Message) string {
	for _, m := range msgs {
		if m.Role == "user" && !m.IsSystem && strings.TrimSpace(m.Content) != "" {
			return parser.Truncate(strings.ReplaceAll(strings.TrimSpace(m.Content), "\n", " "), 300)
		}
	}
	return ""
}

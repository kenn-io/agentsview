package ingest

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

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
	TruncatedCopilotFromPrior       []bool
	TruncatedCopilotPriorHadModel   []bool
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
		hasPrior := prior.Session.MessageCount > 0 || prior.Session.NextOrdinal > 0 ||
			prior.Session.TotalOutputTokens > 0 || prior.Session.PeakContextTokens > 0
		if !hasPrior && (candidate.Parsed.Session.IsTruncated || candidate.Parsed.Session.HasRotatedJournal) {
			if err := prior.loadUsageEvents(ctx); err != nil {
				return HistoryResult{}, err
			}
			hasPrior = len(prior.UsageEvents) > 0
		}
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

// CopilotStoreBaseKey strips metadata suffixes (such as |nano=...) from a
// Copilot session-store DedupKey while preserving the durable row identity.
func CopilotStoreBaseKey(dedupKey string) string {
	base, _, _ := strings.Cut(dedupKey, "|")
	return base
}

// CopilotReceiptEventID extracts the durable Copilot event ID from a
// usage-record DedupKey stamped by the directory-session parser, or "" if
// absent (legacy rows or events without an id field).
func CopilotReceiptEventID(dedupKey string) string {
	rest, ok := strings.CutPrefix(dedupKey, "usage-record:id:")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "|")
	return id
}

// CopilotRequestTimesClose reports whether two Copilot request timestamps fall
// within the small clock/flush skew window between an events.jsonl
// session.usage_record and its corresponding session-store.db row.
func CopilotRequestTimesClose(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	if a == b {
		return true
	}
	ta := parser.ParseTimestamp(a)
	tb := parser.ParseTimestamp(b)
	if ta.IsZero() || tb.IsZero() {
		return false
	}
	diff := ta.Sub(tb)
	if diff < 0 {
		diff = -diff
	}
	return diff <= time.Minute
}

func copilotToolCallIsUsageOnly(tc db.ToolCall) bool {
	if tc.InputJSON != "" || tc.ResultContent != "" || tc.ResultContentLength != 0 ||
		len(tc.ResultEvents) > 0 || tc.Rendering != "" {
		return false
	}
	return db.UsageOnlySubagentCallRequired(tc) || len(tc.RepositoryTouches) > 0
}

func copilotMsgIsUsageOnlyStub(m db.Message) bool {
	if m.IsCompactBoundary {
		return m.Content == "" && len(m.ToolCalls) == 0
	}
	if m.Role != "assistant" || m.Content != "" {
		return false
	}
	for _, tc := range m.ToolCalls {
		if !copilotToolCallIsUsageOnly(tc) {
			return false
		}
	}
	return true
}

func copilotTruncatedMessageMatches(cur, prev db.Message, usageOnly bool) bool {
	if cur.Role != prev.Role ||
		cur.IsCompactBoundary != prev.IsCompactBoundary {
		return false
	}
	if cur.SourceUUID != "" && prev.SourceUUID != "" {
		// Non-empty event IDs are authoritative: identical IDs match even when
		// a pruned predecessor's session.model_change caused cur.Model to drop
		// or a usage-only stub is being restored to full text, while distinct
		// IDs never collapse.
		return cur.SourceUUID == prev.SourceUUID
	}
	effectiveUsageOnly := usageOnly || copilotMsgIsUsageOnlyStub(prev)
	curModel := db.SanitizeUTF8(cur.Model)
	prevModel := db.SanitizeUTF8(prev.Model)
	if cur.Timestamp != prev.Timestamp ||
		(curModel != prevModel && curModel != "" && prevModel != "") ||
		(curModel != prevModel && (curModel == "" || prevModel == "") && !effectiveUsageOnly &&
			db.SanitizeUTF8(cur.Content) != db.SanitizeUTF8(prev.Content)) {
		return false
	}
	if curModel != prevModel && cur.Timestamp == prev.Timestamp && effectiveUsageOnly {
		// In usage-only mode without an event ID, require matching models
		// unless one side lost its inherited model while tokens match.
		if curModel != "" && prevModel != "" {
			return false
		}
	}
	if effectiveUsageOnly {
		return cur.OutputTokens == prev.OutputTokens &&
			cur.ContextTokens == prev.ContextTokens
	}
	return db.SanitizeUTF8(cur.Content) == db.SanitizeUTF8(prev.Content) &&
		copilotToolCallIDsMatch(cur.ToolCalls, prev.ToolCalls)
}

func copilotPriorWasUsageOnly(priorMsgs []db.Message) bool {
	if len(priorMsgs) == 0 {
		return false
	}
	for _, m := range priorMsgs {
		if !copilotMsgIsUsageOnlyStub(m) {
			return false
		}
	}
	return true
}

func copilotToolCallsRetainPrior(cand, prior []db.ToolCall, omitContent, usageOnly bool) bool {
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
		if usageOnly {
			continue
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
	if priorSess.TotalOutputTokens > candSess.TotalOutputTokens ||
		priorSess.MessageCount > candSess.MessageCount ||
		priorSess.UserMessageCount > candSess.UserMessageCount {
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
	priorUsageOnly := !usageOnly && copilotPriorWasUsageOnly(priorMsgs)
	comparePolicy := options.ArchiveContent
	compareUsageOnly := usageOnly
	if priorUsageOnly {
		// When switching an intact rotated archive from usage-only to full
		// transcripts, compare the archived usage-only rows against an equally
		// stripped projection of the candidate so full text and prompts restore.
		comparePolicy = config.ArchiveContentUsage
		compareUsageOnly = true
	}
	_, projPrior := db.ProjectSessionForStoragePolicy(priorSess, priorMsgs, comparePolicy)
	var projCand []db.Message
	var projCandOrigIdx []int
	if compareUsageOnly {
		if priorSess.StartedAt != nil && candSess.StartedAt != nil &&
			SessionTimeAfter(candSess.StartedAt, priorSess.StartedAt) {
			return false
		}
		projCand = make([]db.Message, 0, len(candMsgs))
		projCandOrigIdx = make([]int, 0, len(candMsgs))
		for idx := range candMsgs {
			_, single := db.ProjectSessionForStoragePolicy(candSess, candMsgs[idx:idx+1], comparePolicy)
			if len(single) == 1 {
				projCand = append(projCand, single[0])
				projCandOrigIdx = append(projCandOrigIdx, idx)
			}
		}
	} else {
		_, projCand = db.ProjectSessionForStoragePolicy(candSess, candMsgs, comparePolicy)
	}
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
	lastMatchedOrigIdx := -1
	for i := range projPrior {
		for j < len(projCand) && !copilotTruncatedMessageMatches(projCand[j], projPrior[i], compareUsageOnly) {
			j++
		}
		if j == len(projCand) {
			return false
		}
		// Never replace an archived message with a candidate that lost its
		// inherited model, content, task-call links, or token counts.
		if db.SanitizeUTF8(projPrior[i].Model) != "" && db.SanitizeUTF8(projCand[j].Model) != db.SanitizeUTF8(projPrior[i].Model) {
			return false
		}
		if !copilotToolCallsRetainPrior(projCand[j].ToolCalls, projPrior[i].ToolCalls, omitContent, compareUsageOnly) {
			return false
		}
		if !compareUsageOnly {
			if projPrior[i].Content != "" && db.SanitizeUTF8(projCand[j].Content) != db.SanitizeUTF8(projPrior[i].Content) {
				return false
			}
		} else if projCand[j].OutputTokens < projPrior[i].OutputTokens ||
			projCand[j].ContextTokens < projPrior[i].ContextTokens {
			return false
		}
		if compareUsageOnly && j < len(projCandOrigIdx) {
			lastMatchedOrigIdx = projCandOrigIdx[j]
		}
		j++
	}
	if compareUsageOnly && lastMatchedOrigIdx >= 0 {
		// In usage-only mode, appending a new turn in the same sync that drops
		// an earlier prompt can keep aggregate counts >= prior. Require the
		// matched historical prefix (up through the last matched archived reply
		// and prior EndedAt) to retain prior's counted prompts and messages.
		priorEnd := cloneStringPtr(priorSess.EndedAt)
		for i := range priorMsgs {
			if ts := priorMsgs[i].Timestamp; ts != "" {
				priorEnd = laterSessionTime(priorEnd, &ts)
			}
		}
		lastMatchedTS := candMsgs[lastMatchedOrigIdx].Timestamp
		hasNewReplyAfterLastMatched := false
		for idx := lastMatchedOrigIdx + 1; idx < len(candMsgs); idx++ {
			if candMsgs[idx].Role == "assistant" {
				hasNewReplyAfterLastMatched = true
				break
			}
		}
		prefixMsgs := 0
		prefixUsers := 0
		for idx, m := range candMsgs {
			inPrefix := idx <= lastMatchedOrigIdx
			if !inPrefix && priorEnd != nil && m.Timestamp != "" && !SessionTimeAfter(&m.Timestamp, priorEnd) {
				if lastMatchedTS == "" || SessionTimeAfter(&m.Timestamp, &lastMatchedTS) || !hasNewReplyAfterLastMatched {
					inPrefix = true
				}
			}
			if !inPrefix {
				continue
			}
			prefixMsgs++
			if m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult {
				prefixUsers++
			}
		}
		if prefixUsers < priorSess.UserMessageCount || prefixMsgs < priorSess.MessageCount {
			return false
		}
	}
	return true
}

type copilotUsageRecordKey struct {
	source, model, occurredAt             string
	in, out, cacheCreate, cacheRead, reas int
}

func copilotUsageEventHasTokens(in, out, cacheCreate, cacheRead, reas int) bool {
	return in != 0 || out != 0 || cacheCreate != 0 || cacheRead != 0 || reas != 0
}

func copilotCandidateRetainsUsage(priorUsage []db.UsageEvent, candUsage []parser.ParsedUsageEvent) bool {
	if len(priorUsage) == 0 {
		return true
	}
	var priorCostMicros int64
	var latestPriorReportedAt string
	for _, ev := range priorUsage {
		if ev.Source == "transcript-output-remainder" {
			continue
		}
		if (ev.CostSource == parser.CopilotReportedCostSource || ev.CostSource == "copilot-settled") && ev.Cost != nil {
			priorCostMicros += ev.Cost.Microdollars
			if ev.OccurredAt != "" && (latestPriorReportedAt == "" || SessionTimeAfter(&ev.OccurredAt, &latestPriorReportedAt)) {
				latestPriorReportedAt = ev.OccurredAt
			}
		}
	}

	var candCostMicros int64
	candHasStore := false
	candHasPostReportedReceipt := false
	candStoreKeys := make(map[string]bool)
	candReceiptIDs := make(map[string]bool)
	candRecordCounts := make(map[copilotUsageRecordKey]int)
	var candStoreEvents []parser.ParsedUsageEvent
	var minCandStoreAt, maxCandStoreAt, earliestCandReceiptAt string
	for _, ev := range candUsage {
		if ev.Source == "transcript-output-remainder" {
			continue
		}
		switch ev.Source {
		case "session-store":
			candHasStore = true
			candStoreEvents = append(candStoreEvents, ev)
			if base := CopilotStoreBaseKey(ev.DedupKey); base != "" {
				candStoreKeys[base] = true
			}
			if ev.OccurredAt != "" {
				if minCandStoreAt == "" || SessionTimeAfter(&minCandStoreAt, &ev.OccurredAt) {
					minCandStoreAt = ev.OccurredAt
				}
				if maxCandStoreAt == "" || SessionTimeAfter(&ev.OccurredAt, &maxCandStoreAt) {
					maxCandStoreAt = ev.OccurredAt
				}
			}
			candRecordCounts[copilotUsageRecordKey{
				source: ev.Source, model: ev.Model, occurredAt: ev.OccurredAt,
				in: ev.InputTokens, out: ev.OutputTokens,
				cacheCreate: ev.CacheCreationInputTokens, cacheRead: ev.CacheReadInputTokens, reas: ev.ReasoningTokens,
			}]++
		case "usage-record":
			if evID := CopilotReceiptEventID(ev.DedupKey); evID != "" {
				candReceiptIDs[evID] = true
			}
			if ev.OccurredAt != "" && (earliestCandReceiptAt == "" || SessionTimeAfter(&earliestCandReceiptAt, &ev.OccurredAt)) {
				earliestCandReceiptAt = ev.OccurredAt
			}
			candRecordCounts[copilotUsageRecordKey{
				source: ev.Source, model: ev.Model, occurredAt: ev.OccurredAt,
				in: ev.InputTokens, out: ev.OutputTokens,
				cacheCreate: ev.CacheCreationInputTokens, cacheRead: ev.CacheReadInputTokens, reas: ev.ReasoningTokens,
			}]++
		case "shutdown":
			if copilotUsageEventHasTokens(ev.InputTokens, ev.OutputTokens, ev.CacheCreationInputTokens, ev.CacheReadInputTokens, ev.ReasoningTokens) {
				candRecordCounts[copilotUsageRecordKey{
					source: ev.Source, model: ev.Model, occurredAt: ev.OccurredAt,
					in: ev.InputTokens, out: ev.OutputTokens,
					cacheCreate: ev.CacheCreationInputTokens, cacheRead: ev.CacheReadInputTokens, reas: ev.ReasoningTokens,
				}]++
			}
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

	// Verify each independent usage record from priorUsage is retained the
	// required number of times (accounting for store recovery and receipts
	// superseding later shutdown snapshots).
	remaining := maps.Clone(candRecordCounts)
	storeMatched := make([]bool, len(candStoreEvents))
	for _, ev := range priorUsage {
		if ev.Source == "transcript-output-remainder" {
			continue
		}
		key := copilotUsageRecordKey{
			source: ev.Source, model: ev.Model, occurredAt: ev.OccurredAt,
			in: ev.InputTokens, out: ev.OutputTokens,
			cacheCreate: ev.CacheCreationInputTokens, cacheRead: ev.CacheReadInputTokens, reas: ev.ReasoningTokens,
		}
		switch ev.Source {
		case "session-store":
			if !candHasStore {
				return false
			}
			if base := CopilotStoreBaseKey(ev.DedupKey); base != "" {
				if !candStoreKeys[base] {
					return false
				}
				continue
			}
			if remaining[key] <= 0 {
				return false
			}
			remaining[key]--
		case "usage-record":
			if candHasStore {
				// Store rows supersede only 1-to-1 matched usage-records
				// (same model and token counts within the request flush skew
				// window); unmatched receipts in store gaps must still be
				// retained or reconciled via HistoryMerge.
				matchedStore := false
				for si, se := range candStoreEvents {
					if storeMatched[si] {
						continue
					}
					if se.Model == ev.Model &&
						se.InputTokens == ev.InputTokens &&
						se.OutputTokens == ev.OutputTokens &&
						se.CacheCreationInputTokens == ev.CacheCreationInputTokens &&
						se.CacheReadInputTokens == ev.CacheReadInputTokens &&
						se.ReasoningTokens == ev.ReasoningTokens &&
						CopilotRequestTimesClose(ev.OccurredAt, se.OccurredAt) {
						storeMatched[si] = true
						matchedStore = true
						break
					}
				}
				if matchedStore {
					continue
				}
			}
			if evID := CopilotReceiptEventID(ev.DedupKey); evID != "" && len(candReceiptIDs) > 0 {
				if !candReceiptIDs[evID] {
					return false
				}
				continue
			}
			if remaining[key] <= 0 {
				return false
			}
			remaining[key]--
		case "shutdown":
			if !copilotUsageEventHasTokens(ev.InputTokens, ev.OutputTokens, ev.CacheCreationInputTokens, ev.CacheReadInputTokens, ev.ReasoningTokens) {
				continue
			}
			if candHasStore {
				continue
			}
			// A usage-record at or before this shutdown supersedes its token
			// snapshot; a shutdown strictly before the first receipt must stay.
			if earliestCandReceiptAt != "" && (ev.OccurredAt == "" || !SessionTimeAfter(&earliestCandReceiptAt, &ev.OccurredAt)) {
				continue
			}
			if remaining[key] <= 0 {
				return false
			}
			remaining[key]--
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
func mergeCopilotArchivedToolUpdates(priorMsgs []db.Message, candidate Candidate, omitContent, usageOnly bool) ([]db.Message, bool) {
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
		if !usageOnly {
			if omitContent {
				content = ""
			}
			if contentLen > u.resultContentLength || (u.resultContent == "" && content != "") {
				u.resultContent = content
				u.resultContentLength = max(contentLen, len(content))
			}
			for _, ev := range events {
				if omitContent {
					ev.ContentLength = db.ResolveResultContentLength(ev.Content, ev.ContentLength)
					ev.Content = ""
				}
				if !slices.ContainsFunc(u.events, func(existing db.ToolResultEvent) bool {
					return copilotResultEventMatches(existing, ev, omitContent)
				}) {
					u.events = append(u.events, ev)
				}
			}
		}
		if u.subagentSessionID == "" && subagentID != "" {
			u.subagentSessionID = subagentID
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
			if !usageOnly {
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
					if omitContent {
						next.ResultContent = ""
						next.ResultContentLength = u.resultContentLength
					} else {
						next.ResultContent = u.resultContent
						next.ResultContentLength = max(u.resultContentLength, len(u.resultContent))
					}
					callChanged = true
				}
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

type copilotAnchor struct {
	priorIdx int
	candIdx  int
}

// alignCopilotMessages computes a strictly monotone 1-to-1 anchor alignment
// between archived prior messages and matchable candidate messages. Among
// maximum-length alignments it prefers matching later prior indices first
// (keeping prefix/suffix identity stable when earlier turns were pruned) and
// earlier candidate indices second (so identical repeated tail replies attach
// after the archived copy rather than shifting ordinal 0).
func alignCopilotMessages(
	prior []db.Message,
	priorIndices []int,
	cand []db.Message,
	candIndices []int,
	usageOnly bool,
) []copilotAnchor {
	P, C := len(prior), len(cand)
	if P == 0 || C == 0 {
		return nil
	}
	if P*C <= 250_000 {
		type cell struct {
			length int
			pSum   int
			cSum   int
		}
		better := func(a, b cell) bool {
			if a.length != b.length {
				return a.length > b.length
			}
			if a.pSum != b.pSum {
				return a.pSum > b.pSum
			}
			return a.cSum < b.cSum
		}
		cols := C + 1
		dp := make([]cell, (P+1)*cols)
		for p := P - 1; p >= 0; p-- {
			row := p * cols
			nextRow := (p + 1) * cols
			for c := C - 1; c >= 0; c-- {
				best := dp[nextRow+c]
				if right := dp[row+c+1]; better(right, best) {
					best = right
				}
				if copilotTruncatedMessageMatches(cand[c], prior[p], usageOnly) {
					diag := dp[nextRow+c+1]
					matchCell := cell{
						length: diag.length + 1,
						pSum:   diag.pSum + p,
						cSum:   diag.cSum + c,
					}
					if better(matchCell, best) {
						best = matchCell
					}
				}
				dp[row+c] = best
			}
		}
		var anchors []copilotAnchor
		p, c := 0, 0
		for p < P && c < C {
			cur := dp[p*cols+c]
			if cur.length == 0 {
				break
			}
			if copilotTruncatedMessageMatches(cand[c], prior[p], usageOnly) {
				diag := dp[(p+1)*cols+c+1]
				if diag.length+1 == cur.length && diag.pSum+p == cur.pSum && diag.cSum+c == cur.cSum {
					anchors = append(anchors, copilotAnchor{priorIdx: priorIndices[p], candIdx: candIndices[c]})
					p++
					c++
					continue
				}
			}
			if dp[(p+1)*cols+c] == cur {
				p++
			} else {
				c++
			}
		}
		return anchors
	}

	// Sparse Hunt-Szymanski LIS fallback for very large sessions (P*C > 250k).
	type structKey struct {
		role, ts          string
		isCompact         bool
		outTok, ctxTok    int
		content, toolCall string
	}
	makeKey := func(m db.Message, asUsageOnly bool) structKey {
		k := structKey{
			role:      m.Role,
			ts:        m.Timestamp,
			isCompact: m.IsCompactBoundary,
		}
		if asUsageOnly {
			k.outTok = m.OutputTokens
			k.ctxTok = m.ContextTokens
		} else {
			k.content = db.SanitizeUTF8(m.Content)
			if len(m.ToolCalls) > 0 {
				var sb strings.Builder
				for _, tc := range m.ToolCalls {
					sb.WriteString(tc.ToolUseID)
					sb.WriteByte(0)
					sb.WriteString(tc.ToolName)
					sb.WriteByte(0)
				}
				k.toolCall = sb.String()
			}
		}
		return k
	}
	candByUUID := make(map[string][]int)
	candByKey := make(map[structKey][]int)
	candByUsageKey := make(map[structKey][]int)
	for c, m := range cand {
		if m.SourceUUID != "" {
			candByUUID[m.SourceUUID] = append(candByUUID[m.SourceUUID], c)
		}
		candByKey[makeKey(m, usageOnly)] = append(candByKey[makeKey(m, usageOnly)], c)
		if !usageOnly {
			candByUsageKey[makeKey(m, true)] = append(candByUsageKey[makeKey(m, true)], c)
		}
	}
	type pair struct {
		p, c int
		prev int
	}
	pairs := make([]pair, 0)
	tails := make([]int, 0) // indices into pairs, sorted by strictly increasing c
	for p, pm := range prior {
		var matches []int
		if pm.SourceUUID != "" {
			matches = candByUUID[pm.SourceUUID]
		}
		if len(matches) == 0 {
			if !usageOnly && copilotMsgIsUsageOnlyStub(pm) {
				matches = candByUsageKey[makeKey(pm, true)]
			} else {
				matches = candByKey[makeKey(pm, usageOnly)]
			}
		}
		for _, c := range slices.Backward(matches) {
			if !copilotTruncatedMessageMatches(cand[c], pm, usageOnly) {
				continue
			}
			lo, hi := 0, len(tails)
			for lo < hi {
				mid := lo + (hi-lo)/2
				if pairs[tails[mid]].c < c {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			prevIdx := -1
			if lo > 0 {
				prevIdx = tails[lo-1]
			}
			idx := len(pairs)
			pairs = append(pairs, pair{p: p, c: c, prev: prevIdx})
			if lo == len(tails) {
				tails = append(tails, idx)
			} else {
				tails[lo] = idx
			}
		}
	}
	if len(tails) == 0 {
		return nil
	}
	var anchors []copilotAnchor
	for idx := tails[len(tails)-1]; idx >= 0; idx = pairs[idx].prev {
		anchors = append(anchors, copilotAnchor{priorIdx: priorIndices[pairs[idx].p], candIdx: candIndices[pairs[idx].c]})
	}
	slices.Reverse(anchors)
	return anchors
}

// reconcileTruncatedCopilotHistory preserves already-archived Copilot history
// when a rotated journal chain is incomplete (deleted, torn, shortened, or
// unreadable predecessor, or >64 rotated files) while still inserting restored
// earlier or intermediate segments, appending genuinely new tail turns
// (including equal-timestamp continuations), propagating late tool
// starts/completions, applying workspace renames, and allowing late
// usage/shutdown updates.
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
	if !isSubagent {
		priorName := ""
		if prior.Session.SessionName != nil {
			priorName = *prior.Session.SessionName
		}
		candName := ""
		if candidate.Session.SessionName != nil {
			candName = *candidate.Session.SessionName
		}
		if candidate.Parsed.Session.SessionNamePresent {
			if candName != priorName {
				metadataChanged = true
			}
		} else if candName != "" && candName != priorName {
			metadataChanged = true
		}
	}

	if len(candidate.Messages) == 0 && len(candidate.Parsed.Messages) == 0 &&
		len(candidate.Parsed.UsageEvents) == 0 &&
		len(candidate.Parsed.Session.CopilotChildRequestCosts) == 0 &&
		!metadataChanged {
		return preserve, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	preserve.Candidate.Messages = prior.Messages

	priorStart := copilotPriorStartTime(prior)
	priorEnd := copilotPriorEndTime(prior)
	usageOnly := options.ArchiveContent.UsageOnly()
	priorUsageOnly := !usageOnly && copilotPriorWasUsageOnly(prior.Messages)
	matchUsageOnly := usageOnly || priorUsageOnly
	comparePolicy := options.ArchiveContent
	if priorUsageOnly {
		comparePolicy = config.ArchiveContentUsage
	}

	var userPromptTimes []string
	for _, m := range candidate.Messages {
		if m.Role == "user" && !m.IsSystem && m.Timestamp != "" {
			userPromptTimes = append(userPromptTimes, m.Timestamp)
		}
	}

	updatedPrior, toolsUpdated := mergeCopilotArchivedToolUpdates(prior.Messages, candidate, options.ArchiveContent.OmitsToolContent(), usageOnly)
	if updatedPrior == nil {
		updatedPrior = []db.Message{}
	}

	// Build projected comparison slices and index maps per message so switching
	// between full and usage-only archives (where projection drops archived
	// prompts) still aligns every overlapping assistant/boundary row cleanly.
	matchPrior := make([]db.Message, 0, len(updatedPrior))
	matchPriorIndices := make([]int, 0, len(updatedPrior))
	if !matchUsageOnly {
		_, projPrior := db.ProjectSessionForStoragePolicy(prior.Session, updatedPrior, comparePolicy)
		if len(projPrior) == len(updatedPrior) {
			matchPrior = projPrior
			for i := range updatedPrior {
				matchPriorIndices = append(matchPriorIndices, i)
			}
		} else {
			for i := range updatedPrior {
				_, proj := db.ProjectSessionForStoragePolicy(prior.Session, updatedPrior[i:i+1], comparePolicy)
				if len(proj) == 1 {
					matchPrior = append(matchPrior, proj[0])
					matchPriorIndices = append(matchPriorIndices, i)
				}
			}
		}
	} else {
		for i := range updatedPrior {
			_, proj := db.ProjectSessionForStoragePolicy(prior.Session, updatedPrior[i:i+1], comparePolicy)
			if len(proj) == 1 {
				matchPrior = append(matchPrior, proj[0])
				matchPriorIndices = append(matchPriorIndices, i)
			}
		}
	}
	matchCand := make([]db.Message, 0, len(candidate.Messages))
	matchCandIndices := make([]int, 0, len(candidate.Messages))
	if !matchUsageOnly {
		_, projCand := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages, comparePolicy)
		if len(projCand) == len(candidate.Messages) {
			matchCand = projCand
			for i := range candidate.Messages {
				matchCandIndices = append(matchCandIndices, i)
			}
		} else {
			for i := range candidate.Messages {
				_, proj := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages[i:i+1], comparePolicy)
				if len(proj) == 1 {
					matchCand = append(matchCand, proj[0])
					matchCandIndices = append(matchCandIndices, i)
				}
			}
		}
	} else {
		for i := range candidate.Messages {
			_, proj := db.ProjectSessionForStoragePolicy(candidate.Session, candidate.Messages[i:i+1], comparePolicy)
			if len(proj) == 1 {
				matchCand = append(matchCand, proj[0])
				matchCandIndices = append(matchCandIndices, i)
			}
		}
	}

	anchors := alignCopilotMessages(matchPrior, matchPriorIndices, matchCand, matchCandIndices, matchUsageOnly)

	// Track which candidate indices are matched by an anchor and whether each
	// matched anchor upgraded a usage-only stub row.
	matchedCand := make([]bool, len(candidate.Messages))
	matchedCandWasStub := make([]bool, len(candidate.Messages))
	for _, a := range anchors {
		matchedCand[a.candIdx] = true
		if copilotMsgIsUsageOnlyStub(updatedPrior[a.priorIdx]) {
			matchedCandWasStub[a.candIdx] = true
		}
	}

	type mergedItem struct {
		msg           db.Message
		fromPrior     bool
		priorHadModel bool
	}
	var items []mergedItem
	insertedCount := 0
	upgradedPrior := false

	appendMergedGap := func(pSlice []db.Message, cIndices []int) {
		pi, ci := 0, 0
		for pi < len(pSlice) && ci < len(cIndices) {
			pMsg := pSlice[pi]
			cMsg := candidate.Messages[cIndices[ci]]
			// Place candidate message before prior message only when its
			// timestamp is strictly earlier than the prior message's timestamp.
			if cMsg.Timestamp != "" && pMsg.Timestamp != "" && SessionTimeAfter(&pMsg.Timestamp, &cMsg.Timestamp) {
				items = append(items, mergedItem{msg: cMsg, fromPrior: false})
				insertedCount++
				ci++
			} else {
				items = append(items, mergedItem{msg: pMsg, fromPrior: true, priorHadModel: pMsg.Model != ""})
				pi++
			}
		}
		for ; pi < len(pSlice); pi++ {
			items = append(items, mergedItem{msg: pSlice[pi], fromPrior: true, priorHadModel: pSlice[pi].Model != ""})
		}
		for ; ci < len(cIndices); ci++ {
			items = append(items, mergedItem{msg: candidate.Messages[cIndices[ci]], fromPrior: false})
			insertedCount++
		}
	}

	// Determine which candidate indices should be inserted into merged.
	// In usage-only mode, non-matchable user prompts are not stored as rows,
	// so only matchable candidate messages (assistant / compact boundary) enter
	// merged, while newly observed prompts are counted separately below.
	isMatchableCand := make([]bool, len(candidate.Messages))
	for _, ci := range matchCandIndices {
		isMatchableCand[ci] = true
	}

	archivedSourceUUIDs := make(map[string]bool, len(updatedPrior))
	for _, m := range updatedPrior {
		if m.SourceUUID != "" {
			archivedSourceUUIDs[m.SourceUUID] = true
		}
	}

	shouldInsertCand := func(ci int) bool {
		if matchedCand[ci] {
			return false
		}
		if uuid := candidate.Messages[ci].SourceUUID; uuid != "" && archivedSourceUUIDs[uuid] {
			return false
		}
		if usageOnly {
			return isMatchableCand[ci]
		}
		return true
	}

	preservePriorSubagentLinks := func(dst *db.Message, src db.Message) {
		if len(src.ToolCalls) == 0 || len(dst.ToolCalls) == 0 {
			return
		}
		linksByCall := make(map[string]string)
		for _, tc := range src.ToolCalls {
			if tc.ToolUseID != "" && tc.SubagentSessionID != "" {
				linksByCall[tc.ToolUseID] = tc.SubagentSessionID
			}
		}
		if len(linksByCall) == 0 {
			return
		}
		var cloned []db.ToolCall
		for i, tc := range dst.ToolCalls {
			if tc.SubagentSessionID == "" {
				if subID := linksByCall[tc.ToolUseID]; subID != "" {
					if cloned == nil {
						cloned = slices.Clone(dst.ToolCalls)
					}
					cloned[i].SubagentSessionID = subID
				}
			}
		}
		if cloned != nil {
			dst.ToolCalls = cloned
		}
	}

	if len(anchors) == 0 {
		var candIns []int
		for ci := range candidate.Messages {
			if shouldInsertCand(ci) {
				candIns = append(candIns, ci)
			}
		}
		appendMergedGap(updatedPrior, candIns)
	} else {
		prevP, prevC := 0, 0
		for _, a := range anchors {
			var candGap []int
			for ci := prevC; ci < a.candIdx; ci++ {
				if shouldInsertCand(ci) {
					candGap = append(candGap, ci)
				}
			}
			appendMergedGap(updatedPrior[prevP:a.priorIdx], candGap)
			pMsg := updatedPrior[a.priorIdx]
			priorHadModel := pMsg.Model != ""
			cMsg := candidate.Messages[a.candIdx]
			if !usageOnly && (priorUsageOnly || copilotMsgIsUsageOnlyStub(pMsg)) {
				// Upgrade empty usage-only archived row to full candidate text
				// while preserving archived subagent links and inherited model.
				upgraded := cMsg
				preservePriorSubagentLinks(&upgraded, pMsg)
				if upgraded.Model == "" && pMsg.Model != "" {
					upgraded.Model = pMsg.Model
				}
				// Retain archived fallback coverage state; keepTruncatedCopilotUsage
				// reconciles final TokenUsage against retained receipts/shutdowns.
				if len(pMsg.TokenUsage) == 0 && len(upgraded.TokenUsage) > 0 && priorHadModel {
					upgraded.TokenUsage = nil
				} else if len(pMsg.TokenUsage) > 0 && len(upgraded.TokenUsage) == 0 {
					upgraded.TokenUsage = pMsg.TokenUsage
				}
				if upgraded.Content != pMsg.Content || len(upgraded.ToolCalls) != len(pMsg.ToolCalls) ||
					(upgraded.SourceUUID != "" && pMsg.SourceUUID == "") ||
					(upgraded.Model != "" && pMsg.Model == "") {
					upgradedPrior = true
				}
				pMsg = upgraded
			} else {
				if pMsg.SourceUUID == "" && cMsg.SourceUUID != "" {
					pMsg.SourceUUID = cMsg.SourceUUID
					upgradedPrior = true
				}
				if pMsg.Model == "" && cMsg.Model != "" {
					pMsg.Model = cMsg.Model
					upgradedPrior = true
				}
			}
			items = append(items, mergedItem{msg: pMsg, fromPrior: true, priorHadModel: priorHadModel})
			prevP = a.priorIdx + 1
			prevC = a.candIdx + 1
		}
		var candTail []int
		for ci := prevC; ci < len(candidate.Messages); ci++ {
			if shouldInsertCand(ci) {
				candTail = append(candTail, ci)
			}
		}
		appendMergedGap(updatedPrior[prevP:], candTail)
	}

	// Count genuinely new/recovered non-assistant prompts in usage-only mode
	// without recounting prompts that belong to already-archived replies or
	// pending prompts already counted at or before priorEnd.
	addedNonStoredMsgs := 0
	addedUsers := 0
	if usageOnly {
		lastAnchorCand := -1
		if len(anchors) > 0 {
			lastAnchorCand = anchors[len(anchors)-1].candIdx
		}
		priorCountedStart := earlierSessionTime(prior.Session.StartedAt, priorStart)
		priorOmittedMsgs := max(0, prior.Session.MessageCount-len(prior.Messages))
		priorOmittedNonUser := max(0, priorOmittedMsgs-prior.Session.UserMessageCount)

		findNextMatchable := func(ci int) int {
			for k := ci + 1; k < len(candidate.Messages); k++ {
				if isMatchableCand[k] {
					return k
				}
				if candidate.Messages[k].Role == "user" && !candidate.Messages[k].IsSystem {
					break
				}
			}
			return -1
		}
		replyAlreadyArchived := func(k int) bool {
			if matchedCand[k] {
				return true
			}
			uuid := candidate.Messages[k].SourceUUID
			return uuid != "" && archivedSourceUUIDs[uuid]
		}

		// Measure how many matched-turn prompts at or after priorCountedStart
		// appear in candidate so restored prompts preceding previously
		// checkpoint-only replies (whose prompt was never counted in prior)
		// are counted once and stay idempotent across repeat syncs/rebuilds.
		matchedAtOrAfterUsers := 0
		matchedAtOrAfterNonUser := 0
		for ci, m := range candidate.Messages {
			if isMatchableCand[ci] {
				continue
			}
			nextMatchable := findNextMatchable(ci)
			if nextMatchable < 0 || !replyAlreadyArchived(nextMatchable) {
				continue
			}
			if priorCountedStart != nil && m.Timestamp != "" && SessionTimeAfter(priorCountedStart, &m.Timestamp) {
				continue
			}
			if m.Role == "user" && !m.IsSystem {
				matchedAtOrAfterUsers++
			} else {
				matchedAtOrAfterNonUser++
			}
		}
		missingMatchedUsers := max(0, matchedAtOrAfterUsers-prior.Session.UserMessageCount)
		missingMatchedNonUser := max(0, matchedAtOrAfterNonUser-priorOmittedNonUser)
		var lastPriorMsgTS *string
		for i := range prior.Messages {
			if ts := prior.Messages[i].Timestamp; ts != "" {
				lastPriorMsgTS = laterSessionTime(lastPriorMsgTS, &ts)
			}
		}
		prunedPrefixUsers := 0
		if len(anchors) > 0 {
			firstAnchorPrior := anchors[0].priorIdx
			firstAnchorCand := anchors[0].candIdx
			for pi := range firstAnchorPrior {
				if prior.Messages[pi].Role == "assistant" {
					prunedPrefixUsers++
				}
			}
			candUsersBeforeFirst := 0
			for ci := range firstAnchorCand {
				if !isMatchableCand[ci] && candidate.Messages[ci].Role == "user" && !candidate.Messages[ci].IsSystem {
					candUsersBeforeFirst++
				}
			}
			if candUsersBeforeFirst == 0 && candidate.Messages[firstAnchorCand].Role == "assistant" {
				prunedPrefixUsers++
			}
		}
		historicalCandUsers := 0
		historicalCandNonUser := 0
		if len(anchors) > 0 {
			for ci := range lastAnchorCand {
				if isMatchableCand[ci] {
					continue
				}
				m := candidate.Messages[ci]
				if priorCountedStart != nil && m.Timestamp != "" && SessionTimeAfter(priorCountedStart, &m.Timestamp) {
					continue
				}
				if m.Role == "user" && !m.IsSystem {
					historicalCandUsers++
				} else {
					historicalCandNonUser++
				}
			}
		}
		tailPendingUsers := max(0, prior.Session.UserMessageCount-(max(matchedAtOrAfterUsers, historicalCandUsers)+prunedPrefixUsers))
		tailPendingNonUser := max(0, priorOmittedNonUser-max(matchedAtOrAfterNonUser, historicalCandNonUser))
		pendingWindowUsers := 0
		pendingWindowNonUser := 0
		if len(anchors) == 0 {
			pendingWindowUsers = prior.Session.UserMessageCount
			pendingWindowNonUser = priorOmittedNonUser
		}

		for ci, m := range candidate.Messages {
			if isMatchableCand[ci] {
				continue
			}
			nextMatchable := findNextMatchable(ci)
			isUserPrompt := m.Role == "user" && !m.IsSystem
			countIt := false
			switch {
			case nextMatchable >= 0 && replyAlreadyArchived(nextMatchable):
				if priorCountedStart != nil && m.Timestamp != "" && SessionTimeAfter(priorCountedStart, &m.Timestamp) {
					countIt = true
				} else if isUserPrompt && missingMatchedUsers > 0 {
					countIt = true
					missingMatchedUsers--
				} else if !isUserPrompt && missingMatchedNonUser > 0 {
					countIt = true
					missingMatchedNonUser--
				}
			case nextMatchable >= 0:
				// This prompt belongs to a newly inserted assistant reply.
				// Skip prompts already counted as pending before the reply
				// arrived, while still counting a new turn's prompt that
				// happens to share the previous reply's timestamp when prior
				// has no evidence of an already-counted pending prompt.
				if len(anchors) > 0 {
					inTail := ci > lastAnchorCand
					if inTail && priorEnd != nil && m.Timestamp != "" && !SessionTimeAfter(&m.Timestamp, priorEnd) {
						afterLastMsg := lastPriorMsgTS != nil && SessionTimeAfter(&m.Timestamp, lastPriorMsgTS)
						switch {
						case afterLastMsg:
							countIt = false
							if isUserPrompt && tailPendingUsers > 0 {
								tailPendingUsers--
							} else if !isUserPrompt && tailPendingNonUser > 0 {
								tailPendingNonUser--
							}
						case isUserPrompt && tailPendingUsers > 0:
							tailPendingUsers--
							countIt = false
						case !isUserPrompt && tailPendingNonUser > 0:
							tailPendingNonUser--
							countIt = false
						default:
							countIt = true
						}
					} else {
						countIt = true
					}
				} else {
					inPriorWindow := priorEnd != nil && m.Timestamp != "" &&
						!SessionTimeAfter(&m.Timestamp, priorEnd) &&
						(priorCountedStart == nil || !SessionTimeAfter(priorCountedStart, &m.Timestamp))
					switch {
					case inPriorWindow && isUserPrompt && pendingWindowUsers > 0:
						pendingWindowUsers--
					case inPriorWindow && !isUserPrompt && pendingWindowNonUser > 0:
						pendingWindowNonUser--
					default:
						countIt = true
					}
				}
			default:
				// Prompt-only turn with no following reply in candidate: count
				// if strictly after priorEnd (new pending prompt) or strictly
				// before priorCountedStart (recovered historical prompt-only turn).
				if m.Timestamp != "" {
					if priorEnd == nil || SessionTimeAfter(&m.Timestamp, priorEnd) {
						countIt = true
					} else if priorCountedStart != nil && SessionTimeAfter(priorCountedStart, &m.Timestamp) {
						countIt = true
					}
				}
			}
			if countIt {
				addedNonStoredMsgs++
				if isUserPrompt {
					addedUsers++
				}
			}
		}
	}

	contentChanged := insertedCount > 0 || addedNonStoredMsgs > 0 || toolsUpdated || upgradedPrior || metadataChanged
	if !contentChanged && len(candidate.Parsed.UsageEvents) == 0 &&
		len(candidate.Parsed.Session.CopilotChildRequestCosts) == 0 {
		return preserve, ctx.Err()
	}

	merged := make([]db.Message, len(items))
	fromPriorRaw := make([]bool, len(items))
	priorHadModelRaw := make([]bool, len(items))
	for i, it := range items {
		merged[i] = it.msg
		fromPriorRaw[i] = it.fromPrior
		priorHadModelRaw[i] = it.priorHadModel
	}
	merged, _ = ApplyBlockedResultCategories(merged, options.BlockedResultCategories)
	for i := range merged {
		merged[i].Ordinal = i
		merged[i].SessionID = candidate.Session.ID
	}

	var fromPriorProjected []bool
	var priorHadModelProjected []bool
	if !usageOnly {
		fromPriorProjected = fromPriorRaw
		priorHadModelProjected = priorHadModelRaw
	} else {
		fromPriorProjected = make([]bool, 0, len(merged))
		priorHadModelProjected = make([]bool, 0, len(merged))
		for i := range merged {
			_, proj := db.ProjectSessionForStoragePolicy(candidate.Session, merged[i:i+1], options.ArchiveContent)
			if len(proj) == 1 {
				fromPriorProjected = append(fromPriorProjected, fromPriorRaw[i])
				priorHadModelProjected = append(priorHadModelProjected, priorHadModelRaw[i])
			}
		}
	}

	origCandMsgs := candidate.Messages
	candidate.Messages = merged
	session := &candidate.Session
	session.StartedAt = earlierSessionTime(prior.Session.StartedAt, session.StartedAt)
	session.EndedAt = laterSessionTime(prior.Session.EndedAt, session.EndedAt)
	if len(items) > 0 && !items[0].fromPrior {
		if firstPrompt := firstNonEmptyUserMessage(merged); firstPrompt != "" {
			session.FirstMessage = &firstPrompt
		} else if prior.Session.FirstMessage != nil {
			session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
		}
	} else if prior.Session.FirstMessage != nil {
		session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
	}
	if !candidate.Parsed.Session.SessionNamePresent && stringPtrEmpty(session.SessionName) && prior.Session.SessionName != nil {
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
		session.MessageCount = prior.Session.MessageCount + insertedCount + addedNonStoredMsgs
		session.UserMessageCount = prior.Session.UserMessageCount + addedUsers
		candidate.Parsed.Session.CountsAuthoritative = true
	} else {
		// Preserve omitted-row offsets from earlier usage-only storage across
		// initial restoration and subsequent syncs while history remains
		// incomplete, subtracting prompts restored for already-archived turns.
		priorStoredUsers := 0
		for _, m := range prior.Messages {
			if m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult {
				priorStoredUsers++
			}
		}
		omittedMsgs := max(0, prior.Session.MessageCount-len(prior.Messages))
		omittedUsers := max(0, prior.Session.UserMessageCount-priorStoredUsers)
		if omittedMsgs > 0 || omittedUsers > 0 {
			restoredMsgs := 0
			restoredUsers := 0
			for ci, m := range origCandMsgs {
				if matchedCand[ci] || m.Role == "assistant" || m.IsCompactBoundary {
					continue
				}
				nextReply := -1
				for k := ci + 1; k < len(origCandMsgs); k++ {
					if origCandMsgs[k].Role == "assistant" || origCandMsgs[k].IsCompactBoundary {
						nextReply = k
						break
					}
					if origCandMsgs[k].Role == "user" && !origCandMsgs[k].IsSystem {
						break
					}
				}
				isRestored := false
				switch {
				case nextReply >= 0 && matchedCandWasStub[nextReply]:
					isRestored = true
				case nextReply < 0 && priorEnd != nil && m.Timestamp != "" && !SessionTimeAfter(&m.Timestamp, priorEnd):
					isRestored = true
				}
				if isRestored {
					restoredMsgs++
					if m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult {
						restoredUsers++
					}
				}
			}
			remOmittedMsgs := max(0, omittedMsgs-restoredMsgs)
			remOmittedUsers := max(0, omittedUsers-restoredUsers)
			mergedUsers := 0
			for _, m := range merged {
				if m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult {
					mergedUsers++
				}
			}
			session.MessageCount = len(merged) + remOmittedMsgs
			session.UserMessageCount = mergedUsers + remOmittedUsers
			candidate.Parsed.Session.CountsAuthoritative = remOmittedMsgs > 0 || remOmittedUsers > 0
		} else {
			candidate.Parsed.Session.CountsAuthoritative = false
		}
	}
	if err := ApplySessionMessageDerivedFieldsContext(ctx, session, merged, candidate.Parsed.Session.CountsAuthoritative); err != nil {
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
		TruncatedCopilotFromPrior:       fromPriorProjected,
		TruncatedCopilotPriorHadModel:   priorHadModelProjected,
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

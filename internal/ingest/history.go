package ingest

import (
	"context"
	"slices"
	"strconv"
	"strings"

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
	Session         db.Session
	Messages        []db.Message
	UsageEvents     []db.UsageEvent
	LoadUsageEvents func(context.Context) ([]db.UsageEvent, error)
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
	case parser.AgentAntigravityCLI:
		if candidate.Parsed.Session.TranscriptFidelity != parser.TranscriptFidelitySummary {
			return result, ctx.Err()
		}
		if err := prior.loadMessages(ctx); err != nil {
			return HistoryResult{}, err
		}
		if len(prior.Messages) > 0 && !slices.ContainsFunc(prior.Messages, isAntigravityPreview) {
			candidate.Parsed.UsageEvents = slices.Clone(candidate.Parsed.UsageEvents)
			messages := slices.Clone(prior.Messages)
			// Match each occurrence once. Timestamp and source identity distinguish
			// repeated replies when the fallback contains only a later turn.
			ordinals := make(map[int]int)
			used := make(map[int]bool)
			for _, current := range candidate.Messages {
				if current.SourceUUID == "" && current.Timestamp == "" {
					oldCount, newCount := 0, 0
					for _, m := range prior.Messages {
						if m.Role == current.Role && m.Content == current.Content {
							oldCount++
						}
					}
					for _, m := range candidate.Messages {
						if m.Role == current.Role && m.Content == current.Content {
							newCount++
						}
					}
					if oldCount > 0 && oldCount != newCount {
						continue
					}
				}
				for i, old := range prior.Messages {
					if used[i] || old.Role != current.Role || old.Content != current.Content {
						continue
					}
					if current.SourceUUID != "" && old.SourceUUID != current.SourceUUID ||
						current.Timestamp != "" && old.Timestamp != current.Timestamp {
						continue
					}
					ordinals[current.Ordinal] = old.Ordinal
					used[i] = true
					break
				}
				if _, matched := ordinals[current.Ordinal]; !matched && prior.Session.TranscriptFidelity == parser.TranscriptFidelitySummary &&
					!slices.ContainsFunc(prior.Messages, func(old db.Message) bool {
						return old.Role == current.Role && old.Content == current.Content &&
							(current.SourceUUID == "" || old.SourceUUID == current.SourceUUID) &&
							(current.Timestamp == "" || old.Timestamp == current.Timestamp)
					}) {
					oldOrdinal := current.Ordinal
					current.Ordinal = len(messages)
					ordinals[oldOrdinal] = current.Ordinal
					messages = append(messages, current)
				}
			}
			for i := range candidate.Parsed.UsageEvents {
				event := &candidate.Parsed.UsageEvents[i]
				if event.MessageOrdinal != nil {
					mapped, ok := ordinals[*event.MessageOrdinal]
					event.MessageOrdinal = nil
					if ok {
						event.MessageOrdinal = &mapped
					}
				}
			}
			var err error
			candidate.Parsed.UsageEvents, _, err = reconcileAntigravityUsage(ctx, candidate.Parsed.UsageEvents, prior, nil)
			if err != nil {
				return HistoryResult{}, err
			}
			candidate.Messages = messages
			candidate.Session.TotalOutputTokens, candidate.Session.HasTotalOutputTokens,
				candidate.Session.PeakContextTokens, candidate.Session.HasPeakContextTokens, err = UsageEventTokenTotalsContext(ctx, candidate.Parsed.UsageEvents, false)
			if err != nil {
				return HistoryResult{}, err
			}
			if !candidate.Session.HasTotalOutputTokens {
				candidate.Session.TotalOutputTokens = prior.Session.TotalOutputTokens
				candidate.Session.HasTotalOutputTokens = prior.Session.HasTotalOutputTokens
			}
			if !candidate.Session.HasPeakContextTokens {
				candidate.Session.PeakContextTokens = prior.Session.PeakContextTokens
				candidate.Session.HasPeakContextTokens = prior.Session.HasPeakContextTokens
			}
			candidate.Session.TranscriptFidelity = prior.Session.TranscriptFidelity
			if prior.Session.StartedAt != nil && (candidate.Session.StartedAt == nil || *prior.Session.StartedAt < *candidate.Session.StartedAt) {
				candidate.Session.StartedAt = prior.Session.StartedAt
			}
			if prior.Session.EndedAt != nil && (candidate.Session.EndedAt == nil || *prior.Session.EndedAt > *candidate.Session.EndedAt) {
				candidate.Session.EndedAt = prior.Session.EndedAt
			}
			candidate.Session.FirstMessage = cloneStringPtr(prior.Session.FirstMessage)
			if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, candidate.Messages, false); err != nil {
				return HistoryResult{}, err
			}
			result.Candidate = candidate
			result.Action = HistoryMerge
			result.PriorContributed = true
			return result, ctx.Err()
		}
		for _, message := range prior.Messages {
			if !isAntigravityPreview(message) {
				continue
			}
			current := slices.IndexFunc(candidate.Messages, isAntigravityPreview)
			if current >= 0 {
				if !strings.HasPrefix(message.Content, candidate.Messages[current].Content) || len(message.Content) <= len(candidate.Messages[current].Content) {
					break
				}
				candidate.Messages = slices.Clone(candidate.Messages)
				message.Ordinal = candidate.Messages[current].Ordinal
				candidate.Messages[current] = message
				if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, candidate.Messages, candidate.Parsed.Session.CountsAuthoritative); err != nil {
					return HistoryResult{}, err
				}
				result.Candidate = candidate
				result.Action = HistoryMerge
				result.PriorContributed = true
				break
			}
			candidate.Messages = append(candidate.Messages, message)
			slices.SortStableFunc(candidate.Messages, func(a, b db.Message) int { return strings.Compare(a.Timestamp, b.Timestamp) })
			ordinals := make(map[int]int, len(candidate.Messages)-1)
			for i := range candidate.Messages {
				if !isAntigravityPreview(candidate.Messages[i]) {
					ordinals[candidate.Messages[i].Ordinal] = i
				}
				candidate.Messages[i].Ordinal = i
			}
			candidate.Parsed.UsageEvents = slices.Clone(candidate.Parsed.UsageEvents)
			for i := range candidate.Parsed.UsageEvents {
				if ordinal := candidate.Parsed.UsageEvents[i].MessageOrdinal; ordinal != nil {
					if mapped, ok := ordinals[*ordinal]; ok {
						candidate.Parsed.UsageEvents[i].MessageOrdinal = &mapped
					}
				}
			}
			if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, candidate.Messages, candidate.Parsed.Session.CountsAuthoritative); err != nil {
				return HistoryResult{}, err
			}
			result.Candidate = candidate
			result.Action = HistoryMerge
			result.PriorContributed = true
			break
		}
		if slices.ContainsFunc(prior.Messages, isAntigravityPreview) {
			candidate = result.Candidate
			ordinals := make(map[int]int)
			for _, old := range prior.Messages {
				match := -1
				for i, current := range candidate.Messages {
					if old.Role == current.Role && old.Content == current.Content && (old.Timestamp == "" || old.Timestamp == current.Timestamp) {
						if match >= 0 {
							match = -1
							break
						}
						match = i
					}
				}
				if match >= 0 {
					ordinals[old.Ordinal] = candidate.Messages[match].Ordinal
				}
			}
			var added bool
			var err error
			candidate.Parsed.UsageEvents, added, err = reconcileAntigravityUsage(ctx, slices.Clone(candidate.Parsed.UsageEvents), prior, ordinals)
			if err != nil {
				return HistoryResult{}, err
			}
			if added {
				candidate.Session.TotalOutputTokens, candidate.Session.HasTotalOutputTokens,
					candidate.Session.PeakContextTokens, candidate.Session.HasPeakContextTokens, err = UsageEventTokenTotalsContext(ctx, candidate.Parsed.UsageEvents, false)
				if err != nil {
					return HistoryResult{}, err
				}
				result.Candidate = candidate
				result.Action = HistoryMerge
				result.PriorContributed = true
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

// reconcileAntigravityUsage retains unmatched archived usage, optionally remapping its message references.
func reconcileAntigravityUsage(ctx context.Context, events []parser.ParsedUsageEvent, prior *PriorSession, remap map[int]int) ([]parser.ParsedUsageEvent, bool, error) {
	if prior.LoadUsageEvents != nil {
		events, err := prior.LoadUsageEvents(ctx)
		if err != nil {
			return nil, false, err
		}
		prior.UsageEvents = events
	}
	type usageKey struct {
		dedup, model, at                                         string
		ordinal, input, output, cacheRead, cacheWrite, reasoning int
	}
	key := func(event parser.ParsedUsageEvent) usageKey {
		k := usageKey{dedup: event.DedupKey}
		if k.dedup != "" {
			return k
		}
		k.model, k.at = event.Model, event.OccurredAt
		if k.at == "" {
			k.ordinal = -1
			if event.MessageOrdinal != nil {
				k.ordinal = *event.MessageOrdinal
			}
			k.input, k.output = event.InputTokens, event.OutputTokens
			k.cacheRead, k.cacheWrite, k.reasoning = event.CacheReadInputTokens, event.CacheCreationInputTokens, event.ReasoningTokens
		}
		return k
	}
	seen := make(map[usageKey]int)
	for _, event := range events {
		seen[key(event)]++
	}
	added := false
	for _, event := range prior.UsageEvents {
		retained := parser.ParsedUsageEvent{
			MessageOrdinal: event.MessageOrdinal, Source: event.Source, Model: event.Model, ProviderID: event.ProviderID,
			InputTokens: event.InputTokens, OutputTokens: event.OutputTokens,
			CacheCreationInputTokens: event.CacheCreationInputTokens, CacheReadInputTokens: event.CacheReadInputTokens,
			ReasoningTokens: event.ReasoningTokens, Cost: event.Cost, CostStatus: event.CostStatus, CostSource: event.CostSource,
			OccurredAt: event.OccurredAt, DedupKey: event.DedupKey,
		}
		if remap != nil && retained.MessageOrdinal != nil {
			mapped, ok := remap[*retained.MessageOrdinal]
			retained.MessageOrdinal = nil
			if ok {
				retained.MessageOrdinal = &mapped
			}
		}
		k := key(retained)
		if seen[k] > 0 {
			seen[k]--
			continue
		}
		events = append(events, retained)
		added = true
	}
	return events, added, nil
}

func isAntigravityPreview(m db.Message) bool {
	return m.Role == string(parser.RoleAssistant) && strings.HasPrefix(m.Content, parser.AntigravityCLIPreviewHeader)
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

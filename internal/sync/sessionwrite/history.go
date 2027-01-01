package sessionwrite

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/openclaw"
)

// keepsArchivedUsage reports whether archived usage records survive a parse
// that no longer contains them: Fx logs, Qwen transcripts, which can be cut
// short while the archive keeps their replies, and Alma threads, whose
// auxiliary usage rows Alma deletes after 90 days. Records without a key cannot
// be matched to the parse, so the parse replaces them.
func keepsArchivedUsage(s parser.ParsedSession) bool {
	return s.Agent == parser.AgentQwen || s.Agent == parser.AgentAlma ||
		(s.Agent == parser.AgentFx && filepath.Base(s.File.Path) == "log.jsonl")
}

// hasUnresolvedPersistedToolResult reports whether any parsed Claude or
// iCodeMate tool_result could not resolve a persisted-output side file,
// over the cheap parser-level carriers, before any store read.
func hasUnresolvedPersistedToolResult(messages []parser.ParsedMessage) bool {
	for _, message := range messages {
		for _, toolResult := range message.ToolResults {
			if toolResult.PersistedOutputUnresolved {
				return true
			}
		}
	}
	return false
}

func (w *Writer) archivedUsageEvents(ctx context.Context, id string) ([]db.UsageEvent, error) {
	reader, ok := w.historyStore().(interface {
		GetUsageEvents(context.Context, string) ([]db.UsageEvent, error)
	})
	if !ok {
		return nil, fmt.Errorf("keep token counts of %s: the archive cannot read usage events", id)
	}
	return reader.GetUsageEvents(ctx, id)
}

// keepArchivedUsage adds back the archived records the parse no longer
// contains, and restores the model of a parsed record that lost it, such as a
// Qwen child's after its .meta.json is deleted.
func (w *Writer) keepArchivedUsage(ctx context.Context, prepared *ingest.PreparedSession) error {
	s := &prepared.Session
	events, err := w.archivedUsageEvents(ctx, s.ID)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.DedupKey == "" || strings.HasSuffix(event.DedupKey, "|v2") {
			continue
		}
		if i := slices.IndexFunc(prepared.UsageEvents, func(current db.UsageEvent) bool { return current.DedupKey == event.DedupKey }); i >= 0 {
			prepared.UsageEvents[i].Model = cmp.Or(prepared.UsageEvents[i].Model, event.Model)
			continue
		}
		prepared.UsageEvents = append(prepared.UsageEvents, event)
		s.TotalOutputTokens += event.OutputTokens
		s.HasTotalOutputTokens = s.HasTotalOutputTokens || event.OutputTokens > 0
	}
	return nil
}

// keepGrokDeductions keeps the archived usage of prompts that include a subagent
// whose log is gone. The archive took the subagent's part out while the log was
// there, and the subagent's own session still counts it. The parse can do better
// for a prompt with several subagents, when the log of another one came back. So
// the smaller usage wins: full usage minus what could be taken out.
func (w *Writer) keepGrokDeductions(
	ctx context.Context, prepared *ingest.PreparedSession, prompts []string,
) error {
	s := &prepared.Session
	events, err := w.archivedUsageEvents(ctx, s.ID)
	if err != nil {
		return err
	}
	// A migrated session marks its old keys.
	key := func(event db.UsageEvent) string { return strings.TrimPrefix(event.DedupKey, "legacy:") }
	tokens := func(events []db.UsageEvent, include func(db.UsageEvent) bool) int {
		total := 0
		for _, event := range events {
			if include(event) {
				total += event.InputTokens + event.OutputTokens + event.CacheReadInputTokens
			}
		}
		return total
	}
	for _, prompt := range slices.Compact(slices.Sorted(slices.Values(prompts))) {
		ofPrompt := func(event db.UsageEvent) bool { return strings.HasPrefix(key(event), prompt) }
		archived := slices.DeleteFunc(slices.Clone(events), func(event db.UsageEvent) bool { return !ofPrompt(event) })
		if len(archived) == 0 || tokens(archived, ofPrompt) >= tokens(prepared.UsageEvents, ofPrompt) {
			continue
		}
		prepared.UsageEvents = slices.DeleteFunc(prepared.UsageEvents, func(parsed db.UsageEvent) bool {
			if !ofPrompt(parsed) {
				return false
			}
			s.TotalOutputTokens -= parsed.OutputTokens
			for i := range archived {
				if key(archived[i]) == key(parsed) {
					archived[i].DedupKey = parsed.DedupKey
				}
			}
			return true
		})
		for _, event := range archived {
			s.TotalOutputTokens += event.OutputTokens
		}
		prepared.UsageEvents = append(prepared.UsageEvents, archived...)
	}
	return nil
}

func (w *Writer) keepGrokUsage(
	ctx context.Context, prepared *ingest.PreparedSession, missing parser.GrokMissingUsage,
) error {
	s := &prepared.Session
	prior, err := w.historyStore().GetSessionFull(ctx, s.ID)
	if err != nil || prior == nil {
		return err
	}
	events, err := w.archivedUsageEvents(ctx, s.ID)
	if err != nil {
		return err
	}
	// Before migration the archive holds only unprefixed 1.x keys.
	legacyOnly := prior.FilePath != nil && !parser.IsGrokAgentHostSourcePath(*prior.FilePath)
	legacyTurns := make(map[string]struct{})
	// A 1.x signals.json total can survive without any billing rows. Remove
	// all archived events first, including 2.x turns the new snapshot replaces.
	signalOutput := prior.TotalOutputTokens
	restoredLegacyOutput := false
	for _, event := range events {
		signalOutput -= event.OutputTokens
		if legacyOnly {
			event.DedupKey = "legacy:" + event.DedupKey
		}
		legacy := strings.HasPrefix(event.DedupKey, "legacy:")
		if (legacy && !missing.Legacy) || (!legacy && !missing.Unified) {
			continue
		}
		if legacy && event.OutputTokens > 0 {
			restoredLegacyOutput = true
		}
		if legacyOnly {
			legacyTurns[strings.TrimSuffix(event.DedupKey, ":"+event.Model)] = struct{}{}
		}
		prepared.UsageEvents = append(prepared.UsageEvents, event)
		s.TotalOutputTokens += event.OutputTokens
		s.HasTotalOutputTokens = s.HasTotalOutputTokens || event.OutputTokens > 0
	}
	// Detailed rows replace the signal fallback. Otherwise prefer the live
	// signals.json total over the archived one.
	if restoredLegacyOutput {
		s.TotalOutputTokens -= missing.SignalOutput
	} else if missing.Legacy && missing.SignalOutput == 0 && signalOutput > 0 {
		s.TotalOutputTokens += signalOutput
		s.HasTotalOutputTokens = true
	}
	if s.TranscriptFidelity == parser.TranscriptFidelitySummary {
		// Billing rows omit unattributed turns. A 2.x summary stores two
		// messages per turn (a title alone contributes just one message).
		if missing.LegacyTurns {
			saved := prior.GrokLegacyTurns()
			if legacyOnly {
				saved = max(prior.UserMessageCount, len(legacyTurns))
			}
			s.SetGrokLegacyTurns(max(saved, s.GrokLegacyTurns()))
		}
		unified := missing.UnifiedTurns
		if missing.Unified && !legacyOnly && prior.TranscriptFidelity == parser.TranscriptFidelitySummary {
			unified = prior.MessageCount/2 - prior.GrokLegacyTurns()
		}
		if turns := s.GrokLegacyTurns() + unified; turns > 0 {
			s.UserMessageCount, s.MessageCount = turns, 2*turns
		}
	}
	return nil
}

// keepCodexCloudUsage copies onto prepared the token counts and plan usage
// its mirror file lost; see ingest.CarryCodexCloudUsage.
func (w *Writer) keepCodexCloudUsage(
	ctx context.Context, prepared *ingest.PreparedSession,
) error {
	store := w.historyStore()
	stored, err := store.GetSessionFull(ctx, prepared.Session.ID)
	if err != nil || stored == nil {
		return err
	}
	events, err := w.archivedUsageEvents(ctx, prepared.Session.ID)
	if err != nil {
		return err
	}
	plan, err := store.GetSessionPlanUsage(ctx, prepared.Session.ID)
	if err != nil {
		return err
	}
	if ingest.CarryCodexCloudUsage(prepared, ingest.CodexCloudPrior{
		Session: *stored, UsageEvents: events, PlanUsage: plan,
		Current: stored.DataVersion >= db.AgentDataVersion(parser.AgentCodexCloud),
	}) {
		log.Printf("codex-cloud: kept saved usage figures of %s that the mirror file no longer holds", prepared.Session.ID)
	}
	return nil
}

func (w *Writer) HistoryDB() *archivedb.DB {
	if archive, ok := w.ArchiveStore.(*archivedb.DB); ok {
		return archive
	}
	return w.DB
}

func (w *Writer) historyStore() archivedb.Store {
	if w.ArchiveStore != nil {
		return w.ArchiveStore
	}
	return w.DB
}

// ShouldPreserveTruncatedCopilotResults decides once before any writes how
// each parsed session from one incomplete rotated Copilot transcript interacts
// with archived history:
//   - If no member is archived yet (first import), every member gets
//     TruncatedCopilotAllow.
//   - If any member is already archived, archived members get
//     TruncatedCopilotUnset so reconcileTruncatedCopilotHistory preserves their
//     history and appends any genuinely new live turns; unarchived subagents
//     are allowed only when their StartedAt is strictly after the archived
//     group watermark, and preserved (skipped) otherwise.
func (w *Writer) ShouldPreserveTruncatedCopilotResults(
	ctx context.Context, results []parser.ParseResult,
) ([]TruncatedCopilotPolicy, error) {
	policies := make([]TruncatedCopilotPolicy, len(results))
	hasTruncated := false
	for _, pr := range results {
		if pr.Session.Agent == parser.AgentCopilot && pr.Session.IsTruncated {
			hasTruncated = true
			break
		}
	}
	if !hasTruncated {
		return policies, nil
	}
	store := w.historyStore()
	archivedMember := make([]bool, len(results))
	anyArchived := false
	var watermark *string
	for i, pr := range results {
		if pr.Session.Agent != parser.AgentCopilot || !pr.Session.IsTruncated {
			continue
		}
		id := ApplyIDPrefixToID(w.IDPrefix, pr.Session.ID)
		stored, err := store.GetSessionFull(ctx, id)
		if err != nil {
			return nil, err
		}
		if stored != nil && (stored.MessageCount > 0 || stored.NextOrdinal > 0) {
			archivedMember[i] = true
			anyArchived = true
			if stored.EndedAt != nil && (watermark == nil || ingest.SessionTimeAfter(stored.EndedAt, watermark)) {
				watermark = stored.EndedAt
			}
		}
	}
	for i, pr := range results {
		if pr.Session.Agent != parser.AgentCopilot || !pr.Session.IsTruncated {
			continue
		}
		if !anyArchived {
			policies[i] = TruncatedCopilotAllow
			continue
		}
		if archivedMember[i] {
			policies[i] = TruncatedCopilotUnset
			continue
		}
		if !pr.Session.StartedAt.IsZero() && watermark != nil {
			started := pr.Session.StartedAt.UTC().Format(time.RFC3339Nano)
			if ingest.SessionTimeAfter(&started, watermark) {
				policies[i] = TruncatedCopilotAllow
				continue
			}
		}
		policies[i] = TruncatedCopilotPreserve
	}
	return policies, nil
}

// ResolveTruncatedCopilotBatch decides once before any writes how each member
// of an incomplete rotated Copilot transcript in batch interacts with archived
// history; see ShouldPreserveTruncatedCopilotResults.
func (w *Writer) ResolveTruncatedCopilotBatch(ctx context.Context, batch []PendingWrite) error {
	groups := make(map[string][]int)
	for i := range batch {
		pw := batch[i]
		if pw.SourceReserved || pw.TruncatedCopilot != TruncatedCopilotUnset ||
			pw.Sess.Agent != parser.AgentCopilot || !pw.Sess.IsTruncated {
			continue
		}
		key := pw.Sess.File.Path
		if key == "" {
			key = pw.Sess.ID
		}
		groups[key] = append(groups[key], i)
	}
	if len(groups) == 0 {
		return nil
	}
	store := w.historyStore()
	for _, idxs := range groups {
		archived := make([]bool, len(idxs))
		anyArchived := false
		var watermark *string
		for k, idx := range idxs {
			id := ApplyIDPrefixToID(w.IDPrefix, batch[idx].Sess.ID)
			stored, err := store.GetSessionFull(ctx, id)
			if err != nil {
				return err
			}
			if stored != nil && (stored.MessageCount > 0 || stored.NextOrdinal > 0) {
				archived[k] = true
				anyArchived = true
				if stored.EndedAt != nil && (watermark == nil || ingest.SessionTimeAfter(stored.EndedAt, watermark)) {
					watermark = stored.EndedAt
				}
			}
		}
		for k, idx := range idxs {
			if !anyArchived {
				batch[idx].TruncatedCopilot = TruncatedCopilotAllow
				continue
			}
			if archived[k] {
				batch[idx].TruncatedCopilot = TruncatedCopilotUnset
				continue
			}
			if startedAt := batch[idx].Sess.StartedAt; !startedAt.IsZero() && watermark != nil {
				started := startedAt.UTC().Format(time.RFC3339Nano)
				if ingest.SessionTimeAfter(&started, watermark) {
					batch[idx].TruncatedCopilot = TruncatedCopilotAllow
					continue
				}
			}
			batch[idx].TruncatedCopilot = TruncatedCopilotPreserve
		}
	}
	return nil
}

type copilotUsageValKey struct {
	source, model, occurredAt, costSource string
	in, out, cacheCreate, cacheRead, reas int
	hasCost                               bool
	costMicrodollars                      int64
}

func makeCopilotUsageValKey(ev db.UsageEvent) copilotUsageValKey {
	key := copilotUsageValKey{
		source:      ev.Source,
		model:       ev.Model,
		occurredAt:  ev.OccurredAt,
		costSource:  ev.CostSource,
		in:          ev.InputTokens,
		out:         ev.OutputTokens,
		cacheCreate: ev.CacheCreationInputTokens,
		cacheRead:   ev.CacheReadInputTokens,
		reas:        ev.ReasoningTokens,
	}
	if ev.Cost != nil {
		key.hasCost = true
		key.costMicrodollars = ev.Cost.Microdollars
	}
	return key
}

// keepTruncatedCopilotUsage preserves every archived Copilot usage event when
// appending newly arrived live turns to an incomplete rotated journal, and
// appends only genuinely new post-watermark usage events with non-colliding
// dedup keys.
func (w *Writer) keepTruncatedCopilotUsage(
	ctx context.Context,
	prepared *ingest.PreparedSession,
	priorEnd *string,
	addedMsgOutput int,
) error {
	s := &prepared.Session
	prior, err := w.historyStore().GetSessionFull(ctx, s.ID)
	if err != nil || prior == nil {
		return err
	}
	archivedEvents, err := w.archivedUsageEvents(ctx, s.ID)
	if err != nil {
		return err
	}
	if priorEnd == nil {
		priorEnd = prior.EndedAt
	}

	kept := slices.Clone(archivedEvents)
	archivedStoreKeys := make(map[string]bool, len(archivedEvents))
	usedKeys := make(map[string]bool, len(archivedEvents))
	archivedVals := make(map[copilotUsageValKey]int, len(archivedEvents))
	for _, ev := range archivedEvents {
		if ev.DedupKey != "" {
			usedKeys[ev.DedupKey] = true
			if ev.Source == "session-store" {
				archivedStoreKeys[ev.DedupKey] = true
			}
		}
		archivedVals[makeCopilotUsageValKey(ev)]++
	}

	addedEventOutput := 0
	addedBilledEvents := 0
	maxPeakContext := prior.PeakContextTokens
	hasPeakContext := prior.HasPeakContextTokens
	nextPos := len(kept)

	for _, ev := range prepared.UsageEvents {
		if ev.Source == "transcript-output-remainder" {
			continue
		}
		if ev.Source == "session-store" && ev.DedupKey != "" {
			if archivedStoreKeys[ev.DedupKey] {
				continue
			}
			if priorEnd != nil && ev.OccurredAt != "" && ingest.SessionTimeAfter(priorEnd, &ev.OccurredAt) {
				continue
			}
			archivedStoreKeys[ev.DedupKey] = true
		} else {
			vk := makeCopilotUsageValKey(ev)
			if archivedVals[vk] > 0 {
				archivedVals[vk]--
				continue
			}
			if priorEnd == nil || ev.OccurredAt == "" || !ingest.SessionTimeAfter(&ev.OccurredAt, priorEnd) {
				continue
			}
			if ev.DedupKey == "" || usedKeys[ev.DedupKey] {
				for {
					candidateKey := fmt.Sprintf("shutdown:%s:%s:%d", s.ID, ev.Model, nextPos)
					nextPos++
					if !usedKeys[candidateKey] {
						ev.DedupKey = candidateKey
						break
					}
				}
			}
		}
		ev.SessionID = s.ID
		usedKeys[ev.DedupKey] = true
		kept = append(kept, ev)
		if ev.Source != "shutdown" || ev.OutputTokens > 0 || ev.InputTokens > 0 {
			addedBilledEvents++
		}
		addedEventOutput += ev.OutputTokens
		if ev.Source != "shutdown" {
			ctxTokens := ev.InputTokens + ev.CacheCreationInputTokens + ev.CacheReadInputTokens
			if ctxTokens > 0 {
				maxPeakContext = max(maxPeakContext, ctxTokens)
				hasPeakContext = true
			}
		}
	}

	prepared.UsageEvents = kept
	if addedBilledEvents > 0 {
		s.TotalOutputTokens = prior.TotalOutputTokens + addedEventOutput
		s.HasTotalOutputTokens = prior.HasTotalOutputTokens || addedEventOutput > 0
	} else {
		s.TotalOutputTokens = prior.TotalOutputTokens + addedMsgOutput
		s.HasTotalOutputTokens = prior.HasTotalOutputTokens || addedMsgOutput > 0
	}
	if s.TotalOutputTokens < prior.TotalOutputTokens {
		s.TotalOutputTokens = prior.TotalOutputTokens
		s.HasTotalOutputTokens = prior.HasTotalOutputTokens
	}
	s.PeakContextTokens = max(maxPeakContext, s.PeakContextTokens)
	s.HasPeakContextTokens = hasPeakContext || s.HasPeakContextTokens
	return nil
}

func (w *Writer) reconcileProviderHistoryContext(
	ctx context.Context, candidate ingest.Candidate, truncatedCopilot TruncatedCopilotPolicy,
) (ingest.HistoryResult, error) {
	agent := candidate.Parsed.Session.Agent
	if agent == parser.AgentCopilot && candidate.Parsed.Session.IsTruncated {
		switch truncatedCopilot {
		case TruncatedCopilotUnset:
		case TruncatedCopilotPreserve:
			return ingest.HistoryResult{Action: ingest.HistoryPreserve}, nil
		case TruncatedCopilotAllow:
			return ingest.HistoryResult{Action: ingest.HistoryReplace, Candidate: candidate}, nil
		}
	}
	options := ingest.ContentOptions{
		BlockedResultCategories: w.BlockedResultCategories,
		ToolResultImages:        w.ToolResultImages,
		ArchiveContent:          w.DB.ArchiveContent(),
	}
	var prior *ingest.PriorSession
	if candidate.Parsed.Session.KeepStoredGroupKey || ingest.IsEmptiedTranscript(candidate) ||
		agent == parser.AgentGrok || agent == parser.AgentQwenPaw ||
		agent == parser.AgentForge || agent == parser.AgentDeepSeekTUI ||
		agent == parser.AgentKiro ||
		(agent == parser.AgentCopilot && candidate.Parsed.Session.IsTruncated) {
		store := w.historyStore()
		stored, err := store.GetSessionFull(ctx, candidate.Session.ID)
		if err != nil {
			return ingest.HistoryResult{}, err
		}
		if stored != nil {
			prior = &ingest.PriorSession{
				Session: *stored,
				LoadMessages: func(ctx context.Context) ([]db.Message, error) {
					return store.GetAllMessages(ctx, candidate.Session.ID)
				},
			}
		}
	}
	if ingest.RestoresPersistedToolResults(
		agent, candidate.Parsed.Session.File.Path,
	) {
		needsPrior := hasUnresolvedPersistedToolResult(candidate.Parsed.Messages) ||
			(candidate.Parsed.Session.IsTruncated &&
				ingest.IsClaudeFormatTranscript(
					agent, candidate.Parsed.Session.File.Path,
				))
		if (prior == nil || len(prior.Messages) == 0) && needsPrior {
			store := w.historyStore()
			stored, err := store.GetSessionFull(ctx, candidate.Session.ID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			if stored != nil {
				messages, messagesErr := store.GetAllMessages(
					ctx, candidate.Session.ID,
				)
				if messagesErr != nil {
					return ingest.HistoryResult{}, messagesErr
				}
				if len(messages) > 0 {
					prior = &ingest.PriorSession{
						Session: *stored, Messages: messages,
					}
				}
			}
		}
	} else {
		switch agent {
		case parser.AgentFx:
			if filepath.Base(candidate.Parsed.Session.File.Path) != "events.jsonl" {
				break
			}
			stored, err := w.historyStore().GetSessionFull(ctx, candidate.Session.ID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			if stored != nil && stored.FilePath != nil && filepath.Base(*stored.FilePath) == "log.jsonl" && filepath.Base(filepath.Dir(filepath.Dir(*stored.FilePath))) == "v2" {
				return ingest.HistoryResult{Action: ingest.HistoryPreserve}, nil
			}
		case parser.AgentCodeBuddy:
			stored, err := w.historyStore().GetSessionFull(ctx, candidate.Session.ID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			if stored != nil && stored.FilePath != nil &&
				ingest.RestoresPersistedToolResults(parser.AgentCodeBuddy, *stored.FilePath) {
				// An older 4.x manifest must never overwrite an archived 5.x
				// transcript with the same session ID, even after the 5.x file
				// is removed from disk.
				return ingest.HistoryResult{Action: ingest.HistoryPreserve}, nil
			}
		case parser.AgentOpenClaw:
			path := candidate.Parsed.Session.File.Path
			_, _, sqliteMember := parser.ParseVirtualSourcePathForBase(path, "openclaw-agent.sqlite")
			if sqliteMember {
				if !candidate.Parsed.Session.HasOpenClawStrippedNavigation {
					break
				}
				store := w.historyStore()
				stored, err := store.GetSessionFull(ctx, candidate.Session.ID)
				if err != nil {
					return ingest.HistoryResult{}, err
				}
				if stored != nil {
					prior = &ingest.PriorSession{
						Session: *stored,
						LoadMessages: func(ctx context.Context) ([]db.Message, error) {
							return store.GetAllMessages(ctx, candidate.Session.ID)
						},
					}
				}
				break
			}
			if !openclaw.IsOpenClawSessionFile(filepath.Base(path)) || candidate.Session.FilePath == nil {
				break
			}
			store := w.historyStore()
			stored, err := store.GetSessionFull(ctx, candidate.Session.ID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			if stored != nil && stored.FilePath != nil &&
				SameReconciliationSourcePath(*candidate.Session.FilePath, *stored.FilePath) &&
				len(candidate.Messages) < stored.MessageCount {
				// A shortened copy of the same legacy file is incomplete history.
				// Different sources and SQLite members remain authoritative.
				return ingest.HistoryResult{Action: ingest.HistoryPreserve}, nil
			}
		case parser.AgentCodexCloud:
			stored, err := w.historyStore().GetSessionFull(ctx, candidate.Session.ID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			if stored == nil {
				break
			}
			if reason := ingest.CodexCloudKeepReason(len(candidate.Messages), ingest.CodexCloudPrior{
				Session: *stored,
				Current: stored.DataVersion >= db.AgentDataVersion(parser.AgentCodexCloud),
			}); reason != "" {
				log.Printf("codex-cloud: kept the saved copy of %s because %s; the saved copy stays until a copy with as many messages replaces it",
					candidate.Session.ID, reason)
				return ingest.HistoryResult{Action: ingest.HistoryPreserve}, nil
			}
		case parser.AgentVSCopilot:
			store := w.historyStore()
			stored, err := store.GetSessionFull(ctx, candidate.Session.ID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			if stored != nil {
				messages, err := store.GetAllMessages(ctx, candidate.Session.ID)
				if err != nil {
					return ingest.HistoryResult{}, err
				}
				if len(messages) > 0 {
					prior = &ingest.PriorSession{
						Session: *stored, Messages: messages,
					}
				}
			}
		default:
			if ingest.IsOpenCodeFormatStorageAgent(agent) {
				store := w.historyStore()
				stored, err := store.GetSessionFull(
					ctx, candidate.Session.ID,
				)
				if err != nil {
					return ingest.HistoryResult{}, err
				}
				if stored != nil {
					messages, err := store.GetAllMessages(
						ctx, candidate.Session.ID,
					)
					if err != nil {
						return ingest.HistoryResult{}, err
					}
					if len(messages) > 0 {
						prior = &ingest.PriorSession{
							Session: *stored, Messages: messages,
						}
					}
				}
			}
		}
	}
	result, err := ingest.ReconcileProviderHistory(
		ctx, candidate, prior, options,
	)
	if err != nil || prior == nil {
		return result, err
	}
	switch result.Action {
	case ingest.HistoryReplace:
		// Replacement needs no history reconciliation notice.
	case ingest.HistoryPreserve:
		log.Printf(
			"preserve %s %s: reparse looks incomplete relative to archived transcript (%d stored messages, %d parsed messages)",
			agent, candidate.Session.ID, prior.Session.MessageCount, len(candidate.Messages),
		)
	case ingest.HistoryMerge:
		log.Printf(
			"merge %s %s: reparse updated archived messages while retaining archived transcript rows (%d stored messages, %d parsed messages)",
			agent, candidate.Session.ID, len(prior.Messages), len(candidate.Messages),
		)
	}
	return result, nil
}

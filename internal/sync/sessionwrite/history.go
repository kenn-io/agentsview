package sessionwrite

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"os"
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

func (w *Writer) reconcileProviderHistoryContext(
	ctx context.Context, candidate ingest.Candidate,
) (ingest.HistoryResult, error) {
	agent := candidate.Parsed.Session.Agent
	options := ingest.ContentOptions{
		BlockedResultCategories: w.BlockedResultCategories,
		ToolResultImages:        w.ToolResultImages,
		ArchiveContent:          w.DB.ArchiveContent(),
	}
	var prior *ingest.PriorSession
	if candidate.Parsed.Session.KeepStoredGroupKey || ingest.IsEmptiedTranscript(candidate) ||
		agent == parser.AgentGrok || agent == parser.AgentQwenPaw ||
		agent == parser.AgentForge || agent == parser.AgentDeepSeekTUI {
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
	var primeSubagentEffectiveAttr parser.PrimeParentAttribution
	hasPrimeSubagentEffectiveAttr := false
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
		case parser.AgentPrimeAgent:
			if prior != nil {
				break
			}
			store := w.historyStore()
			stored, err := store.GetSessionFull(ctx, candidate.Session.ID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			// Apply remote host ID prefix to parser-collected sibling summaries
			// so disk sibling IDs match archived DB child IDs.
			if w.IDPrefix != "" && len(candidate.Parsed.Session.PrimeChildSiblings) > 0 {
				prefixed := make([]parser.PrimeChildUsageSummary, len(candidate.Parsed.Session.PrimeChildSiblings))
				for i, sib := range candidate.Parsed.Session.PrimeChildSiblings {
					if sib.ID != "" {
						sib.ID = ApplyIDPrefixToID(w.IDPrefix, sib.ID)
					}
					prefixed[i] = sib
				}
				candidate.Parsed.Session.PrimeChildSiblings = prefixed
			}
			isSubagent := candidate.Session.RelationshipType == string(parser.RelSubagent)
			if !isSubagent {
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
			var diskAttr parser.PrimeParentAttribution
			hasDiskParentAttr := candidate.Parsed.Session.PrimeChildParentAttr != nil &&
				candidate.Parsed.Session.PrimeChildParentAttr.TotalDelta.NonZero()
			if hasDiskParentAttr {
				diskAttr = *candidate.Parsed.Session.PrimeChildParentAttr
			}
			archivedParent, archivedParentAttr, hasArchivedParentAttr, err := w.primeArchivedParent(ctx, candidate.Session.ParentSessionID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			var effectiveAttr parser.PrimeParentAttribution
			hasEffectiveAttr := false
			switch {
			case hasArchivedParentAttr:
				effectiveAttr = archivedParentAttr
				hasEffectiveAttr = true
			case hasDiskParentAttr && archivedParent != nil &&
				archivedParent.DataVersion < db.AgentDataVersion(parser.AgentPrimeAgent) &&
				primeParentDiskFileUnchanged(archivedParent):
				// Pre-297 archived parents lack prime-attributed markers; trust
				// the on-disk attribution only when the parent file is
				// unchanged since that pre-297 archive.
				effectiveAttr = diskAttr
				hasEffectiveAttr = true
			}
			if hasEffectiveAttr {
				primeSubagentEffectiveAttr = effectiveAttr
				hasPrimeSubagentEffectiveAttr = true
				attrCopy := effectiveAttr
				candidate.Parsed.Session.PrimeChildParentAttr = &attrCopy
				forceReconcile := !hasDiskParentAttr || !parser.PrimeParentAttributionEqual(diskAttr, effectiveAttr)
				if err := w.reconcilePrimeChildWithParentAttribution(ctx, &candidate, stored, effectiveAttr, forceReconcile); err != nil {
					return ingest.HistoryResult{}, err
				}
			} else {
				candidate.Parsed.Session.PrimeChildParentAttr = nil
				if len(candidate.Parsed.Session.PrimeChildOriginalUsage) > 0 {
					if err := restorePrimeChildOriginalUsage(ctx, &candidate); err != nil {
						return ingest.HistoryResult{}, err
					}
				}
			}
			if stored != nil {
				prior = &ingest.PriorSession{
					Session: *stored,
					LoadMessages: func(ctx context.Context) ([]db.Message, error) {
						return store.GetAllMessages(ctx, candidate.Session.ID)
					},
				}
				break
			}
			if !hasEffectiveAttr && candidate.Session.SourceVersion == "prime-parent-missing" {
				candidate.Session.SourceVersion = ""
				candidate.Parsed.Session.SourceVersion = ""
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
	if agent == parser.AgentPrimeAgent && hasPrimeSubagentEffectiveAttr && result.PriorContributed {
		if err := reconcileMergedPrimeChildAttribution(ctx, &result.Candidate, primeSubagentEffectiveAttr); err != nil {
			return ingest.HistoryResult{}, err
		}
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

// primeArchivedParent returns the archived Prime Agent parent session and its
// explicit v297 prime-attributed attribution record, checking the target DB
// before the fallback history store (origDB during rebuild).
func (w *Writer) primeArchivedParent(
	ctx context.Context,
	parentID *string,
) (*db.Session, parser.PrimeParentAttribution, bool, error) {
	if parentID == nil || *parentID == "" {
		return nil, parser.PrimeParentAttribution{}, false, nil
	}
	parent, err := w.DB.GetSessionFull(ctx, *parentID)
	if err != nil {
		return nil, parser.PrimeParentAttribution{}, false, err
	}
	if parent == nil {
		if store := w.historyStore(); store != w.DB {
			parent, err = store.GetSessionFull(ctx, *parentID)
			if err != nil {
				return nil, parser.PrimeParentAttribution{}, false, err
			}
		}
	}
	if parent == nil {
		return nil, parser.PrimeParentAttribution{}, false, nil
	}
	attr, ok := parser.ParsePrimeParentAttributionSourceVersion(parent.SourceVersion)
	return parent, attr, ok && attr.TotalDelta.NonZero() && len(attr.Entries) > 0, nil
}

func primeParentDiskFileUnchanged(parent *db.Session) bool {
	if parent == nil || parent.FilePath == nil || *parent.FilePath == "" ||
		parent.FileSize == nil || parent.FileMtime == nil {
		return false
	}
	info, err := os.Stat(*parent.FilePath)
	if err != nil {
		return false
	}
	return info.Size() == *parent.FileSize && info.ModTime().UnixNano() == *parent.FileMtime
}

func restorePrimeChildOriginalUsage(
	ctx context.Context,
	candidate *ingest.Candidate,
) error {
	origByOrd := make(map[int]parser.PrimeChildOriginalMessageUsage, len(candidate.Parsed.Session.PrimeChildOriginalUsage))
	for _, orig := range candidate.Parsed.Session.PrimeChildOriginalUsage {
		origByOrd[orig.Ordinal] = orig
	}
	for i := range candidate.Messages {
		if orig, ok := origByOrd[candidate.Messages[i].Ordinal]; ok {
			candidate.Messages[i].TokenUsage = slices.Clone(orig.TokenUsage)
			candidate.Messages[i].OutputTokens = orig.OutputTokens
			candidate.Messages[i].HasOutputTokens = orig.HasOutputTokens
			candidate.Messages[i].ContextTokens = orig.ContextTokens
			candidate.Messages[i].HasContextTokens = orig.HasContextTokens
		}
	}
	for i := range candidate.Parsed.Messages {
		if orig, ok := origByOrd[candidate.Parsed.Messages[i].Ordinal]; ok {
			candidate.Parsed.Messages[i].TokenUsage = slices.Clone(orig.TokenUsage)
			candidate.Parsed.Messages[i].OutputTokens = orig.OutputTokens
			candidate.Parsed.Messages[i].HasOutputTokens = orig.HasOutputTokens
			candidate.Parsed.Messages[i].ContextTokens = orig.ContextTokens
			candidate.Parsed.Messages[i].HasContextTokens = orig.HasContextTokens
		}
	}
	candidate.Session.SourceVersion = ""
	candidate.Parsed.Session.SourceVersion = ""
	if err := ingest.ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, candidate.Messages); err != nil {
		return err
	}
	candidate.Parsed.Session.TotalOutputTokens = candidate.Session.TotalOutputTokens
	candidate.Parsed.Session.HasTotalOutputTokens = candidate.Session.HasTotalOutputTokens
	candidate.Parsed.Session.PeakContextTokens = candidate.Session.PeakContextTokens
	candidate.Parsed.Session.HasPeakContextTokens = candidate.Session.HasPeakContextTokens
	return nil
}

// reconcilePrimeChildWithParentAttribution reconciles a Prime Agent subagent
// child against effectiveAttr (the archived parent's committed attribution)
// and all archived/on-disk siblings. It preserves already-claimed attribution
// budgets on archived siblings (including pruned, truncated, or
// earlier-imported siblings) and applies archived parent attributions when the
// parent on disk was pruned, truncated, or gained unarchived disk attributions.
func (w *Writer) reconcilePrimeChildWithParentAttribution(
	ctx context.Context,
	candidate *ingest.Candidate,
	stored *db.Session,
	effectiveAttr parser.PrimeParentAttribution,
	forceReconcile bool,
) error {
	if candidate.Session.ParentSessionID == nil || *candidate.Session.ParentSessionID == "" {
		return nil
	}
	if !effectiveAttr.TotalDelta.NonZero() || len(effectiveAttr.Entries) == 0 {
		return nil
	}
	parentID := *candidate.Session.ParentSessionID

	type archivedSibling struct {
		sess        db.Session
		sourceDB    archivedb.Store
		priorOrds   map[int]bool
		priorUsage  parser.PrimeTokenUsage
		priorPerOrd map[int]parser.PrimeTokenUsage
		priorAll    bool
		hasAttr     bool
	}
	seenIDs := make(map[string]struct{})
	var archived []archivedSibling
	collect := func(src archivedb.Store) error {
		children, err := src.GetChildSessions(ctx, parentID)
		if err != nil {
			return err
		}
		for _, child := range children {
			if child.ID == candidate.Session.ID ||
				child.Agent != string(parser.AgentPrimeAgent) ||
				child.RelationshipType != string(parser.RelSubagent) {
				continue
			}
			if _, ok := seenIDs[child.ID]; ok {
				continue
			}
			seenIDs[child.ID] = struct{}{}
			priorOrds, priorUsage, priorPerOrd, priorAll, hasAttr := parser.ParsePrimeChildAttributionDetails(child.SourceVersion)
			hasCommittedAttr := hasAttr && (priorAll || len(priorOrds) > 0 || priorUsage.NonZero())
			archived = append(archived, archivedSibling{
				sess:        child,
				sourceDB:    src,
				priorOrds:   priorOrds,
				priorUsage:  priorUsage,
				priorPerOrd: priorPerOrd,
				priorAll:    priorAll,
				hasAttr:     hasCommittedAttr,
			})
		}
		return nil
	}
	if err := collect(w.DB); err != nil {
		return err
	}
	if store := w.historyStore(); store != w.DB {
		if err := collect(store); err != nil {
			return err
		}
	}

	diskByID := make(map[string]parser.PrimeChildUsageSummary, len(candidate.Parsed.Session.PrimeChildSiblings))
	for _, sib := range candidate.Parsed.Session.PrimeChildSiblings {
		if sib.ID != "" {
			diskByID[sib.ID] = sib
		}
	}
	superseded := make(map[string]bool)
	var extraSummaries []parser.PrimeChildUsageSummary
	for _, a := range archived {
		msgs, err := a.sourceDB.GetAllMessages(ctx, a.sess.ID)
		if err != nil {
			return err
		}
		diskSib, onDisk := diskByID[a.sess.ID]
		if onDisk {
			if !a.hasAttr && primeArchivedUnattributedSiblingSurvivedOnDisk(msgs, diskSib) {
				continue
			}
			superseded[a.sess.ID] = true
		} else if !a.hasAttr {
			hasNonZero := false
			for _, m := range msgs {
				if m.Role == "assistant" && parser.ParsePrimeTokenUsageJSON(m.TokenUsage).NonZero() {
					hasNonZero = true
					break
				}
			}
			if !hasNonZero {
				continue
			}
		}
		summary := parser.PrimeChildUsageSummary{
			ID:                            a.sess.ID,
			AlreadyAttributed:             a.priorAll,
			AlreadyAttributedOrdinals:     a.priorOrds,
			AlreadyAttributedUsage:        a.priorUsage,
			AlreadyAttributedOrdinalUsage: a.priorPerOrd,
		}
		if a.sess.FilePath != nil {
			summary.Path = *a.sess.FilePath
		}
		maxOrd := -1
		type archivedAsst struct {
			asstIdx int
			usage   parser.PrimeTokenUsage
			ts      time.Time
		}
		var archivedAssts []archivedAsst
		asstIdx := 0
		for _, m := range msgs {
			if m.Ordinal > maxOrd {
				maxOrd = m.Ordinal
			}
			if m.Role != "assistant" {
				continue
			}
			u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
			ts := parser.ParseTimestamp(m.Timestamp)
			isAttr := a.priorAll || a.priorOrds[m.Ordinal]
			if isAttr {
				origU := a.priorPerOrd[m.Ordinal]
				if !origU.NonZero() && len(a.priorOrds) == 1 {
					origU = a.priorUsage
				}
				archivedAssts = append(archivedAssts, archivedAsst{asstIdx: asstIdx, usage: origU, ts: ts})
			} else if u.NonZero() {
				archivedAssts = append(archivedAssts, archivedAsst{asstIdx: asstIdx, usage: u, ts: ts})
			}
			asstIdx++
			if !u.NonZero() && !isAttr {
				continue
			}
			summary.Messages = append(summary.Messages, parser.PrimeChildMessageUsage{
				Ordinal:   m.Ordinal,
				Usage:     u,
				Timestamp: ts,
			})
		}
		if onDisk {
			// Preserve any newly appended or rewritten on-disk assistant
			// replies on a truncated sibling without duplicating surviving
			// archived messages or clobbering archived attributed ordinals.
			usedArchived := make([]bool, len(archivedAssts))
			for _, dm := range diskSib.Messages {
				if !dm.Usage.NonZero() {
					continue
				}
				matchedArchived := false
				for ai, aa := range archivedAssts {
					if usedArchived[ai] || !aa.usage.NonZero() || aa.usage != dm.Usage {
						continue
					}
					if !aa.ts.IsZero() && !dm.Timestamp.IsZero() {
						if !aa.ts.Equal(dm.Timestamp) {
							continue
						}
					} else if aa.asstIdx != dm.Ordinal {
						continue
					}
					usedArchived[ai] = true
					matchedArchived = true
					break
				}
				if matchedArchived {
					continue
				}
				maxOrd++
				summary.Messages = append(summary.Messages, parser.PrimeChildMessageUsage{
					Ordinal:   maxOrd,
					Usage:     dm.Usage,
					Timestamp: dm.Timestamp,
				})
			}
		}
		extraSummaries = append(extraSummaries, summary)
	}

	// If this child already has archived assistant messages that are no longer
	// present on disk (truncated), include them in sibling matching: attributed
	// archived turns reserve their already-consumed parent budget, and
	// unattributed archived turns compete at their original timestamps so a
	// later on-disk reply cannot steal an attribution meant for the archived
	// turn (which reconcileMergedPrimeChildAttribution will suppress after
	// history merge restores it).
	if stored != nil {
		priorOrds, priorUsage, priorPerOrd, priorAll, hasAttr := parser.ParsePrimeChildAttributionDetails(stored.SourceVersion)
		priorMsgs, err := w.historyStore().GetAllMessages(ctx, stored.ID)
		if err != nil {
			return err
		}
		var missingZeroed []parser.PrimeChildMessageUsage
		missingPerOrd := make(map[int]parser.PrimeTokenUsage)
		var missingUsage parser.PrimeTokenUsage
		var missingUnattributed []parser.PrimeChildMessageUsage
		for _, pm := range priorMsgs {
			if pm.Role != "assistant" {
				continue
			}
			present := false
			for _, cm := range candidate.Messages {
				if cm.Role != "assistant" {
					continue
				}
				if pm.SourceUUID != "" && cm.SourceUUID != "" {
					if pm.SourceUUID == cm.SourceUUID &&
						(pm.Timestamp == "" || cm.Timestamp == "" || pm.Timestamp == cm.Timestamp) {
						present = true
						break
					}
				} else if pm.Timestamp != "" && pm.Timestamp == cm.Timestamp {
					present = true
					break
				}
			}
			if present {
				continue
			}
			isPriorAttr := hasAttr && (priorAll || priorOrds[pm.Ordinal])
			if isPriorAttr {
				missingZeroed = append(missingZeroed, parser.PrimeChildMessageUsage{
					Ordinal:   pm.Ordinal,
					Timestamp: parser.ParseTimestamp(pm.Timestamp),
				})
				if u, ok := priorPerOrd[pm.Ordinal]; ok && u.NonZero() {
					missingPerOrd[pm.Ordinal] = u
					missingUsage = missingUsage.Add(u)
				}
				continue
			}
			if u := parser.ParsePrimeTokenUsageJSON(pm.TokenUsage); u.NonZero() {
				missingUnattributed = append(missingUnattributed, parser.PrimeChildMessageUsage{
					Ordinal:   pm.Ordinal,
					Usage:     u,
					Timestamp: parser.ParseTimestamp(pm.Timestamp),
				})
			}
		}
		if len(missingZeroed) > 0 {
			resSummary := parser.PrimeChildUsageSummary{
				ID:                            stored.ID + "#archived-truncated",
				AlreadyAttributed:             true,
				AlreadyAttributedOrdinalUsage: missingPerOrd,
				Messages:                      missingZeroed,
			}
			switch {
			case len(missingPerOrd) == len(missingZeroed) && missingUsage.NonZero():
				resSummary.AlreadyAttributedUsage = missingUsage
			case len(missingZeroed) == len(priorOrds) || priorAll:
				resSummary.AlreadyAttributedUsage = priorUsage
			}
			extraSummaries = append(extraSummaries, resSummary)
		}
		if len(missingUnattributed) > 0 {
			extraSummaries = append(extraSummaries, parser.PrimeChildUsageSummary{
				ID:       stored.ID + "#archived-truncated-unattributed",
				Messages: missingUnattributed,
			})
		}
	}

	mergedSiblings := make([]parser.PrimeChildUsageSummary, 0, len(candidate.Parsed.Session.PrimeChildSiblings)+len(extraSummaries))
	for _, sib := range candidate.Parsed.Session.PrimeChildSiblings {
		if superseded[sib.ID] {
			continue
		}
		mergedSiblings = append(mergedSiblings, sib)
	}
	mergedSiblings = append(mergedSiblings, extraSummaries...)
	candidate.Parsed.Session.PrimeChildSiblings = mergedSiblings

	if !forceReconcile && len(extraSummaries) == 0 {
		// Parser already matched against the exact same attribution and siblings.
		return nil
	}

	origByOrd := make(map[int]parser.PrimeChildOriginalMessageUsage, len(candidate.Parsed.Session.PrimeChildOriginalUsage))
	for _, orig := range candidate.Parsed.Session.PrimeChildOriginalUsage {
		origByOrd[orig.Ordinal] = orig
	}

	self := parser.PrimeChildUsageSummary{
		ID: candidate.Session.ID,
	}
	if candidate.Session.FilePath != nil {
		self.Path = *candidate.Session.FilePath
	}
	for _, m := range candidate.Messages {
		if m.Role != "assistant" {
			continue
		}
		raw := m.TokenUsage
		if orig, ok := origByOrd[m.Ordinal]; ok {
			raw = orig.TokenUsage
		}
		u := parser.ParsePrimeTokenUsageJSON(raw)
		if !u.NonZero() {
			continue
		}
		self.Messages = append(self.Messages, parser.PrimeChildMessageUsage{
			Ordinal:   m.Ordinal,
			Usage:     u,
			Timestamp: parser.ParseTimestamp(m.Timestamp),
		})
	}
	summaries := make([]parser.PrimeChildUsageSummary, 0, 1+len(mergedSiblings))
	summaries = append(summaries, self)
	summaries = append(summaries, mergedSiblings...)

	matched := parser.MatchPrimeChildAttributions(effectiveAttr, summaries)
	matchedOrds := matched[self.ID]
	if matchedOrds == nil && self.Path != "" {
		matchedOrds = matched[self.Path]
	}

	var suppressedOrds []int
	var suppressedUsage parser.PrimeTokenUsage
	suppressedPerOrd := make(map[int]parser.PrimeTokenUsage)
	for i := range candidate.Messages {
		ord := candidate.Messages[i].Ordinal
		if orig, ok := origByOrd[ord]; ok {
			candidate.Messages[i].TokenUsage = slices.Clone(orig.TokenUsage)
			candidate.Messages[i].OutputTokens = orig.OutputTokens
			candidate.Messages[i].HasOutputTokens = orig.HasOutputTokens
			candidate.Messages[i].ContextTokens = orig.ContextTokens
			candidate.Messages[i].HasContextTokens = orig.HasContextTokens
		}
		if matchedOrds[ord] {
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
	}
	for i := range candidate.Parsed.Messages {
		ord := candidate.Parsed.Messages[i].Ordinal
		if orig, ok := origByOrd[ord]; ok {
			candidate.Parsed.Messages[i].TokenUsage = slices.Clone(orig.TokenUsage)
			candidate.Parsed.Messages[i].OutputTokens = orig.OutputTokens
			candidate.Parsed.Messages[i].HasOutputTokens = orig.HasOutputTokens
			candidate.Parsed.Messages[i].ContextTokens = orig.ContextTokens
			candidate.Parsed.Messages[i].HasContextTokens = orig.HasContextTokens
		}
		if matchedOrds[ord] {
			candidate.Parsed.Messages[i].TokenUsage = nil
			candidate.Parsed.Messages[i].OutputTokens = 0
			candidate.Parsed.Messages[i].HasOutputTokens = false
			candidate.Parsed.Messages[i].ContextTokens = 0
			candidate.Parsed.Messages[i].HasContextTokens = false
		}
	}
	candidate.Session.SourceVersion = parser.FormatPrimeChildAttributionSourceVersionWithDetails(suppressedOrds, suppressedUsage, suppressedPerOrd)
	candidate.Parsed.Session.SourceVersion = candidate.Session.SourceVersion
	if err := ingest.ApplySessionTokenTotalsFromMessagesContext(ctx, &candidate.Session, candidate.Messages); err != nil {
		return err
	}
	candidate.Parsed.Session.TotalOutputTokens = candidate.Session.TotalOutputTokens
	candidate.Parsed.Session.HasTotalOutputTokens = candidate.Session.HasTotalOutputTokens
	candidate.Parsed.Session.PeakContextTokens = candidate.Session.PeakContextTokens
	candidate.Parsed.Session.HasPeakContextTokens = candidate.Session.HasPeakContextTokens
	return nil
}

// reconcileMergedPrimeChildAttribution runs after ReconcileProviderHistory
// restores archived turns onto a truncated Prime subagent child. If an
// archived unattributed turn now matches effectiveAttr (for example when a
// child was archived before parent attribution appeared and truncated at the
// same time the attribution was written), it suppresses that restored turn
// and records its attribution metadata so total usage is not double-counted.
func reconcileMergedPrimeChildAttribution(
	ctx context.Context,
	merged *ingest.Candidate,
	effectiveAttr parser.PrimeParentAttribution,
) error {
	if !effectiveAttr.TotalDelta.NonZero() || len(effectiveAttr.Entries) == 0 {
		return nil
	}
	priorOrds, priorUsage, priorPerOrd, priorAll, hasPriorAttr := parser.ParsePrimeChildAttributionDetails(merged.Session.SourceVersion)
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
	hasLive := false
	for _, m := range merged.Messages {
		if m.Role != "assistant" {
			continue
		}
		u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
		isAttr := hasPriorAttr && (priorAll || priorOrds[m.Ordinal])
		if !u.NonZero() && !isAttr {
			continue
		}
		if u.NonZero() {
			hasLive = true
		}
		self.Messages = append(self.Messages, parser.PrimeChildMessageUsage{
			Ordinal:   m.Ordinal,
			Usage:     u,
			Timestamp: parser.ParseTimestamp(m.Timestamp),
		})
	}
	if !hasLive {
		return nil
	}
	selfTruncPrefix := merged.Session.ID + "#archived-truncated"
	summaries := make([]parser.PrimeChildUsageSummary, 0, 1+len(merged.Parsed.Session.PrimeChildSiblings))
	summaries = append(summaries, self)
	for _, sib := range merged.Parsed.Session.PrimeChildSiblings {
		if strings.HasPrefix(sib.ID, selfTruncPrefix) {
			continue
		}
		summaries = append(summaries, sib)
	}
	matched := parser.MatchPrimeChildAttributions(effectiveAttr, summaries)
	matchedOrds := matched[self.ID]
	if matchedOrds == nil && self.Path != "" {
		matchedOrds = matched[self.Path]
	}
	if len(matchedOrds) == 0 {
		return nil
	}
	newlyMatched := make(map[int]bool)
	for ord := range matchedOrds {
		if !hasPriorAttr || (!priorAll && !priorOrds[ord]) {
			newlyMatched[ord] = true
		}
	}
	if len(newlyMatched) == 0 {
		return nil
	}

	var allOrds []int
	for ord := range priorOrds {
		allOrds = append(allOrds, ord)
	}
	allPerOrd := make(map[int]parser.PrimeTokenUsage, len(priorPerOrd)+len(newlyMatched))
	for ord, u := range priorPerOrd {
		allPerOrd[ord] = u
	}
	totalSuppressed := priorUsage
	for i := range merged.Messages {
		ord := merged.Messages[i].Ordinal
		if !newlyMatched[ord] {
			continue
		}
		u := parser.ParsePrimeTokenUsageJSON(merged.Messages[i].TokenUsage)
		if u.NonZero() {
			totalSuppressed = totalSuppressed.Add(u)
			allPerOrd[ord] = u
		}
		allOrds = append(allOrds, ord)
		merged.Messages[i].TokenUsage = nil
		merged.Messages[i].OutputTokens = 0
		merged.Messages[i].HasOutputTokens = false
		merged.Messages[i].ContextTokens = 0
		merged.Messages[i].HasContextTokens = false
	}
	for i := range merged.Parsed.Messages {
		ord := merged.Parsed.Messages[i].Ordinal
		if !newlyMatched[ord] {
			continue
		}
		merged.Parsed.Messages[i].TokenUsage = nil
		merged.Parsed.Messages[i].OutputTokens = 0
		merged.Parsed.Messages[i].HasOutputTokens = false
		merged.Parsed.Messages[i].ContextTokens = 0
		merged.Parsed.Messages[i].HasContextTokens = false
	}
	merged.Session.SourceVersion = parser.FormatPrimeChildAttributionSourceVersionWithDetails(allOrds, totalSuppressed, allPerOrd)
	merged.Parsed.Session.SourceVersion = merged.Session.SourceVersion
	if err := ingest.ApplySessionTokenTotalsFromMessagesContext(ctx, &merged.Session, merged.Messages); err != nil {
		return err
	}
	merged.Parsed.Session.TotalOutputTokens = merged.Session.TotalOutputTokens
	merged.Parsed.Session.HasTotalOutputTokens = merged.Session.HasTotalOutputTokens
	merged.Parsed.Session.PeakContextTokens = merged.Session.PeakContextTokens
	merged.Parsed.Session.HasPeakContextTokens = merged.Session.HasPeakContextTokens
	return nil
}

// primeArchivedUnattributedSiblingSurvivedOnDisk reports whether every
// archived non-zero assistant turn of an unattributed sibling still exists on
// disk with matching usage and timestamp (or assistant position when timestamps
// are absent). If an archived unattributed sibling was truncated on disk before
// attribution ran, its archived turns must still participate in deterministic
// sibling matching so a later sibling syncing first cannot steal its
// attribution.
func primeArchivedUnattributedSiblingSurvivedOnDisk(
	archivedMsgs []db.Message,
	diskSib parser.PrimeChildUsageSummary,
) bool {
	usedDisk := make([]bool, len(diskSib.Messages))
	asstIdx := 0
	for _, m := range archivedMsgs {
		if m.Role != "assistant" {
			continue
		}
		curIdx := asstIdx
		asstIdx++
		want := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
		if !want.NonZero() {
			continue
		}
		ts := parser.ParseTimestamp(m.Timestamp)
		matched := false
		for di, dm := range diskSib.Messages {
			if usedDisk[di] || dm.Usage != want {
				continue
			}
			if !ts.IsZero() && !dm.Timestamp.IsZero() {
				if !ts.Equal(dm.Timestamp) {
					continue
				}
			} else if dm.Ordinal != curIdx {
				continue
			}
			usedDisk[di] = true
			matched = true
			break
		}
		if !matched {
			return false
		}
	}
	return true
}

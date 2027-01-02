package sessionwrite

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"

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
			isSubagent := candidate.Session.RelationshipType == string(parser.RelSubagent)
			hasDiskParentAttr := candidate.Parsed.Session.PrimeChildParentAttr != nil &&
				candidate.Parsed.Session.PrimeChildParentAttr.TotalDelta.NonZero()
			if isSubagent && hasDiskParentAttr {
				if err := w.reconcilePrimeChildAgainstArchivedSiblings(ctx, &candidate); err != nil {
					return ingest.HistoryResult{}, err
				}
			}
			if stored != nil && candidate.Session.MessageCount < stored.MessageCount {
				prior = &ingest.PriorSession{
					Session: *stored,
					LoadMessages: func(ctx context.Context) ([]db.Message, error) {
						return store.GetAllMessages(ctx, candidate.Session.ID)
					},
				}
				break
			}
			if !isSubagent || hasDiskParentAttr {
				break
			}
			parentBudget, hasParentBudget, err := w.primeArchivedParentBudget(ctx, candidate.Session.ParentSessionID)
			if err != nil {
				return ingest.HistoryResult{}, err
			}
			missingParent := candidate.Session.SourceVersion == "prime-parent-missing"
			if !missingParent && !hasParentBudget {
				break
			}
			if stored != nil {
				if _, _, _, storedHasAttr := parser.ParsePrimeChildAttributionSourceVersion(stored.SourceVersion); storedHasAttr {
					candidate.Session.SourceVersion = "prime-parent-missing"
					candidate.Parsed.Session.SourceVersion = "prime-parent-missing"
					prior = &ingest.PriorSession{
						Session: *stored,
						LoadMessages: func(ctx context.Context) ([]db.Message, error) {
							return store.GetAllMessages(ctx, candidate.Session.ID)
						},
					}
					break
				}
			}
			if !hasParentBudget || !parentBudget.NonZero() {
				if missingParent {
					candidate.Session.SourceVersion = ""
					candidate.Parsed.Session.SourceVersion = ""
				}
				break
			}
			attrVersion, attrErr := w.primeMissingParentAttribution(ctx, candidate, parentBudget)
			if attrErr != nil {
				return ingest.HistoryResult{}, attrErr
			}
			if attrVersion != "" {
				candidate.Session.SourceVersion = "prime-parent-missing"
				candidate.Parsed.Session.SourceVersion = "prime-parent-missing"
				prior = &ingest.PriorSession{
					Session: db.Session{SourceVersion: attrVersion},
				}
			} else if missingParent {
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

// primeArchivedParentBudget returns the explicit v295 prime-attributed:<delta>
// budget recorded on an archived Prime Agent parent, checking the target DB
// before the fallback history store (origDB during rebuild).
func (w *Writer) primeArchivedParentBudget(
	ctx context.Context,
	parentID *string,
) (parser.PrimeTokenUsage, bool, error) {
	if parentID == nil || *parentID == "" {
		return parser.PrimeTokenUsage{}, false, nil
	}
	parent, err := w.DB.GetSessionFull(ctx, *parentID)
	if err != nil {
		return parser.PrimeTokenUsage{}, false, err
	}
	if parent == nil {
		if store := w.historyStore(); store != w.DB {
			parent, err = store.GetSessionFull(ctx, *parentID)
			if err != nil {
				return parser.PrimeTokenUsage{}, false, err
			}
		}
	}
	if parent == nil {
		return parser.PrimeTokenUsage{}, false, nil
	}
	budget, ok := parser.ParsePrimeParentAttributionSourceVersion(parent.SourceVersion)
	return budget, ok && budget.NonZero(), nil
}

// reconcilePrimeChildAgainstArchivedSiblings accounts for archived Prime Agent
// subagent siblings that were pruned or truncated on disk after already
// consuming part of the parent's child_usage_attributed budget. When such a
// sibling is missing or incomplete in disk discovery, the parser sees only the
// surviving siblings and may over-suppress them; re-running attribution with
// the archived sibling's reserved budget restores legitimate tokens and keeps
// sibling summaries accurate for truncated-child reconciliation.
func (w *Writer) reconcilePrimeChildAgainstArchivedSiblings(
	ctx context.Context,
	candidate *ingest.Candidate,
) error {
	if candidate.Session.ParentSessionID == nil || *candidate.Session.ParentSessionID == "" {
		return nil
	}
	attrPtr := candidate.Parsed.Session.PrimeChildParentAttr
	if attrPtr == nil || !attrPtr.TotalDelta.NonZero() || len(attrPtr.Entries) == 0 {
		return nil
	}
	parentID := *candidate.Session.ParentSessionID

	type archivedSibling struct {
		sess       db.Session
		sourceDB   archivedb.Store
		priorOrds  map[int]bool
		priorUsage parser.PrimeTokenUsage
		priorAll   bool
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
			priorOrds, priorUsage, priorAll, hasAttr := parser.ParsePrimeChildAttributionSourceVersion(child.SourceVersion)
			if !hasAttr || (!priorAll && len(priorOrds) == 0 && !priorUsage.NonZero()) {
				continue
			}
			archived = append(archived, archivedSibling{
				sess:       child,
				sourceDB:   src,
				priorOrds:  priorOrds,
				priorUsage: priorUsage,
				priorAll:   priorAll,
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
	if len(archived) == 0 {
		return nil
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
		diskSib, onDisk := diskByID[a.sess.ID]
		if onDisk {
			var diskUsage parser.PrimeTokenUsage
			for _, m := range diskSib.Messages {
				diskUsage = diskUsage.Add(m.Usage)
			}
			// If the sibling on disk still carries its full attributed usage
			// (or has messages when only a legacy all-messages marker exists),
			// the parser already accounted for it from disk.
			if a.priorUsage.NonZero() && diskUsage.Covers(a.priorUsage) {
				continue
			}
			if !a.priorUsage.NonZero() && len(diskSib.Messages) > 0 {
				continue
			}
			superseded[a.sess.ID] = true
		}
		msgs, err := a.sourceDB.GetAllMessages(ctx, a.sess.ID)
		if err != nil {
			return err
		}
		summary := parser.PrimeChildUsageSummary{
			ID:                        a.sess.ID,
			AlreadyAttributed:         a.priorAll,
			AlreadyAttributedOrdinals: a.priorOrds,
			AlreadyAttributedUsage:    a.priorUsage,
		}
		if a.sess.FilePath != nil {
			summary.Path = *a.sess.FilePath
		}
		for _, m := range msgs {
			if m.Role != "assistant" {
				continue
			}
			u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
			if !u.NonZero() && !a.priorAll && !a.priorOrds[m.Ordinal] {
				continue
			}
			summary.Messages = append(summary.Messages, parser.PrimeChildMessageUsage{
				Ordinal:   m.Ordinal,
				Usage:     u,
				Timestamp: parser.ParseTimestamp(m.Timestamp),
			})
		}
		extraSummaries = append(extraSummaries, summary)
	}
	if len(extraSummaries) == 0 {
		return nil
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

	origByOrd := make(map[int]parser.PrimeChildOriginalMessageUsage, len(candidate.Parsed.Session.PrimeChildOriginalUsage))
	for _, orig := range candidate.Parsed.Session.PrimeChildOriginalUsage {
		origByOrd[orig.Ordinal] = orig
	}
	if len(origByOrd) == 0 {
		// Nothing was suppressed on this candidate by the parser; updating
		// PrimeChildSiblings above is sufficient for any truncated-child merge.
		return nil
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

	matched := parser.MatchPrimeChildAttributions(*attrPtr, summaries)
	matchedOrds := matched[self.ID]
	if matchedOrds == nil && self.Path != "" {
		matchedOrds = matched[self.Path]
	}

	var suppressedOrds []int
	var suppressedUsage parser.PrimeTokenUsage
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
	candidate.Session.SourceVersion = parser.FormatPrimeChildAttributionSourceVersion(suppressedOrds, suppressedUsage)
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

// primeMissingParentAttribution returns a child attribution marker for a
// Prime Agent subagent whose parent transcript is missing or partially
// truncated on disk while the archived parent retains an explicit v295
// prime-attributed:<delta> budget. Only the remaining budget after subtracting
// usage already attributed to sibling children is allocated, and pruned
// pre-295 parents carry no attribution marker and never suppress child usage.
func (w *Writer) primeMissingParentAttribution(
	ctx context.Context,
	candidate ingest.Candidate,
	budget parser.PrimeTokenUsage,
) (string, error) {
	if candidate.Session.ParentSessionID == nil || *candidate.Session.ParentSessionID == "" || !budget.NonZero() {
		return "", nil
	}
	parentID := *candidate.Session.ParentSessionID
	seenSiblings := make(map[string]struct{})
	addSiblingConsumption := func(siblings []db.Session) {
		for _, sibling := range siblings {
			if sibling.ID == candidate.Session.ID ||
				sibling.Agent != string(parser.AgentPrimeAgent) ||
				sibling.RelationshipType != string(parser.RelSubagent) {
				continue
			}
			if _, ok := seenSiblings[sibling.ID]; ok {
				continue
			}
			seenSiblings[sibling.ID] = struct{}{}
			_, consumed, _, hasAttr := parser.ParsePrimeChildAttributionSourceVersion(sibling.SourceVersion)
			if hasAttr && consumed.NonZero() {
				budget = budget.SubClamped(consumed)
			}
		}
	}
	if siblings, err := w.DB.GetChildSessions(ctx, parentID); err == nil {
		addSiblingConsumption(siblings)
	}
	if store := w.historyStore(); store != w.DB {
		if siblings, err := store.GetChildSessions(ctx, parentID); err == nil {
			addSiblingConsumption(siblings)
		}
	}
	if !budget.NonZero() {
		return "", nil
	}
	var matchedOrds []int
	var matchedUsage parser.PrimeTokenUsage
	for _, m := range candidate.Messages {
		u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
		if !u.NonZero() || !budget.Covers(u) {
			continue
		}
		matchedOrds = append(matchedOrds, m.Ordinal)
		matchedUsage = matchedUsage.Add(u)
		budget = budget.SubClamped(u)
		if !budget.NonZero() {
			break
		}
	}
	if len(matchedOrds) == 0 {
		return "", nil
	}
	return parser.FormatPrimeChildAttributionSourceVersion(matchedOrds, matchedUsage), nil
}

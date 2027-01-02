package sessionwrite

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/copilot"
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

type pendingToolCallSubagentLink struct {
	sessionID         string
	toolUseID         string
	subagentSessionID string
}

type pendingCopilotShutdownCover struct {
	parentID         string
	maxShutdownAt    string
	hasModelShutdown bool
}

type pendingCopilotChildReportedCost struct {
	sessionID  string
	model      string
	occurredAt string
	costMicros int64
}

type pendingCopilotLaunchRepair struct {
	rootID            string
	subagentSessionID string
	launchCallID      string
}

func (w *Writer) recordToolCallSubagentLink(ctx context.Context, sessionID, toolUseID, subagentSessionID string) error {
	if sessionID == "" || toolUseID == "" || subagentSessionID == "" {
		return nil
	}
	linked, err := w.DB.LinkToolCallSubagent(ctx, sessionID, toolUseID, subagentSessionID)
	if err != nil {
		return err
	}
	if !linked {
		// During ResyncAll, the archived parent session may not be copied into
		// w.DB until CopyOrphanedSessions runs; replay in LinkSubagentSessions
		// and after orphan copy.
		w.toolCallSubagentLinkMu.Lock()
		w.pendingToolCallSubagentLinks = append(w.pendingToolCallSubagentLinks, pendingToolCallSubagentLink{
			sessionID:         sessionID,
			toolUseID:         toolUseID,
			subagentSessionID: subagentSessionID,
		})
		w.toolCallSubagentLinkMu.Unlock()
	}
	return nil
}

func (w *Writer) flushPendingToolCallSubagentLinks(ctx context.Context) error {
	w.toolCallSubagentLinkMu.Lock()
	links := w.pendingToolCallSubagentLinks
	w.pendingToolCallSubagentLinks = nil
	w.toolCallSubagentLinkMu.Unlock()
	var remaining []pendingToolCallSubagentLink
	for i, link := range links {
		linked, err := w.DB.LinkToolCallSubagent(ctx, link.sessionID, link.toolUseID, link.subagentSessionID)
		if err != nil {
			w.toolCallSubagentLinkMu.Lock()
			w.pendingToolCallSubagentLinks = append(w.pendingToolCallSubagentLinks, remaining...)
			w.pendingToolCallSubagentLinks = append(w.pendingToolCallSubagentLinks, links[i:]...)
			w.toolCallSubagentLinkMu.Unlock()
			return err
		}
		if !linked && w.ArchiveStore != nil {
			// During ResyncAll, orphaned parents are copied into the replacement
			// DB after the scan phase; retain unlinked entries for the post-orphan pass.
			remaining = append(remaining, link)
		}
	}
	if len(remaining) > 0 {
		w.toolCallSubagentLinkMu.Lock()
		w.pendingToolCallSubagentLinks = append(w.pendingToolCallSubagentLinks, remaining...)
		w.toolCallSubagentLinkMu.Unlock()
	}
	return nil
}

func (w *Writer) repairCopilotLaunchLink(ctx context.Context, repair pendingCopilotLaunchRepair) error {
	resolved, err := w.DB.RepairCopilotLaunchLink(ctx, repair.rootID, repair.subagentSessionID, repair.launchCallID)
	if err != nil {
		return err
	}
	if !resolved || w.ArchiveStore != nil {
		// Either the sibling/archived session has not been written/copied into
		// w.DB yet; retain for end-of-batch and post-orphan replay.
		w.toolCallSubagentLinkMu.Lock()
		w.pendingCopilotLaunchRepairs = append(w.pendingCopilotLaunchRepairs, repair)
		w.toolCallSubagentLinkMu.Unlock()
	}
	return nil
}

func (w *Writer) coverArchivedCopilotChildrenAtShutdown(ctx context.Context, cover pendingCopilotShutdownCover) error {
	if err := applyCopilotShutdownCoverToChildren(ctx, w.DB, cover.parentID, cover.hasModelShutdown, cover.maxShutdownAt); err != nil {
		return err
	}
	if w.ArchiveStore != nil {
		// Orphaned archived children have not yet been copied into w.DB during
		// ResyncAll; replay after CopyOrphanedSessions completes.
		w.toolCallSubagentLinkMu.Lock()
		w.pendingCopilotShutdownCovers = append(w.pendingCopilotShutdownCovers, cover)
		w.toolCallSubagentLinkMu.Unlock()
	}
	return nil
}

func isNativeCopilotSubagent(rootID string, child db.Session) bool {
	return child.Agent == string(parser.AgentCopilot) &&
		strings.HasPrefix(child.ID, rootID+":subagent:")
}

func applyCopilotShutdownCoverToChildren(ctx context.Context, targetDB *archivedb.DB, parentID string, hasModelShutdown bool, maxShutdownAt string) error {
	seen := map[string]bool{parentID: true}
	queue := []string{parentID}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		children, err := targetDB.GetChildSessions(ctx, pid)
		if err != nil {
			return err
		}
		for _, child := range children {
			if seen[child.ID] || !isNativeCopilotSubagent(parentID, child) {
				continue
			}
			seen[child.ID] = true
			if _, err := targetDB.ReconcileCopilotChildShutdownCoverage(ctx, child.ID, hasModelShutdown, maxShutdownAt); err != nil {
				return err
			}
			queue = append(queue, child.ID)
		}
	}
	return nil
}

func (w *Writer) archivedCopilotMaxModelShutdownAt(ctx context.Context, rootID string) (string, bool, error) {
	if rootID == "" {
		return "", false, nil
	}
	var events []db.UsageEvent
	if w.ArchiveStore != nil {
		// During rebuilds, prefer the target DB once the root has already been
		// written so superseded shutdowns cleared on root are respected; fall
		// back to ArchiveStore when root was preserved (not yet copied).
		targetRoot, err := w.DB.GetSessionFull(ctx, rootID)
		if err != nil {
			return "", false, err
		}
		if targetRoot != nil {
			events, err = w.DB.GetUsageEvents(ctx, rootID)
			if err != nil {
				return "", false, err
			}
		} else {
			events, err = w.archivedUsageEvents(ctx, rootID)
			if err != nil {
				return "", false, err
			}
		}
	} else {
		var err error
		events, err = w.archivedUsageEvents(ctx, rootID)
		if err != nil {
			return "", false, err
		}
	}
	var maxAt string
	hasModelShutdown := false
	for _, ev := range events {
		if ev.Source != "shutdown" || !copilotEventHasTokens(ev) {
			continue
		}
		hasModelShutdown = true
		if ev.OccurredAt != "" && (maxAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &maxAt)) {
			maxAt = ev.OccurredAt
		}
	}
	return maxAt, hasModelShutdown, nil
}

func (w *Writer) applyArchivedCopilotParentShutdownCover(ctx context.Context, prepared *ingest.PreparedSession) error {
	rootID, _, ok := strings.Cut(prepared.Session.ID, ":subagent:")
	if !ok || rootID == "" {
		return nil
	}
	for _, ev := range prepared.UsageEvents {
		if ev.Source == "usage-record" || ev.Source == "session-store" {
			return nil
		}
	}
	maxAt, hasModelShutdown, err := w.archivedCopilotMaxModelShutdownAt(ctx, rootID)
	if err != nil || !hasModelShutdown {
		return err
	}
	coveredAny := false
	uncoveredOut := 0
	for i := range prepared.Messages {
		m := &prepared.Messages[i]
		if m.Role != "assistant" || m.OutputTokens <= 0 {
			continue
		}
		if maxAt == "" || m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &maxAt) {
			coveredAny = true
			if len(m.TokenUsage) > 0 {
				m.TokenUsage = nil
			}
			continue
		}
		uncoveredOut += m.OutputTokens
	}
	if !coveredAny {
		return nil
	}
	eventOut := 0
	for _, ev := range prepared.UsageEvents {
		eventOut += ev.OutputTokens
	}
	totalOut := eventOut + uncoveredOut
	prepared.Session.TotalOutputTokens = totalOut
	prepared.Session.HasTotalOutputTokens = totalOut > 0
	return nil
}

func (w *Writer) assignCopilotChildReportedCost(ctx context.Context, cc pendingCopilotChildReportedCost) error {
	assigned, err := w.DB.AssignCopilotChildReportedCost(ctx, cc.sessionID, cc.model, cc.occurredAt, cc.costMicros)
	if err != nil {
		return err
	}
	if !assigned || w.ArchiveStore != nil {
		// Either the child session is written later in the same batch or
		// orphaned archived children have not yet been copied into w.DB during
		// ResyncAll; replay at end-of-batch and after CopyOrphanedSessions.
		w.toolCallSubagentLinkMu.Lock()
		w.pendingCopilotChildReportedCosts = append(w.pendingCopilotChildReportedCosts, cc)
		w.toolCallSubagentLinkMu.Unlock()
	}
	return nil
}

func (w *Writer) flushPendingCopilotBatchPostWork(ctx context.Context, dropUnresolved bool) error {
	w.toolCallSubagentLinkMu.Lock()
	repairs := w.pendingCopilotLaunchRepairs
	w.pendingCopilotLaunchRepairs = nil
	costs := w.pendingCopilotChildReportedCosts
	w.pendingCopilotChildReportedCosts = nil
	w.toolCallSubagentLinkMu.Unlock()

	var remRepairs []pendingCopilotLaunchRepair
	for i, r := range repairs {
		resolved, err := w.DB.RepairCopilotLaunchLink(ctx, r.rootID, r.subagentSessionID, r.launchCallID)
		if err != nil {
			w.toolCallSubagentLinkMu.Lock()
			w.pendingCopilotLaunchRepairs = append(w.pendingCopilotLaunchRepairs, remRepairs...)
			w.pendingCopilotLaunchRepairs = append(w.pendingCopilotLaunchRepairs, repairs[i:]...)
			w.pendingCopilotChildReportedCosts = append(w.pendingCopilotChildReportedCosts, costs...)
			w.toolCallSubagentLinkMu.Unlock()
			return err
		}
		if w.ArchiveStore != nil || (!dropUnresolved && !resolved) {
			remRepairs = append(remRepairs, r)
		}
	}
	var remCosts []pendingCopilotChildReportedCost
	for i, cc := range costs {
		assigned, err := w.DB.AssignCopilotChildReportedCost(ctx, cc.sessionID, cc.model, cc.occurredAt, cc.costMicros)
		if err != nil {
			w.toolCallSubagentLinkMu.Lock()
			w.pendingCopilotLaunchRepairs = append(w.pendingCopilotLaunchRepairs, remRepairs...)
			w.pendingCopilotChildReportedCosts = append(w.pendingCopilotChildReportedCosts, remCosts...)
			w.pendingCopilotChildReportedCosts = append(w.pendingCopilotChildReportedCosts, costs[i:]...)
			w.toolCallSubagentLinkMu.Unlock()
			return err
		}
		if w.ArchiveStore != nil || (!dropUnresolved && !assigned) {
			remCosts = append(remCosts, cc)
		}
	}
	if len(remRepairs) > 0 || len(remCosts) > 0 {
		w.toolCallSubagentLinkMu.Lock()
		w.pendingCopilotLaunchRepairs = append(w.pendingCopilotLaunchRepairs, remRepairs...)
		w.pendingCopilotChildReportedCosts = append(w.pendingCopilotChildReportedCosts, remCosts...)
		w.toolCallSubagentLinkMu.Unlock()
	}
	return nil
}

func (w *Writer) recordCopilotRebuildPromotion(sessionID string) {
	if sessionID == "" {
		return
	}
	w.toolCallSubagentLinkMu.Lock()
	w.pendingCopilotPromotions = append(w.pendingCopilotPromotions, sessionID)
	w.toolCallSubagentLinkMu.Unlock()
}

func (w *Writer) anyCopilotChildNeedsCoverageSync(ctx context.Context, parentID string, hasModelShutdown bool, maxShutdownAt string) (bool, error) {
	subagents, err := w.collectArchivedCopilotSubagents(ctx, parentID)
	if err != nil {
		return false, err
	}
	checker, ok := w.historyStore().(interface {
		NeedsCopilotChildShutdownCoverageSync(context.Context, string, bool, string) (bool, error)
	})
	if !ok {
		return false, nil
	}
	for _, child := range subagents {
		needs, err := checker.NeedsCopilotChildShutdownCoverageSync(ctx, child.ID, hasModelShutdown, maxShutdownAt)
		if err != nil {
			return false, err
		}
		if needs {
			return true, nil
		}
	}
	return false, nil
}

// ResetPendingCopilotPostOrphanWork discards any unconsumed deferred Copilot
// post-orphan queues so failed, aborted, or canceled rebuilds never leak stale
// links, coverage updates, child charges, or promotions into later runs.
func (w *Writer) ResetPendingCopilotPostOrphanWork() {
	w.toolCallSubagentLinkMu.Lock()
	w.pendingToolCallSubagentLinks = nil
	w.pendingCopilotShutdownCovers = nil
	w.pendingCopilotChildReportedCosts = nil
	w.pendingCopilotLaunchRepairs = nil
	w.pendingCopilotPromotions = nil
	w.toolCallSubagentLinkMu.Unlock()
}

// AbsorbPendingCopilotPostOrphanWork transfers deferred Copilot post-orphan
// queues from a completed rebuild contributor writer onto w before the
// contributor engine closes.
func (w *Writer) AbsorbPendingCopilotPostOrphanWork(other *Writer) {
	if other == nil || other == w {
		return
	}
	other.toolCallSubagentLinkMu.Lock()
	links := other.pendingToolCallSubagentLinks
	other.pendingToolCallSubagentLinks = nil
	covers := other.pendingCopilotShutdownCovers
	other.pendingCopilotShutdownCovers = nil
	childCosts := other.pendingCopilotChildReportedCosts
	other.pendingCopilotChildReportedCosts = nil
	launchRepairs := other.pendingCopilotLaunchRepairs
	other.pendingCopilotLaunchRepairs = nil
	promotions := other.pendingCopilotPromotions
	other.pendingCopilotPromotions = nil
	other.toolCallSubagentLinkMu.Unlock()

	if len(links) == 0 && len(covers) == 0 && len(childCosts) == 0 && len(launchRepairs) == 0 && len(promotions) == 0 {
		return
	}
	w.toolCallSubagentLinkMu.Lock()
	w.pendingToolCallSubagentLinks = append(w.pendingToolCallSubagentLinks, links...)
	w.pendingCopilotShutdownCovers = append(w.pendingCopilotShutdownCovers, covers...)
	w.pendingCopilotChildReportedCosts = append(w.pendingCopilotChildReportedCosts, childCosts...)
	w.pendingCopilotLaunchRepairs = append(w.pendingCopilotLaunchRepairs, launchRepairs...)
	w.pendingCopilotPromotions = append(w.pendingCopilotPromotions, promotions...)
	w.toolCallSubagentLinkMu.Unlock()
}

// FlushPendingCopilotPostOrphanWork replays deferred Copilot subagent launch
// links, late inclusive shutdown coverage updates, child reported costs, and
// preserved-session data-version promotions onto targetDB once ResyncAll has
// copied orphaned archived sessions into it.
func (w *Writer) FlushPendingCopilotPostOrphanWork(ctx context.Context, targetDB *archivedb.DB) (int, error) {
	w.toolCallSubagentLinkMu.Lock()
	links := w.pendingToolCallSubagentLinks
	w.pendingToolCallSubagentLinks = nil
	covers := w.pendingCopilotShutdownCovers
	w.pendingCopilotShutdownCovers = nil
	childCosts := w.pendingCopilotChildReportedCosts
	w.pendingCopilotChildReportedCosts = nil
	launchRepairs := w.pendingCopilotLaunchRepairs
	w.pendingCopilotLaunchRepairs = nil
	promotions := w.pendingCopilotPromotions
	w.pendingCopilotPromotions = nil
	w.toolCallSubagentLinkMu.Unlock()

	linkedCount := 0
	for _, link := range links {
		linked, err := targetDB.LinkToolCallSubagent(ctx, link.sessionID, link.toolUseID, link.subagentSessionID)
		if err != nil {
			return linkedCount, err
		}
		if linked {
			linkedCount++
		}
	}
	for _, repair := range launchRepairs {
		resolved, err := targetDB.RepairCopilotLaunchLink(ctx, repair.rootID, repair.subagentSessionID, repair.launchCallID)
		if err != nil {
			return linkedCount, err
		}
		if resolved {
			linkedCount++
		}
	}
	for _, cover := range covers {
		if err := applyCopilotShutdownCoverToChildren(ctx, targetDB, cover.parentID, cover.hasModelShutdown, cover.maxShutdownAt); err != nil {
			return linkedCount, err
		}
	}
	for _, cc := range childCosts {
		if _, err := targetDB.AssignCopilotChildReportedCost(ctx, cc.sessionID, cc.model, cc.occurredAt, cc.costMicros); err != nil {
			return linkedCount, err
		}
	}
	if len(promotions) > 0 {
		slices.Sort(promotions)
		promotions = slices.Compact(promotions)
		if err := targetDB.SetSessionDataVersionsContext(ctx, promotions, db.CurrentDataVersion()); err != nil {
			return linkedCount, err
		}
	}
	return linkedCount, nil
}

func (w *Writer) collectArchivedCopilotSubagents(ctx context.Context, rootID string) ([]db.Session, error) {
	store := w.historyStore()
	seen := map[string]bool{rootID: true}
	queue := []string{rootID}
	var out []db.Session
	for len(queue) > 0 {
		parentID := queue[0]
		queue = queue[1:]
		children, err := store.GetChildSessions(ctx, parentID)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if seen[child.ID] || !isNativeCopilotSubagent(rootID, child) {
				continue
			}
			seen[child.ID] = true
			out = append(out, child)
			queue = append(queue, child.ID)
		}
	}
	return out, nil
}

// resolveArchivedCopilotLaunchParent resolves a newly launched subagent's
// parent session when its launching tool call lived in a pruned rotated
// predecessor, returning the parent tool_calls link to apply once the write
// commits (keeping PrepareSessionWrite read-only).
func (w *Writer) resolveArchivedCopilotLaunchParent(
	ctx context.Context, sess *db.Session, launchCallID string,
) (*pendingToolCallSubagentLink, error) {
	link, _, err := w.resolveArchivedCopilotLaunchParentWithChange(ctx, sess, launchCallID)
	return link, err
}

func (w *Writer) resolveArchivedCopilotLaunchParentWithChange(
	ctx context.Context, sess *db.Session, launchCallID string,
) (*pendingToolCallSubagentLink, bool, error) {
	if launchCallID == "" {
		return nil, false, nil
	}
	rootID, _, ok := strings.Cut(sess.ID, ":subagent:")
	if !ok || rootID == "" {
		return nil, false, nil
	}
	store := w.historyStore()
	candidates := []string{rootID}
	children, err := w.collectArchivedCopilotSubagents(ctx, rootID)
	if err != nil {
		return nil, false, err
	}
	for _, child := range children {
		if child.ID != sess.ID {
			candidates = append(candidates, child.ID)
		}
	}
	for _, ownerID := range candidates {
		msgs, err := store.GetAllMessages(ctx, ownerID)
		if err != nil {
			return nil, false, err
		}
		for _, m := range msgs {
			for _, tc := range m.ToolCalls {
				if tc.ToolUseID == launchCallID {
					parentChanged := sess.ParentSessionID == nil || *sess.ParentSessionID != ownerID
					linkMissing := tc.SubagentSessionID != sess.ID
					parent := ownerID
					sess.ParentSessionID = &parent
					sess.RelationshipType = string(parser.RelSubagent)
					changed := parentChanged || linkMissing
					if !changed && w.ArchiveStore == nil {
						return nil, false, nil
					}
					return &pendingToolCallSubagentLink{
						sessionID:         ownerID,
						toolUseID:         launchCallID,
						subagentSessionID: sess.ID,
					}, changed, nil
				}
			}
		}
	}
	return nil, false, nil
}

func (w *Writer) upgradePreservedCopilotLaunch(
	ctx context.Context, history *ingest.HistoryResult, launchCallID string,
) (bool, *pendingToolCallSubagentLink, error) {
	link, changed, err := w.resolveArchivedCopilotLaunchParentWithChange(
		ctx, &history.Candidate.Session, launchCallID,
	)
	if err != nil {
		return false, nil, err
	}
	if !changed {
		if link != nil && w.ArchiveStore != nil {
			return false, link, nil
		}
		return false, nil, nil
	}
	msgs, err := w.historyStore().GetAllMessages(ctx, history.Candidate.Session.ID)
	if err != nil {
		return false, nil, err
	}
	fromPrior := make([]bool, len(msgs))
	priorHadModel := make([]bool, len(msgs))
	for i, m := range msgs {
		fromPrior[i] = true
		priorHadModel[i] = m.Model != ""
	}
	history.Candidate.Messages = msgs
	history.Action = ingest.HistoryMerge
	history.TruncatedCopilotMerged = true
	history.TruncatedCopilotContentChanged = true
	history.TruncatedCopilotFromPrior = fromPrior
	history.TruncatedCopilotPriorHadModel = priorHadModel
	return true, nil, nil
}

func (w *Writer) truncatedCopilotHasArchivedData(ctx context.Context, stored *db.Session) (bool, error) {
	if stored == nil {
		return false, nil
	}
	if stored.MessageCount > 0 || stored.NextOrdinal > 0 ||
		stored.TotalOutputTokens > 0 || stored.PeakContextTokens > 0 {
		return true, nil
	}
	events, err := w.archivedUsageEvents(ctx, stored.ID)
	if err != nil {
		return false, err
	}
	return len(events) > 0, nil
}

// ShouldPreserveTruncatedCopilotResults decides once before any writes how
// each parsed session from one incomplete rotated Copilot transcript interacts
// with archived history:
//   - Archived members get TruncatedCopilotUnset so
//     reconcileTruncatedCopilotHistory preserves their history and merges new
//     or recovered turns and usage.
//   - Unarchived members (first import, newly launched children, or recovered
//     historical children from a restored segment or newly available
//     session-store.db) get TruncatedCopilotAllow so they archive cleanly
//     without dropping recovered history.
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
	for i, pr := range results {
		if pr.Session.Agent != parser.AgentCopilot || !pr.Session.IsTruncated {
			continue
		}
		id := ApplyIDPrefixToID(w.IDPrefix, pr.Session.ID)
		stored, err := store.GetSessionFull(ctx, id)
		if err != nil {
			return nil, err
		}
		hasData, err := w.truncatedCopilotHasArchivedData(ctx, stored)
		if err != nil {
			return nil, err
		}
		if hasData {
			policies[i] = TruncatedCopilotUnset
		} else {
			policies[i] = TruncatedCopilotAllow
		}
	}
	return policies, nil
}

// ResolveTruncatedCopilotBatch decides once before any writes how each member
// of an incomplete rotated Copilot transcript in batch interacts with archived
// history; see ShouldPreserveTruncatedCopilotResults.
func (w *Writer) ResolveTruncatedCopilotBatch(ctx context.Context, batch []PendingWrite) error {
	store := w.historyStore()
	for i := range batch {
		pw := batch[i]
		if pw.SourceReserved || pw.TruncatedCopilot != TruncatedCopilotUnset ||
			pw.Sess.Agent != parser.AgentCopilot || !pw.Sess.IsTruncated {
			continue
		}
		id := ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID)
		stored, err := store.GetSessionFull(ctx, id)
		if err != nil {
			return err
		}
		hasData, err := w.truncatedCopilotHasArchivedData(ctx, stored)
		if err != nil {
			return err
		}
		if hasData {
			batch[i].TruncatedCopilot = TruncatedCopilotUnset
		} else {
			batch[i].TruncatedCopilot = TruncatedCopilotAllow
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

func copilotNanoAIUToMicros(nanoAIU int64) int64 {
	micros := nanoAIU / 100_000
	if nanoAIU%100_000 >= 50_000 {
		micros++
	}
	return micros
}

func copilotEventHasTokens(ev db.UsageEvent) bool {
	return ev.InputTokens != 0 || ev.OutputTokens != 0 ||
		ev.CacheCreationInputTokens != 0 || ev.CacheReadInputTokens != 0 ||
		ev.ReasoningTokens != 0
}

func copilotUsageEventsEqual(a, b []db.UsageEvent) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if makeCopilotUsageValKey(a[i]) != makeCopilotUsageValKey(b[i]) ||
			a[i].DedupKey != b[i].DedupKey || a[i].CostStatus != b[i].CostStatus {
			return false
		}
	}
	return true
}

func parseCopilotDedupNano(dedupKey string) int64 {
	const prefix = "|nano="
	_, rest, ok := strings.Cut(dedupKey, prefix)
	if !ok {
		return 0
	}
	if cut := strings.IndexByte(rest, '|'); cut >= 0 {
		rest = rest[:cut]
	}
	v, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func parseCopilotDedupCharge(dedupKey string) (micros int64, hasModels bool, ok bool) {
	const prefix = "|charge="
	_, rest, found := strings.Cut(dedupKey, prefix)
	if !found {
		return 0, false, false
	}
	hasNoModels := strings.Contains(rest, "|nomodels")
	if cut := strings.IndexByte(rest, '|'); cut >= 0 {
		rest = rest[:cut]
	}
	v, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || v < 0 {
		return 0, false, false
	}
	return v, !hasNoModels, true
}

func parseCopilotDedupRawCost(dedupKey string) (int64, bool) {
	const prefix = "|raw="
	_, rest, found := strings.Cut(dedupKey, prefix)
	if !found {
		return 0, false
	}
	if cut := strings.IndexByte(rest, '|'); cut >= 0 {
		rest = rest[:cut]
	}
	v, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func stampCopilotDedupRawCost(dedupKey string, rawMicros int64) string {
	chargeMicros, chargeHasModels, hasCharge := parseCopilotDedupCharge(dedupKey)
	base := dedupKey
	if b, _, found := strings.Cut(base, "|raw="); found {
		base = b
	}
	if b, _, found := strings.Cut(base, "|charge="); found {
		base = b
	}
	out := fmt.Sprintf("%s|raw=%d", base, rawMicros)
	if hasCharge {
		out = stampCopilotDedupCharge(out, chargeMicros, chargeHasModels)
	}
	return out
}

func stampCopilotDedupCharge(dedupKey string, micros int64, hasModels bool) string {
	rawMicros, hasRaw := parseCopilotDedupRawCost(dedupKey)
	base := dedupKey
	if b, _, found := strings.Cut(base, "|charge="); found {
		base = b
	}
	if b, _, found := strings.Cut(base, "|raw="); found {
		base = b
	}
	if hasRaw {
		base = fmt.Sprintf("%s|raw=%d", base, rawMicros)
	}
	tag := fmt.Sprintf("|charge=%d", micros)
	if !hasModels {
		tag += "|nomodels"
	}
	return base + tag
}

// adjustCopilotRootReportedCostAgainstArchivedSubagents deducts archived plus
// newly parsed pre-shutdown subagent charges from a root cumulative shutdown
// cost (matching requests 1-to-1 with the same token and key criteria used on
// children so distinct requests never collapse and corrected store charges
// replace prior receipts) and returns any subagents whose reported cost row
// must be installed or updated post-commit.
func (w *Writer) adjustCopilotRootReportedCostAgainstArchivedSubagents(
	ctx context.Context,
	subagents []db.Session,
	parsedSess parser.ParsedSession,
	ev *db.UsageEvent,
	grossRawMicros int64,
	isFromCurrentParse bool,
) (bool, []pendingCopilotChildReportedCost, error) {
	type childReqEntry struct {
		source                 string
		model                  string
		storeBase              string
		receiptID              string
		at                     string
		nano                   int64
		in, out                int
		cacheCreate, cacheRead int
		reas                   int
		preShutdown            bool
		matched                bool
	}
	type childInfo struct {
		hasReported     bool
		reportedMicros  int64
		hasUsageAtOrPre bool
		firstModel      string
		reqs            []childReqEntry
	}
	infoByChild := make(map[string]*childInfo, len(subagents))
	for _, child := range subagents {
		childEvents, evErr := w.archivedUsageEvents(ctx, child.ID)
		if evErr != nil {
			return false, nil, evErr
		}
		ci := &childInfo{}
		for _, ce := range childEvents {
			if ce.CostSource == parser.CopilotReportedCostSource && ce.Cost != nil {
				ci.hasReported = true
				ci.reportedMicros += ce.Cost.Microdollars
			}
			if ce.Source == "usage-record" || ce.Source == "session-store" {
				if ci.firstModel == "" && ce.Model != "" {
					ci.firstModel = ce.Model
				}
				nano := parseCopilotDedupNano(ce.DedupKey)
				preSh := ev.OccurredAt == "" || ce.OccurredAt == "" || !ingest.SessionTimeAfter(&ce.OccurredAt, &ev.OccurredAt)
				if preSh {
					ci.hasUsageAtOrPre = true
				}
				var storeBase, receiptID string
				if ce.Source == "session-store" {
					storeBase = ingest.CopilotStoreBaseKey(ce.DedupKey)
				} else {
					receiptID = ingest.CopilotReceiptEventID(ce.DedupKey)
				}
				ci.reqs = append(ci.reqs, childReqEntry{
					source:      ce.Source,
					model:       ce.Model,
					storeBase:   storeBase,
					receiptID:   receiptID,
					at:          ce.OccurredAt,
					nano:        nano,
					in:          ce.InputTokens,
					out:         ce.OutputTokens,
					cacheCreate: ce.CacheCreationInputTokens,
					cacheRead:   ce.CacheReadInputTokens,
					reas:        ce.ReasoningTokens,
					preShutdown: preSh,
				})
			}
		}
		infoByChild[child.ID] = ci
	}

	parsedChildIDs := make(map[string]bool)
	for _, req := range parsedSess.CopilotChildRequestCosts {
		cID := ApplyIDPrefixToID(w.IDPrefix, req.SessionID)
		parsedChildIDs[cID] = true
		if ev.OccurredAt != "" && req.OccurredAt != "" && ingest.SessionTimeAfter(&req.OccurredAt, &ev.OccurredAt) {
			continue
		}
		ci := infoByChild[cID]
		if ci == nil {
			ci = &childInfo{}
			infoByChild[cID] = ci
		}
		ci.hasUsageAtOrPre = true
		if ci.firstModel == "" && req.Model != "" {
			ci.firstModel = req.Model
		}
		var reqStoreBase, reqReceiptID string
		if req.Source == "session-store" {
			reqStoreBase = ingest.CopilotStoreBaseKey(req.DedupKey)
		} else {
			reqReceiptID = ingest.CopilotReceiptEventID(req.DedupKey)
		}
		tokensEqual := func(ar childReqEntry) bool {
			return ar.model == req.Model &&
				ar.in == req.InputTokens &&
				ar.out == req.OutputTokens &&
				ar.cacheCreate == req.CacheCreationInputTokens &&
				ar.cacheRead == req.CacheReadInputTokens &&
				ar.reas == req.ReasoningTokens
		}
		matchedIdx := -1
		for i := range ci.reqs {
			ar := &ci.reqs[i]
			if ar.matched {
				continue
			}
			if reqStoreBase != "" && ar.storeBase != "" {
				if reqStoreBase == ar.storeBase {
					matchedIdx = i
					break
				}
				continue
			}
			if reqReceiptID != "" && ar.receiptID != "" {
				if reqReceiptID == ar.receiptID {
					matchedIdx = i
					break
				}
				continue
			}
			if ar.source == req.Source && ar.at == req.OccurredAt && tokensEqual(*ar) {
				matchedIdx = i
				break
			}
		}
		if matchedIdx < 0 {
			for i := range ci.reqs {
				ar := &ci.reqs[i]
				if ar.matched || ar.source == req.Source {
					continue
				}
				if tokensEqual(*ar) && ingest.CopilotRequestTimesClose(ar.at, req.OccurredAt) {
					matchedIdx = i
					break
				}
			}
		}
		if matchedIdx >= 0 {
			ar := &ci.reqs[matchedIdx]
			ar.matched = true
			ar.preShutdown = true
			// Session-store rows are authoritative over archived receipts and
			// carry corrected charges when an archived store row is updated.
			if req.Source == "session-store" || (ar.source == req.Source && req.NanoAIU > 0) {
				ar.nano = req.NanoAIU
			}
			continue
		}
		ci.reqs = append(ci.reqs, childReqEntry{
			source:      req.Source,
			model:       req.Model,
			storeBase:   reqStoreBase,
			receiptID:   reqReceiptID,
			at:          req.OccurredAt,
			nano:        req.NanoAIU,
			in:          req.InputTokens,
			out:         req.OutputTokens,
			cacheCreate: req.CacheCreationInputTokens,
			cacheRead:   req.CacheReadInputTokens,
			reas:        req.ReasoningTokens,
			preShutdown: true,
			matched:     true,
		})
	}

	var totalChildMicros int64
	var pendingChildCosts []pendingCopilotChildReportedCost
	childIDs := make([]string, 0, len(infoByChild))
	for cID := range infoByChild {
		childIDs = append(childIDs, cID)
	}
	sort.Strings(childIDs)
	for _, cID := range childIDs {
		ci := infoByChild[cID]
		if ci == nil {
			continue
		}
		var preNano int64
		for _, ar := range ci.reqs {
			if ar.preShutdown {
				preNano += ar.nano
			}
		}
		var childMicros int64
		if preNano > 0 || !ci.hasReported {
			childMicros = copilotNanoAIUToMicros(preNano)
		} else {
			childMicros = ci.reportedMicros
		}
		totalChildMicros += childMicros
		// Install or update the child's exact copilot-reported cost row when:
		// - this shutdown came from the archive rather than the current parse
		//   (so copilot.go never split it onto newly recovered children),
		// - the child was not in the current parse (segment pruned), or
		// - the child's reported cost changed (e.g. corrected store charge).
		if ci.hasUsageAtOrPre && (!isFromCurrentParse || !parsedChildIDs[cID] || !ci.hasReported || ci.reportedMicros != childMicros) {
			pendingChildCosts = append(pendingChildCosts, pendingCopilotChildReportedCost{
				sessionID:  cID,
				model:      cmp.Or(ci.firstModel, "copilot"),
				occurredAt: ev.OccurredAt,
				costMicros: childMicros,
			})
		}
	}
	parentMicros := grossRawMicros - totalChildMicros
	if parentMicros < 0 {
		ev.Cost = nil
		ev.CostStatus = ""
		ev.CostSource = ""
		return false, nil, nil
	}
	cost := money.Money{Microdollars: parentMicros}
	ev.Cost = &cost
	if ev.DedupKey != "" {
		ev.DedupKey = stampCopilotDedupRawCost(ev.DedupKey, grossRawMicros)
	}
	return true, pendingChildCosts, nil
}

// collectCopilotRootReplacePostWork computes descendant fallback cleanup,
// child-receipt shutdown supersession, and pruned-child reported cost
// deductions when a rotated/truncated Copilot root takes the HistoryReplace
// path (all parent messages retained, while a child segment may have
// disappeared before a late inclusive shutdown arrived).
func (w *Writer) collectCopilotRootReplacePostWork(
	ctx context.Context,
	prepared *ingest.PreparedSession,
	parsedSess parser.ParsedSession,
) ([]pendingCopilotShutdownCover, []pendingCopilotChildReportedCost, error) {
	s := &prepared.Session
	var covers []pendingCopilotShutdownCover
	var childCosts []pendingCopilotChildReportedCost

	subagents, err := w.collectArchivedCopilotSubagents(ctx, s.ID)
	if err != nil {
		return nil, nil, err
	}

	// Check whether any archived or batch-sibling child holds per-request
	// receipts or session-store rows that supersede parent shutdown token
	// snapshots (matching copilot.go's shared session ledger).
	hasChildReceipts := false
	hasChildStore := false
	var earliestChildReceiptAt string
	recordChildReceipt := func(source, at string) {
		hasChildReceipts = true
		if source == "session-store" {
			hasChildStore = true
		}
		if at != "" && (earliestChildReceiptAt == "" || ingest.SessionTimeAfter(&earliestChildReceiptAt, &at)) {
			earliestChildReceiptAt = at
		}
	}
	for _, child := range subagents {
		childEvents, evErr := w.archivedUsageEvents(ctx, child.ID)
		if evErr != nil {
			return nil, nil, evErr
		}
		for _, ce := range childEvents {
			if ce.Source == "usage-record" || ce.Source == "session-store" {
				recordChildReceipt(ce.Source, ce.OccurredAt)
			}
		}
	}
	for _, req := range parsedSess.CopilotChildRequestCosts {
		recordChildReceipt(req.Source, req.OccurredAt)
	}

	if hasChildReceipts {
		hasOwnReceipts := false
		var maxOwnReceiptAt string
		for _, ev := range prepared.UsageEvents {
			if ev.Source == "usage-record" || ev.Source == "session-store" {
				hasOwnReceipts = true
				if ev.OccurredAt != "" && (maxOwnReceiptAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &maxOwnReceiptAt)) {
					maxOwnReceiptAt = ev.OccurredAt
				}
			}
		}
		supersededAny := false
		filtered := make([]db.UsageEvent, 0, len(prepared.UsageEvents))
		for _, ev := range prepared.UsageEvents {
			if ev.Source == "shutdown" && copilotEventHasTokens(ev) &&
				(hasChildStore || earliestChildReceiptAt == "" || ev.OccurredAt == "" ||
					!ingest.SessionTimeAfter(&earliestChildReceiptAt, &ev.OccurredAt)) {
				supersededAny = true
				if (ev.CostSource == parser.CopilotReportedCostSource || ev.CostSource == "copilot-settled") && ev.Cost != nil {
					ev.InputTokens = 0
					ev.OutputTokens = 0
					ev.CacheCreationInputTokens = 0
					ev.CacheReadInputTokens = 0
					ev.ReasoningTokens = 0
					filtered = append(filtered, ev)
				}
				continue
			}
			filtered = append(filtered, ev)
		}
		if supersededAny {
			prepared.UsageEvents = filtered
			keptOut := 0
			hasBilled := false
			var maxRetainedShutdownAt string
			hasRetainedShutdown := false
			for _, ev := range prepared.UsageEvents {
				keptOut += ev.OutputTokens
				if ev.Source != "shutdown" || copilotEventHasTokens(ev) {
					hasBilled = true
				}
				if ev.Source == "shutdown" && copilotEventHasTokens(ev) {
					hasRetainedShutdown = true
					if ev.OccurredAt != "" && (maxRetainedShutdownAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &maxRetainedShutdownAt)) {
						maxRetainedShutdownAt = ev.OccurredAt
					}
				}
			}
			uncoveredOut := 0
			for i := range prepared.Messages {
				m := &prepared.Messages[i]
				if m.Role != "assistant" || m.OutputTokens <= 0 {
					continue
				}
				coveredByOwn := hasOwnReceipts && (maxOwnReceiptAt == "" || m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &maxOwnReceiptAt))
				coveredBySh := hasRetainedShutdown && (maxRetainedShutdownAt == "" || m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &maxRetainedShutdownAt))
				if coveredByOwn || coveredBySh {
					continue
				}
				uncoveredOut += m.OutputTokens
				if m.Model != "" && len(m.TokenUsage) == 0 {
					m.TokenUsage = jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, m.OutputTokens))
				}
			}
			s.TotalOutputTokens = keptOut + uncoveredOut
			s.HasTotalOutputTokens = hasBilled || uncoveredOut > 0
		}
	}

	var maxModelShutdownAt string
	hasModelShutdown := false
	reportedIdx := -1
	for i, ev := range prepared.UsageEvents {
		if ev.Source == "shutdown" && copilotEventHasTokens(ev) {
			hasModelShutdown = true
			if ev.OccurredAt != "" && (maxModelShutdownAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &maxModelShutdownAt)) {
				maxModelShutdownAt = ev.OccurredAt
			}
		}
		if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
			reportedIdx = i
		}
	}
	prevHasModelShutdown := false
	if prevEvents, prevErr := w.archivedUsageEvents(ctx, s.ID); prevErr == nil {
		for _, pev := range prevEvents {
			if pev.Source == "shutdown" && copilotEventHasTokens(pev) {
				prevHasModelShutdown = true
				break
			}
		}
	}
	if hasModelShutdown || prevHasModelShutdown {
		covers = append(covers, pendingCopilotShutdownCover{
			parentID:         s.ID,
			maxShutdownAt:    maxModelShutdownAt,
			hasModelShutdown: hasModelShutdown,
		})
	}
	if reportedIdx >= 0 && parsedSess.HasCopilotShutdownRawCost && (len(subagents) > 0 || len(parsedSess.CopilotChildRequestCosts) > 0) {
		ev := prepared.UsageEvents[reportedIdx]
		ok, pending, err := w.adjustCopilotRootReportedCostAgainstArchivedSubagents(
			ctx, subagents, parsedSess, &ev, parsedSess.CopilotShutdownRawCostMicros, true,
		)
		if err != nil {
			return nil, nil, err
		}
		prepared.UsageEvents[reportedIdx] = ev
		if ok {
			childCosts = append(childCosts, pending...)
		}
	}
	return covers, childCosts, nil
}

type copilotChildOwnedReq struct {
	source                 string
	model, at              string
	in, out                int
	cacheCreate, cacheRead int
	reas                   int
	used                   bool
}

type copilotChildReceiptIndex struct {
	hasChildReceipts     bool
	hasChildStore        bool
	earliestAt           string
	latestChildReceiptAt string
	storeBases           map[string]bool
	receiptIDs           map[string]bool
	reqs                 []copilotChildOwnedReq
}

func (idx *copilotChildReceiptIndex) record(source, dedupKey, model, at string, in, out, cacheCreate, cacheRead, reas int, trackLatest bool) {
	idx.hasChildReceipts = true
	if at != "" && (idx.earliestAt == "" || ingest.SessionTimeAfter(&idx.earliestAt, &at)) {
		idx.earliestAt = at
	}
	if source == "session-store" {
		idx.hasChildStore = true
		if base := ingest.CopilotStoreBaseKey(dedupKey); base != "" {
			idx.storeBases[base] = true
		}
	} else if evID := ingest.CopilotReceiptEventID(dedupKey); evID != "" {
		idx.receiptIDs[evID] = true
	}
	idx.reqs = append(idx.reqs, copilotChildOwnedReq{
		source:      source,
		model:       model,
		at:          at,
		in:          in,
		out:         out,
		cacheCreate: cacheCreate,
		cacheRead:   cacheRead,
		reas:        reas,
	})
	if trackLatest && at != "" && (idx.latestChildReceiptAt == "" || ingest.SessionTimeAfter(&at, &idx.latestChildReceiptAt)) {
		idx.latestChildReceiptAt = at
	}
}

func (idx *copilotChildReceiptIndex) matchesParentEvent(ev db.UsageEvent) bool {
	if idx == nil || (ev.Source != "session-store" && ev.Source != "usage-record") {
		return false
	}
	if ev.Source == "session-store" {
		if base := ingest.CopilotStoreBaseKey(ev.DedupKey); base != "" && idx.storeBases[base] {
			return true
		}
	} else if evID := ingest.CopilotReceiptEventID(ev.DedupKey); evID != "" && idx.receiptIDs[evID] {
		return true
	}
	for i := range idx.reqs {
		cr := &idx.reqs[i]
		if cr.used {
			continue
		}
		if cr.model != ev.Model ||
			cr.in != ev.InputTokens ||
			cr.out != ev.OutputTokens ||
			cr.cacheCreate != ev.CacheCreationInputTokens ||
			cr.cacheRead != ev.CacheReadInputTokens ||
			cr.reas != ev.ReasoningTokens {
			continue
		}
		if cr.at == ev.OccurredAt || (cr.source != ev.Source && ingest.CopilotRequestTimesClose(cr.at, ev.OccurredAt)) {
			cr.used = true
			return true
		}
	}
	return false
}

func (w *Writer) collectCopilotChildReceiptIndex(
	ctx context.Context,
	subagents []db.Session,
	parsedReqs []parser.CopilotChildRequestCost,
) (*copilotChildReceiptIndex, error) {
	idx := &copilotChildReceiptIndex{
		storeBases: make(map[string]bool),
		receiptIDs: make(map[string]bool),
	}
	for _, child := range subagents {
		childEvents, evErr := w.archivedUsageEvents(ctx, child.ID)
		if evErr != nil {
			return nil, evErr
		}
		for _, ce := range childEvents {
			if ce.Source == "usage-record" || ce.Source == "session-store" {
				idx.record(ce.Source, ce.DedupKey, ce.Model, ce.OccurredAt,
					ce.InputTokens, ce.OutputTokens, ce.CacheCreationInputTokens, ce.CacheReadInputTokens, ce.ReasoningTokens, false)
			}
		}
	}
	for _, req := range parsedReqs {
		idx.record(req.Source, req.DedupKey, req.Model, req.OccurredAt,
			req.InputTokens, req.OutputTokens, req.CacheCreationInputTokens, req.CacheReadInputTokens, req.ReasoningTokens, true)
	}
	return idx, nil
}

func clearCopilotReportedCosts(kept []db.UsageEvent, usedKeys map[string]bool, clearSettled bool) ([]db.UsageEvent, bool) {
	cleared := false
	// Record which shutdown timestamps already have a |charge= boundary tag
	// (stamped by copilot.go on the last row of a multi-model shutdown) so
	// clearing a reported cost on the first row never stamps a duplicate
	// boundary tag that splits equally weighted models across two windows.
	taggedAt := make(map[string]bool)
	lastModelIdxAt := make(map[string]int)
	for i, existing := range kept {
		if existing.Source == "shutdown" && copilotEventHasTokens(existing) {
			lastModelIdxAt[existing.OccurredAt] = i
			if _, _, hasTag := parseCopilotDedupCharge(existing.DedupKey); hasTag {
				taggedAt[existing.OccurredAt] = true
			}
		}
	}
	pendingStamp := make(map[int]int64)
	for _, existing := range kept {
		if existing.CostSource == parser.CopilotReportedCostSource &&
			existing.Source == "shutdown" && existing.Cost != nil && copilotEventHasTokens(existing) {
			if !taggedAt[existing.OccurredAt] {
				if targetIdx, ok := lastModelIdxAt[existing.OccurredAt]; ok {
					pendingStamp[targetIdx] = existing.Cost.Microdollars
					taggedAt[existing.OccurredAt] = true
				}
			}
		}
	}
	filtered := kept[:0]
	for i, existing := range kept {
		if micros, ok := pendingStamp[i]; ok {
			existing.DedupKey = stampCopilotDedupCharge(existing.DedupKey, micros, true)
			usedKeys[existing.DedupKey] = true
		}
		if existing.CostSource == parser.CopilotReportedCostSource {
			cleared = true
			existing.Cost = nil
			existing.CostStatus = ""
			existing.CostSource = ""
			if existing.Source == "shutdown" && !copilotEventHasTokens(existing) {
				continue
			}
		} else if clearSettled && existing.CostSource == "copilot-settled" {
			cleared = true
			existing.Cost = nil
			existing.CostStatus = ""
			existing.CostSource = ""
		}
		filtered = append(filtered, existing)
	}
	return filtered, cleared
}

// keepTruncatedCopilotUsage preserves archived Copilot usage events, reconciles
// session-store recovery, cumulative shutdown charges (including archived
// subagent deductions and settled historical costs on resume), and pairs
// per-request receipts 1-to-1 with assistant replies across truncation
// boundaries so session totals, daily usage, and costs agree with a complete
// journal parse.
func (w *Writer) keepTruncatedCopilotUsage(
	ctx context.Context,
	prepared *ingest.PreparedSession,
	parsedSess parser.ParsedSession,
	history ingest.HistoryResult,
) (bool, []pendingCopilotShutdownCover, []pendingCopilotChildReportedCost, bool, error) {
	s := &prepared.Session
	prior, err := w.historyStore().GetSessionFull(ctx, s.ID)
	if err != nil || prior == nil {
		return false, nil, nil, false, err
	}
	archivedEvents, err := w.archivedUsageEvents(ctx, s.ID)
	if err != nil {
		return false, nil, nil, false, err
	}
	isSubagent := strings.Contains(s.ID, ":subagent:")

	fromPrior := history.TruncatedCopilotFromPrior
	if len(fromPrior) != len(prepared.Messages) {
		fromPrior = make([]bool, len(prepared.Messages))
	}
	priorHadModel := history.TruncatedCopilotPriorHadModel
	if len(priorHadModel) != len(prepared.Messages) {
		priorHadModel = make([]bool, len(prepared.Messages))
		for i, m := range prepared.Messages {
			priorHadModel[i] = m.Model != ""
		}
	}

	// Collect user prompt timestamps from both merged messages and the
	// unprojected candidate (preserving turn boundaries in usage-only archives).
	promptTimes := make([]string, 0, len(history.TruncatedCopilotUserPromptTimes))
	for _, m := range prepared.Messages {
		if m.Role == "user" && !m.IsSystem && m.Timestamp != "" {
			promptTimes = append(promptTimes, m.Timestamp)
		}
	}
	promptTimes = append(promptTimes, history.TruncatedCopilotUserPromptTimes...)
	hasPromptBetween := func(t1, t2 string) bool {
		if t1 == "" || t2 == "" || t1 == t2 {
			return false
		}
		if ingest.SessionTimeAfter(&t1, &t2) {
			t1, t2 = t2, t1
		}
		for _, p := range promptTimes {
			if ingest.SessionTimeAfter(&p, &t1) && !ingest.SessionTimeAfter(&p, &t2) {
				return true
			}
		}
		return false
	}

	// Reconstruct initial per-message coverage from persisted TokenUsage on
	// archived rows and parser output on newly inserted rows.
	archivedEventOutput := 0
	for _, ev := range archivedEvents {
		archivedEventOutput += ev.OutputTokens
	}
	archivedKnownUncovered := 0
	for i, m := range prepared.Messages {
		if !fromPrior[i] {
			continue
		}
		if m.Role == "assistant" && m.OutputTokens > 0 && m.Model != "" && len(m.TokenUsage) > 0 {
			archivedKnownUncovered += m.OutputTokens
		}
	}
	archivedUnknownUncovered := max(0, prior.TotalOutputTokens-archivedEventOutput-archivedKnownUncovered)

	covered := make([]bool, len(prepared.Messages))
	parsedCoveredStr := ""
	if !parsedSess.UsageCoveredAt.IsZero() {
		parsedCoveredStr = parsedSess.UsageCoveredAt.UTC().Format(time.RFC3339Nano)
	}
	for i := len(prepared.Messages) - 1; i >= 0; i-- {
		if !fromPrior[i] {
			continue
		}
		m := prepared.Messages[i]
		if m.Role != "assistant" || m.OutputTokens <= 0 {
			continue
		}
		if priorHadModel[i] {
			covered[i] = len(m.TokenUsage) == 0
		} else {
			if archivedUnknownUncovered >= m.OutputTokens {
				archivedUnknownUncovered -= m.OutputTokens
				covered[i] = false
			} else {
				covered[i] = true
			}
		}
	}
	for i, m := range prepared.Messages {
		if fromPrior[i] {
			continue
		}
		if m.Role != "assistant" || m.OutputTokens <= 0 {
			continue
		}
		if m.Model != "" {
			covered[i] = len(m.TokenUsage) == 0
		} else if parsedCoveredStr != "" && (m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &parsedCoveredStr)) {
			covered[i] = true
		}
	}

	var cachedSubagents []db.Session
	var subagentsLoaded bool
	loadSubagents := func() ([]db.Session, error) {
		if subagentsLoaded {
			return cachedSubagents, nil
		}
		subs, subErr := w.collectArchivedCopilotSubagents(ctx, s.ID)
		if subErr != nil {
			return nil, subErr
		}
		cachedSubagents = subs
		subagentsLoaded = true
		return cachedSubagents, nil
	}

	var pendingChildCosts []pendingCopilotChildReportedCost
	adjustRootReportedCost := func(ev *db.UsageEvent, grossRawMicros int64, isFromCurrentParse bool) (bool, error) {
		if isSubagent {
			return true, nil
		}
		subagents, subErr := loadSubagents()
		if subErr != nil {
			return false, subErr
		}
		if len(subagents) == 0 && len(parsedSess.CopilotChildRequestCosts) == 0 {
			if ev.DedupKey != "" {
				ev.DedupKey = stampCopilotDedupRawCost(ev.DedupKey, grossRawMicros)
			}
			return true, nil
		}
		ok, pending, adjErr := w.adjustCopilotRootReportedCostAgainstArchivedSubagents(
			ctx, subagents, parsedSess, ev, grossRawMicros, isFromCurrentParse,
		)
		if adjErr != nil {
			return false, adjErr
		}
		if ok && len(pending) > 0 {
			pendingChildCosts = append(pendingChildCosts, pending...)
		}
		return ok, nil
	}

	hasNewStore := slices.ContainsFunc(prepared.UsageEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "session-store"
	})
	hasArchivedStore := slices.ContainsFunc(archivedEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "session-store"
	})
	prevHasModelShutdown := slices.ContainsFunc(archivedEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "shutdown" && copilotEventHasTokens(ev)
	})

	// Compute the earliest usable receipt timestamp across this session and
	// (for root parents) any archived or newly discovered batch-sibling
	// subagents, matching copilot.go's shared session ledger: shutdown tokens
	// strictly before the first usable receipt are preserved, whereas shutdown
	// snapshots at or after the first usable receipt are superseded by
	// per-request receipts.
	var earliestReceiptAt string
	hasAnyReceipts := false
	hasChildReceipts := false
	hasChildStore := false
	var latestChildReceiptAt string
	recordReceiptAt := func(at string) {
		hasAnyReceipts = true
		if at != "" && (earliestReceiptAt == "" || ingest.SessionTimeAfter(&earliestReceiptAt, &at)) {
			earliestReceiptAt = at
		}
	}
	for _, ev := range archivedEvents {
		if ev.Source == "usage-record" || ev.Source == "session-store" {
			recordReceiptAt(ev.OccurredAt)
		}
	}
	for _, ev := range prepared.UsageEvents {
		if ev.Source == "usage-record" || ev.Source == "session-store" {
			recordReceiptAt(ev.OccurredAt)
		}
	}
	var childIdx *copilotChildReceiptIndex
	if !isSubagent {
		subagents, subErr := loadSubagents()
		if subErr != nil {
			return false, nil, nil, false, subErr
		}
		var idxErr error
		childIdx, idxErr = w.collectCopilotChildReceiptIndex(ctx, subagents, parsedSess.CopilotChildRequestCosts)
		if idxErr != nil {
			return false, nil, nil, false, idxErr
		}
		if childIdx.hasChildReceipts {
			hasChildReceipts = true
			hasChildStore = childIdx.hasChildStore
			latestChildReceiptAt = childIdx.latestChildReceiptAt
			recordReceiptAt(childIdx.earliestAt)
		}
	}
	parentReqMovedToChild := func(ev db.UsageEvent) bool {
		return !isSubagent && childIdx.matchesParentEvent(ev)
	}
	shutdownSupersededByReceipts := func(ev db.UsageEvent) bool {
		if ev.Source != "shutdown" {
			return false
		}
		if hasNewStore || hasArchivedStore || hasChildStore {
			return true
		}
		if !hasAnyReceipts {
			return false
		}
		// Keep shutdown tokens strictly preceding the earliest usable receipt.
		if earliestReceiptAt != "" && ev.OccurredAt != "" && ingest.SessionTimeAfter(&earliestReceiptAt, &ev.OccurredAt) {
			return false
		}
		return true
	}

	kept := make([]db.UsageEvent, 0, len(archivedEvents)+len(prepared.UsageEvents))
	usedKeys := make(map[string]bool, len(archivedEvents)+len(prepared.UsageEvents))
	nextPos := len(archivedEvents)
	allocKey := func(ev *db.UsageEvent) {
		if ev.DedupKey != "" && !usedKeys[ev.DedupKey] {
			usedKeys[ev.DedupKey] = true
			return
		}
		rawMicros, hasRaw := parseCopilotDedupRawCost(ev.DedupKey)
		chargeMicros, chargeHasModels, hasCharge := parseCopilotDedupCharge(ev.DedupKey)
		for {
			candidateKey := fmt.Sprintf("shutdown:%s:%s:%d", s.ID, ev.Model, nextPos)
			if hasRaw {
				candidateKey = stampCopilotDedupRawCost(candidateKey, rawMicros)
			}
			if hasCharge {
				candidateKey = stampCopilotDedupCharge(candidateKey, chargeMicros, chargeHasModels)
			}
			nextPos++
			if !usedKeys[candidateKey] {
				ev.DedupKey = candidateKey
				usedKeys[candidateKey] = true
				return
			}
		}
	}
	clearReportedCost := func(clearSettled bool) bool {
		var cleared bool
		kept, cleared = clearCopilotReportedCosts(kept, usedKeys, clearSettled)
		return cleared
	}

	usageChanged := false
	var latestArchivedReportedAt string
	var archivedReportedMicros int64
	archivedReportedHasModels := false
	for _, ev := range archivedEvents {
		if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
			archivedReportedMicros += ev.Cost.Microdollars
			if copilotEventHasTokens(ev) {
				archivedReportedHasModels = true
			}
			if ev.OccurredAt != "" && (latestArchivedReportedAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestArchivedReportedAt)) {
				latestArchivedReportedAt = ev.OccurredAt
			}
		}
	}

	var latestNewUsageRecordAt string
	var latestNewStoreAt string
	var latestNewReportedAt string
	var newAcceptedReceipts []db.UsageEvent
	var newAcceptedModelShutdowns []db.UsageEvent
	hasIncomingSettledShutdown := false
	latestResumedChargeAt := latestArchivedReportedAt
	hasPriorModelShutdown := slices.ContainsFunc(archivedEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "shutdown" && copilotEventHasTokens(ev)
	})
	hasArchivedReceipts := slices.ContainsFunc(archivedEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "session-store" || ev.Source == "usage-record"
	})
	hasIncomingReceipts := hasNewStore || slices.ContainsFunc(prepared.UsageEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "usage-record"
	})
	hasRemainder := slices.ContainsFunc(archivedEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "transcript-output-remainder"
	}) || slices.ContainsFunc(prepared.UsageEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "transcript-output-remainder"
	})
	unknownExcess := 0
	recomputeOutputRemainder := func() {
		kept, unknownExcess = recomputeCopilotOutputRemainder(s.ID, kept, prepared.Messages, covered, allocKey)
	}

	archivedChildUnchargedNanoUpTo := func(at string) int64 {
		return copilotKeptChildNanoUpTo(archivedEvents, at)
	}
	storeMatchesReceipt := func(storeEv, receiptEv db.UsageEvent) bool {
		return storeEv.Model == receiptEv.Model &&
			storeEv.InputTokens == receiptEv.InputTokens &&
			storeEv.OutputTokens == receiptEv.OutputTokens &&
			storeEv.CacheCreationInputTokens == receiptEv.CacheCreationInputTokens &&
			storeEv.CacheReadInputTokens == receiptEv.CacheReadInputTokens &&
			storeEv.ReasoningTokens == receiptEv.ReasoningTokens &&
			ingest.CopilotRequestTimesClose(storeEv.OccurredAt, receiptEv.OccurredAt) &&
			!hasPromptBetween(storeEv.OccurredAt, receiptEv.OccurredAt)
	}

	var pendingCovers []pendingCopilotShutdownCover
	supersededArchivedShutdown := false
	removedParentMovedToChild := false
	if hasNewStore {
		// Session-store recovery path: replace archived session-store rows
		// whose durable base DedupKey reappears in the current store (so
		// corrected store rows take effect), retain archived store rows absent
		// from the current store, match archived usage-record rows 1-to-1
		// against store rows (retaining unmatched receipts in store gaps),
		// drop archived parent copies now owned by children, drop shutdown
		// token snapshots while retaining exact reported/settled charges, and
		// recompute transcript-output-remainder fresh.
		incomingStoreKeys := make(map[string]bool)
		archivedStoreKeys := make(map[string]bool)
		storeKeys := make(map[string]bool)
		var allStoreRows []db.UsageEvent
		var maxStoreAt string
		recordStoreSpan := func(at string) {
			if at == "" {
				return
			}
			if maxStoreAt == "" || ingest.SessionTimeAfter(&at, &maxStoreAt) {
				maxStoreAt = at
			}
		}
		for _, ev := range prepared.UsageEvents {
			if ev.Source == "session-store" {
				if base := ingest.CopilotStoreBaseKey(ev.DedupKey); base != "" {
					incomingStoreKeys[base] = true
				}
				allStoreRows = append(allStoreRows, ev)
				recordStoreSpan(ev.OccurredAt)
			}
		}
		for _, ev := range archivedEvents {
			if ev.Source == "session-store" {
				if parentReqMovedToChild(ev) {
					continue
				}
				base := ingest.CopilotStoreBaseKey(ev.DedupKey)
				if base != "" {
					archivedStoreKeys[base] = true
					if !incomingStoreKeys[base] {
						allStoreRows = append(allStoreRows, ev)
					}
				} else {
					allStoreRows = append(allStoreRows, ev)
				}
				recordStoreSpan(ev.OccurredAt)
			}
		}
		storeRowUsedForReceipt := make([]bool, len(allStoreRows))
		replacedStoreBases := make(map[string]bool)

		for _, ev := range archivedEvents {
			if ev.Source == "transcript-output-remainder" {
				continue
			}
			if parentReqMovedToChild(ev) {
				removedParentMovedToChild = true
				usageChanged = true
				continue
			}
			if ev.Source == "session-store" {
				base := ingest.CopilotStoreBaseKey(ev.DedupKey)
				if base != "" {
					if incomingStoreKeys[base] || storeKeys[base] {
						continue
					}
					storeKeys[base] = true
					usedKeys[ev.DedupKey] = true
				}
				kept = append(kept, ev)
				continue
			}
			if ev.Source == "usage-record" {
				// Match archived receipts 1-to-1 against store rows (allowing
				// short flush timestamp skew and corrected charges) so
				// unmatched receipts in store gaps retain their full tokens.
				matchedStore := false
				for si, se := range allStoreRows {
					if storeRowUsedForReceipt[si] {
						continue
					}
					if storeMatchesReceipt(se, ev) {
						storeRowUsedForReceipt[si] = true
						if base := ingest.CopilotStoreBaseKey(se.DedupKey); base != "" {
							replacedStoreBases[base] = true
						}
						matchedStore = true
						break
					}
				}
				if matchedStore {
					continue
				}
				if ev.DedupKey != "" {
					usedKeys[ev.DedupKey] = true
				}
				kept = append(kept, ev)
				continue
			}
			if ev.Source == "shutdown" {
				if copilotEventHasTokens(ev) {
					supersededArchivedShutdown = true
					usageChanged = true
				}
				if (ev.CostSource == parser.CopilotReportedCostSource || ev.CostSource == "copilot-settled") && ev.Cost != nil {
					// Zero token fields on retained reported and settled shutdown
					// rows because recovered session-store rows replace shutdown
					// token snapshots while exact dollar charges remain valid.
					ev.InputTokens = 0
					ev.OutputTokens = 0
					ev.CacheCreationInputTokens = 0
					ev.CacheReadInputTokens = 0
					ev.ReasoningTokens = 0
					if ev.DedupKey != "" {
						usedKeys[ev.DedupKey] = true
					}
					kept = append(kept, ev)
				}
			}
		}

		childStoreReqIdx := 0
		var newChildStoreNanoAIU int64
		for _, ev := range prepared.UsageEvents {
			if ev.Source == "transcript-output-remainder" {
				continue
			}
			if ev.Source == "session-store" {
				var reqNano int64
				if isSubagent && childStoreReqIdx < len(parsedSess.CopilotChildRequestCosts) {
					reqNano = parsedSess.CopilotChildRequestCosts[childStoreReqIdx].NanoAIU
					childStoreReqIdx++
				}
				base := ingest.CopilotStoreBaseKey(ev.DedupKey)
				if base != "" && storeKeys[base] {
					continue
				}
				wasArchived := base != "" && archivedStoreKeys[base]
				replacedArchivedReceipt := base != "" && replacedStoreBases[base]
				ev.SessionID = s.ID
				if base != "" {
					storeKeys[base] = true
					usedKeys[ev.DedupKey] = true
				} else {
					allocKey(&ev)
				}
				if !wasArchived && !replacedArchivedReceipt {
					newChildStoreNanoAIU += reqNano
					if ev.OccurredAt != "" && (latestNewStoreAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestNewStoreAt)) {
						latestNewStoreAt = ev.OccurredAt
					}
				}
				kept = append(kept, ev)
				continue
			}
			if ev.Source == "shutdown" && ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
				if latestArchivedReportedAt != "" && ev.OccurredAt != "" && ingest.SessionTimeAfter(&latestArchivedReportedAt, &ev.OccurredAt) {
					continue
				}
				ev.InputTokens = 0
				ev.OutputTokens = 0
				ev.CacheCreationInputTokens = 0
				ev.CacheReadInputTokens = 0
				ev.ReasoningTokens = 0
				if !isSubagent {
					if parsedSess.HasCopilotShutdownRawCost {
						ok, adjErr := adjustRootReportedCost(&ev, parsedSess.CopilotShutdownRawCostMicros, true)
						if adjErr != nil {
							return false, nil, nil, false, adjErr
						}
						if !ok {
							continue
						}
					}
				} else if totalNano := copilotKeptChildNanoUpTo(kept, ev.OccurredAt); totalNano > 0 {
					sumCost := money.Money{Microdollars: copilotNanoAIUToMicros(totalNano)}
					ev.Cost = &sumCost
				} else if archivedReportedMicros > 0 {
					if latestNewStoreAt == "" {
						continue
					}
					deltaMicros := ev.Cost.Microdollars
					if len(parsedSess.CopilotChildRequestCosts) > 0 {
						deltaMicros = copilotNanoAIUToMicros(newChildStoreNanoAIU)
					}
					sumCost := money.Money{Microdollars: archivedReportedMicros + deltaMicros}
					ev.Cost = &sumCost
				}
				clearReportedCost(false)
				ev.SessionID = s.ID
				allocKey(&ev)
				if ev.OccurredAt != "" {
					latestNewReportedAt = ev.OccurredAt
					latestArchivedReportedAt = ev.OccurredAt
				}
				kept = append(kept, ev)
			}
		}

		// Mark every assistant reply up through maxStoreAt as covered by the
		// recovered store and clear fallback TokenUsage so analytics never double-count.
		for i := range prepared.Messages {
			m := &prepared.Messages[i]
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if maxStoreAt != "" && (m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &maxStoreAt)) {
				covered[i] = true
				if len(m.TokenUsage) > 0 {
					m.TokenUsage = nil
					usageChanged = true
				}
			}
		}
		if !isSubagent && prevHasModelShutdown {
			pendingCovers = append(pendingCovers, pendingCopilotShutdownCover{
				parentID:         s.ID,
				hasModelShutdown: false,
			})
		}

		recomputeOutputRemainder()
	} else {
		// Non-store path (usage-record and/or shutdown events).
		// Drop or zero tokens on any already-archived shutdown that is now
		// superseded by a restored earlier receipt or sibling child store, and
		// drop archived parent requests whose ownership moved to a child.
		var archivedStoreRows []db.UsageEvent
		var maxArchStoreAt string
		for _, ev := range archivedEvents {
			if parentReqMovedToChild(ev) {
				removedParentMovedToChild = true
				usageChanged = true
				continue
			}
			if ev.Source == "session-store" {
				archivedStoreRows = append(archivedStoreRows, ev)
				if ev.OccurredAt != "" && (maxArchStoreAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &maxArchStoreAt)) {
					maxArchStoreAt = ev.OccurredAt
				}
			}
			if shutdownSupersededByReceipts(ev) && copilotEventHasTokens(ev) {
				supersededArchivedShutdown = true
				if (ev.CostSource == parser.CopilotReportedCostSource || ev.CostSource == "copilot-settled") && ev.Cost != nil {
					ev.InputTokens = 0
					ev.OutputTokens = 0
					ev.CacheCreationInputTokens = 0
					ev.CacheReadInputTokens = 0
					ev.ReasoningTokens = 0
					kept = append(kept, ev)
				}
				usageChanged = true
				continue
			}
			kept = append(kept, ev)
		}
		archivedStoreRowUsed := make([]bool, len(archivedStoreRows))

		type shutdownTokenKey struct {
			model, occurredAt                     string
			in, out, cacheCreate, cacheRead, reas int
		}
		makeShutdownTokenKey := func(ev db.UsageEvent) shutdownTokenKey {
			return shutdownTokenKey{
				model:       ev.Model,
				occurredAt:  ev.OccurredAt,
				in:          ev.InputTokens,
				out:         ev.OutputTokens,
				cacheCreate: ev.CacheCreationInputTokens,
				cacheRead:   ev.CacheReadInputTokens,
				reas:        ev.ReasoningTokens,
			}
		}
		archivedVals := make(map[copilotUsageValKey]int, len(kept))
		archivedValsNoID := make(map[copilotUsageValKey]int, len(kept))
		archivedReceiptIDs := make(map[string]bool)
		archivedShutdowns := make(map[shutdownTokenKey][]int)
		for i, ev := range kept {
			if ev.DedupKey != "" {
				usedKeys[ev.DedupKey] = true
			}
			vk := makeCopilotUsageValKey(ev)
			archivedVals[vk]++
			if ev.Source == "usage-record" {
				if evID := ingest.CopilotReceiptEventID(ev.DedupKey); evID != "" {
					archivedReceiptIDs[evID] = true
				} else {
					archivedValsNoID[vk]++
				}
			}
			if ev.Source == "shutdown" && copilotEventHasTokens(ev) {
				sk := makeShutdownTokenKey(ev)
				archivedShutdowns[sk] = append(archivedShutdowns[sk], i)
			}
		}

		childReqIdx := 0
		var newChildNanoAIU int64
		for _, ev := range prepared.UsageEvents {
			if ev.Source == "transcript-output-remainder" {
				continue
			}
			var reqNano int64
			if isSubagent && ev.Source == "usage-record" && childReqIdx < len(parsedSess.CopilotChildRequestCosts) {
				reqNano = parsedSess.CopilotChildRequestCosts[childReqIdx].NanoAIU
				childReqIdx++
			}
			if ev.Source == "usage-record" && len(archivedStoreRows) > 0 {
				// Archived session-store rows take precedence over 1-to-1
				// matched log receipts when session-store.db disappears later,
				// while unmatched receipts (including gaps between store rows)
				// are retained.
				matchedStore := false
				for si, se := range archivedStoreRows {
					if archivedStoreRowUsed[si] {
						continue
					}
					if storeMatchesReceipt(se, ev) {
						archivedStoreRowUsed[si] = true
						matchedStore = true
						break
					}
				}
				if matchedStore {
					continue
				}
			}
			if shutdownSupersededByReceipts(ev) {
				if ev.CostSource != parser.CopilotReportedCostSource || ev.Cost == nil {
					continue
				}
				ev.InputTokens = 0
				ev.OutputTokens = 0
				ev.CacheCreationInputTokens = 0
				ev.CacheReadInputTokens = 0
				ev.ReasoningTokens = 0
			}
			isReportedCost := ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil
			vk := makeCopilotUsageValKey(ev)
			if ev.Source == "usage-record" {
				if evID := ingest.CopilotReceiptEventID(ev.DedupKey); evID != "" {
					if archivedReceiptIDs[evID] {
						continue
					}
					if archivedValsNoID[vk] > 0 {
						archivedValsNoID[vk]--
						if archivedVals[vk] > 0 {
							archivedVals[vk]--
						}
						archivedReceiptIDs[evID] = true
						continue
					}
					archivedReceiptIDs[evID] = true
				} else if archivedVals[vk] > 0 {
					archivedVals[vk]--
					continue
				}
			} else if archivedVals[vk] > 0 {
				archivedVals[vk]--
				continue
			}
			if ev.Source == "shutdown" && copilotEventHasTokens(ev) {
				sk := makeShutdownTokenKey(ev)
				if idxs := archivedShutdowns[sk]; len(idxs) > 0 {
					idx := idxs[0]
					archivedShutdowns[sk] = idxs[1:]
					// Match shutdown rows independently of cost allocation so
					// resumption settlement updates in place rather than
					// appending a duplicate token row.
					if ev.CostSource == "copilot-settled" && ev.Cost != nil && kept[idx].CostSource == "" {
						c := *ev.Cost
						kept[idx].Cost = &c
						kept[idx].CostStatus = ev.CostStatus
						kept[idx].CostSource = ev.CostSource
						usageChanged = true
					}
					continue
				}
			}
			if isReportedCost {
				if latestArchivedReportedAt != "" && ev.OccurredAt != "" &&
					ingest.SessionTimeAfter(&latestArchivedReportedAt, &ev.OccurredAt) {
					continue
				}
				// Match copilot.go: an unchanged model-less shutdown on quit
				// after a model-backed shutdown with the exact same total does
				// not replace the model-backed charge.
				if !copilotEventHasTokens(ev) && archivedReportedHasModels && ev.Cost.Microdollars == archivedReportedMicros {
					continue
				}
				if !isSubagent {
					if parsedSess.HasCopilotShutdownRawCost {
						ok, adjErr := adjustRootReportedCost(&ev, parsedSess.CopilotShutdownRawCostMicros, true)
						if adjErr != nil {
							return false, nil, nil, false, adjErr
						}
						if !ok {
							continue
						}
					}
				} else if totalNano := copilotKeptChildNanoUpTo(kept, ev.OccurredAt); totalNano > 0 {
					// Include both archived pre-shutdown nanoAIU and newly
					// accepted head receipts so total matches root's deduction.
					sumCost := money.Money{Microdollars: copilotNanoAIUToMicros(totalNano)}
					ev.Cost = &sumCost
				} else if archivedReportedMicros > 0 {
					// Add only the delta from newly accepted child receipts so
					// overlapping receipts present in both archive and head are
					// never charged twice.
					if len(newAcceptedReceipts) == 0 {
						continue
					}
					deltaMicros := ev.Cost.Microdollars
					if len(parsedSess.CopilotChildRequestCosts) > 0 {
						deltaMicros = copilotNanoAIUToMicros(newChildNanoAIU)
					}
					sumCost := money.Money{Microdollars: archivedReportedMicros + deltaMicros}
					ev.Cost = &sumCost
				} else if archNano := archivedChildUnchargedNanoUpTo(ev.OccurredAt); archNano > 0 {
					sumCost := money.Money{Microdollars: copilotNanoAIUToMicros(archNano + newChildNanoAIU)}
					ev.Cost = &sumCost
				}
			}
			ev.SessionID = s.ID
			allocKey(&ev)
			if isReportedCost {
				clearReportedCost(!hasAnyReceipts)
				if ev.OccurredAt != "" {
					if latestArchivedReportedAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestArchivedReportedAt) {
						latestArchivedReportedAt = ev.OccurredAt
					}
					if latestNewReportedAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestNewReportedAt) {
						latestNewReportedAt = ev.OccurredAt
					}
				}
				archivedReportedMicros = ev.Cost.Microdollars
				archivedReportedHasModels = copilotEventHasTokens(ev)
			} else if ev.Source == "usage-record" {
				newChildNanoAIU += reqNano
				newAcceptedReceipts = append(newAcceptedReceipts, ev)
				if ev.OccurredAt != "" && (latestNewUsageRecordAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestNewUsageRecordAt)) {
					latestNewUsageRecordAt = ev.OccurredAt
				}
			}
			if ev.Source == "shutdown" && copilotEventHasTokens(ev) {
				newAcceptedModelShutdowns = append(newAcceptedModelShutdowns, ev)
				if ev.CostSource == "copilot-settled" && ev.Cost != nil {
					hasIncomingSettledShutdown = true
					if ev.OccurredAt != "" && (latestResumedChargeAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestResumedChargeAt)) {
						latestResumedChargeAt = ev.OccurredAt
					}
				}
			}
			kept = append(kept, ev)
			usageChanged = true
		}

		if (supersededArchivedShutdown || removedParentMovedToChild) && len(archivedStoreRows) == 0 {
			if recomputeCopilotCoverageAfterSupersededShutdown(prepared.Messages, covered, kept, hasPromptBetween) {
				usageChanged = true
			}
		} else if pairTruncatedCopilotReceipts(prepared.Messages, fromPrior, covered, archivedEvents, newAcceptedReceipts, hasPromptBetween) {
			usageChanged = true
		}

		if len(archivedStoreRows) > 0 && maxArchStoreAt != "" {
			if coverCopilotRepliesUpTo(prepared.Messages, covered, maxArchStoreAt, false) {
				usageChanged = true
			}
		}

		// Retained model-backed shutdowns cover replies at or before them on
		// both the parent (including older replies recovered from restored
		// segments) and any already-archived subagents. Using all retained
		// shutdowns honors receipt precedence (superseded shutdowns have zero
		// tokens) and makes descendant cleanup replayable after interruption.
		var maxShutdownAt string
		hasRetainedModelShutdown := false
		for _, sh := range kept {
			if sh.Source != "shutdown" || !copilotEventHasTokens(sh) {
				continue
			}
			hasRetainedModelShutdown = true
			if sh.OccurredAt != "" && (maxShutdownAt == "" || ingest.SessionTimeAfter(&sh.OccurredAt, &maxShutdownAt)) {
				maxShutdownAt = sh.OccurredAt
			}
			if coverCopilotRepliesUpTo(prepared.Messages, covered, sh.OccurredAt, true) {
				usageChanged = true
			}
		}
		if isSubagent && len(archivedStoreRows) == 0 && !hasAnyReceipts {
			if rootID, _, ok := strings.Cut(s.ID, ":subagent:"); ok && rootID != "" {
				maxParentShAt, hasParentSh, shErr := w.archivedCopilotMaxModelShutdownAt(ctx, rootID)
				if shErr != nil {
					return false, nil, nil, false, shErr
				}
				if hasParentSh && coverCopilotRepliesUpTo(prepared.Messages, covered, maxParentShAt, true) {
					usageChanged = true
				}
			}
		}
		if !isSubagent && (hasRetainedModelShutdown || prevHasModelShutdown) {
			pendingCovers = append(pendingCovers, pendingCopilotShutdownCover{
				parentID:         s.ID,
				maxShutdownAt:    maxShutdownAt,
				hasModelShutdown: hasRetainedModelShutdown,
			})
		}
		if hasArchivedReceipts || hasIncomingReceipts || hasRemainder {
			recomputeOutputRemainder()
		}
	}

	// Resumption handling after an authoritative cumulative copilot-reported
	// shutdown charge, matching copilot.go:
	// - Receipt-backed sessions clear the shutdown charge ONLY when a new
	//   usage-record receipt arrives (or a session-store row in a session with
	//   delegated agents) strictly after latestArchivedReportedAt.
	// - Receipt-free model-backed shutdown sessions settle covered shutdown
	//   windows ONLY when the latest authoritative charge carries its own
	//   usable model breakdown, preserving each charge's window boundaries
	//   and cumulative amount (including downward corrections and incoming
	//   settled shutdowns after pruned predecessors).
	if hasAnyReceipts {
		if latestArchivedReportedAt != "" &&
			(latestNewReportedAt == "" || !ingest.SessionTimeAfter(&latestNewReportedAt, &latestArchivedReportedAt)) {
			effectiveNewReceiptAt := latestNewUsageRecordAt
			if !isSubagent && latestChildReceiptAt != "" &&
				(effectiveNewReceiptAt == "" || ingest.SessionTimeAfter(&latestChildReceiptAt, &effectiveNewReceiptAt)) {
				effectiveNewReceiptAt = latestChildReceiptAt
			}
			if latestNewStoreAt != "" {
				hasDelegated := isSubagent || hasChildReceipts || len(parsedSess.CopilotChildRequestCosts) > 0
				if !hasDelegated && !isSubagent {
					subs, subErr := loadSubagents()
					if subErr != nil {
						return false, nil, nil, false, subErr
					}
					hasDelegated = len(subs) > 0
				}
				if hasDelegated && (effectiveNewReceiptAt == "" || ingest.SessionTimeAfter(&latestNewStoreAt, &effectiveNewReceiptAt)) {
					effectiveNewReceiptAt = latestNewStoreAt
				}
			}
			if effectiveNewReceiptAt != "" && ingest.SessionTimeAfter(&effectiveNewReceiptAt, &latestArchivedReportedAt) {
				if clearReportedCost(false) {
					usageChanged = true
				}
			}
		}
	} else if hasIncomingSettledShutdown && (latestArchivedReportedAt != "" || hasPriorModelShutdown) {
		clearReportedCost(false)
		if settleCopilotResumedShutdowns(kept, latestResumedChargeAt, true) {
			usageChanged = true
		}
	} else if latestArchivedReportedAt != "" &&
		(latestNewReportedAt == "" || !ingest.SessionTimeAfter(&latestNewReportedAt, &latestArchivedReportedAt)) {
		resumedAfterReported := false
		for _, m := range prepared.Messages {
			if m.Role == "assistant" && m.OutputTokens > 0 && m.Timestamp != "" &&
				ingest.SessionTimeAfter(&m.Timestamp, &latestArchivedReportedAt) {
				resumedAfterReported = true
				break
			}
		}
		if !resumedAfterReported {
			for _, sh := range newAcceptedModelShutdowns {
				if sh.OccurredAt != "" && ingest.SessionTimeAfter(&sh.OccurredAt, &latestArchivedReportedAt) {
					resumedAfterReported = true
					break
				}
			}
		}
		if resumedAfterReported {
			if settleCopilotResumedShutdowns(kept, latestArchivedReportedAt, false) {
				usageChanged = true
			}
		}
	}

	// When a root retains an archived copilot-reported shutdown whose segment
	// was pruned and an earlier child receipt or corrected store row arrives,
	// reconcile the archived shutdown's gross bill against archived+parsed
	// pre-shutdown child charges so neither parent nor child is double-charged.
	if !isSubagent && !parsedSess.HasCopilotShutdownRawCost {
		for i := range kept {
			ev := &kept[i]
			if ev.Source != "shutdown" || ev.CostSource != parser.CopilotReportedCostSource || ev.Cost == nil {
				continue
			}
			grossRawMicros, hasRaw := parseCopilotDedupRawCost(ev.DedupKey)
			if !hasRaw {
				grossRawMicros = ev.Cost.Microdollars
				subagents, subErr := loadSubagents()
				if subErr != nil {
					return false, nil, nil, false, subErr
				}
				for _, child := range subagents {
					childEvents, evErr := w.archivedUsageEvents(ctx, child.ID)
					if evErr != nil {
						return false, nil, nil, false, evErr
					}
					for _, ce := range childEvents {
						if ce.CostSource == parser.CopilotReportedCostSource && ce.Cost != nil {
							grossRawMicros += ce.Cost.Microdollars
						}
					}
				}
			}
			prevMicros := ev.Cost.Microdollars
			prevKey := ev.DedupKey
			ok, adjErr := adjustRootReportedCost(ev, grossRawMicros, false)
			if adjErr != nil {
				return false, nil, nil, false, adjErr
			}
			if !ok || ev.Cost == nil || ev.Cost.Microdollars != prevMicros || ev.DedupKey != prevKey {
				usageChanged = true
			}
		}
	}

	usageChanged, needsChildCleanup, err := w.finalizeTruncatedCopilotUsage(
		ctx, prepared, prior, archivedEvents, kept, covered, unknownExcess,
		usageChanged, hasAnyReceipts, hasChildReceipts, isSubagent,
		len(parsedSess.CopilotChildRequestCosts) > 0,
		supersededArchivedShutdown || removedParentMovedToChild,
		pendingCovers, loadSubagents,
	)
	if err != nil {
		return false, nil, nil, false, err
	}
	return usageChanged, pendingCovers, pendingChildCosts, needsChildCleanup, nil
}

func (w *Writer) finalizeTruncatedCopilotUsage(
	ctx context.Context,
	prepared *ingest.PreparedSession,
	prior *db.Session,
	archivedEvents, kept []db.UsageEvent,
	covered []bool,
	unknownExcess int,
	usageChanged bool,
	hasAnyReceipts, hasChildReceipts, isSubagent, hasParsedChildReqs, clearedArchivedTotal bool,
	pendingCovers []pendingCopilotShutdownCover,
	loadSubagents func() ([]db.Session, error),
) (bool, bool, error) {
	s := &prepared.Session
	keptOutput := 0
	hasBilledKept := false
	maxPeakContext := prior.PeakContextTokens
	hasPeakContext := prior.HasPeakContextTokens
	for _, ev := range kept {
		keptOutput += ev.OutputTokens
		if ev.Source != "shutdown" || copilotEventHasTokens(ev) {
			hasBilledKept = true
		}
		if ev.Source != "shutdown" {
			ctxTokens := ev.InputTokens + ev.CacheCreationInputTokens + ev.CacheReadInputTokens
			if ctxTokens > 0 {
				maxPeakContext = max(maxPeakContext, ctxTokens)
				hasPeakContext = true
			}
		}
	}

	uncoveredMsgOutput := 0
	observedMsgOutput := 0
	for i := range prepared.Messages {
		m := &prepared.Messages[i]
		if m.Role != "assistant" || m.OutputTokens <= 0 {
			continue
		}
		observedMsgOutput += m.OutputTokens
		if !covered[i] {
			uncoveredMsgOutput += m.OutputTokens
			if m.Model != "" && len(m.TokenUsage) == 0 {
				m.TokenUsage = jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, m.OutputTokens))
				usageChanged = true
			}
		}
	}

	if !copilotUsageEventsEqual(archivedEvents, kept) {
		usageChanged = true
	}
	prepared.UsageEvents = kept
	totalOut := keptOutput + uncoveredMsgOutput + unknownExcess
	if !hasAnyReceipts && !hasChildReceipts && !isSubagent && !hasParsedChildReqs {
		subagents, subErr := loadSubagents()
		if subErr != nil {
			return false, false, subErr
		}
		if len(subagents) == 0 && observedMsgOutput > totalOut {
			totalOut = observedMsgOutput
		}
	}
	switch {
	case hasBilledKept:
		s.TotalOutputTokens = totalOut
		s.HasTotalOutputTokens = totalOut > 0 || prior.HasTotalOutputTokens
	case uncoveredMsgOutput > 0 || observedMsgOutput > 0:
		s.TotalOutputTokens = totalOut
		s.HasTotalOutputTokens = true
	case clearedArchivedTotal:
		s.TotalOutputTokens = 0
		s.HasTotalOutputTokens = false
	default:
		s.TotalOutputTokens = prior.TotalOutputTokens
		s.HasTotalOutputTokens = prior.HasTotalOutputTokens
	}
	s.PeakContextTokens = max(maxPeakContext, s.PeakContextTokens)
	s.HasPeakContextTokens = hasPeakContext || s.HasPeakContextTokens
	if s.TotalOutputTokens != prior.TotalOutputTokens ||
		s.HasTotalOutputTokens != prior.HasTotalOutputTokens ||
		s.PeakContextTokens != prior.PeakContextTokens {
		usageChanged = true
	}

	needsChildCleanup := false
	if !isSubagent && len(pendingCovers) > 0 {
		lastCover := pendingCovers[len(pendingCovers)-1]
		var checkErr error
		needsChildCleanup, checkErr = w.anyCopilotChildNeedsCoverageSync(ctx, s.ID, lastCover.hasModelShutdown, lastCover.maxShutdownAt)
		if checkErr != nil {
			return false, false, checkErr
		}
	}
	return usageChanged, needsChildCleanup, nil
}

func coverCopilotRepliesUpTo(msgs []db.Message, covered []bool, maxAt string, skipAlreadyCovered bool) bool {
	changed := false
	for i := range msgs {
		if skipAlreadyCovered && covered[i] {
			continue
		}
		m := &msgs[i]
		if m.Role != "assistant" || m.OutputTokens <= 0 {
			continue
		}
		if maxAt == "" || m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &maxAt) {
			covered[i] = true
			if len(m.TokenUsage) > 0 {
				m.TokenUsage = nil
				changed = true
			}
		}
	}
	return changed
}

func recomputeCopilotOutputRemainder(
	sessionID string,
	kept []db.UsageEvent,
	msgs []db.Message,
	covered []bool,
	allocKey func(*db.UsageEvent),
) ([]db.UsageEvent, int) {
	filtered := kept[:0]
	for _, ev := range kept {
		if ev.Source == "transcript-output-remainder" {
			continue
		}
		filtered = append(filtered, ev)
	}
	kept = filtered

	billedOutput := make(map[string]int)
	for _, ev := range kept {
		billedOutput[ev.Model] += ev.OutputTokens
	}
	type observedModel struct {
		tokens int
		at     string
	}
	observed := make(map[string]observedModel)
	unknownObs := 0
	for i, m := range msgs {
		if m.Role != "assistant" || m.OutputTokens <= 0 || !covered[i] {
			continue
		}
		if m.Model == "" {
			unknownObs += m.OutputTokens
			continue
		}
		v := observed[m.Model]
		v.tokens += m.OutputTokens
		if m.Timestamp != "" && (v.at == "" || ingest.SessionTimeAfter(&m.Timestamp, &v.at)) {
			v.at = m.Timestamp
		}
		observed[m.Model] = v
	}
	models := make([]string, 0, len(observed))
	for model := range observed {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		v := observed[model]
		if extra := v.tokens - billedOutput[model]; extra > 0 {
			rem := db.UsageEvent{
				SessionID:    sessionID,
				Source:       "transcript-output-remainder",
				Model:        model,
				OutputTokens: extra,
				OccurredAt:   v.at,
				DedupKey:     fmt.Sprintf("remainder:%s:%s", sessionID, model),
			}
			allocKey(&rem)
			kept = append(kept, rem)
		}
		billedOutput[model] = max(billedOutput[model]-v.tokens, 0)
	}
	for _, tokens := range billedOutput {
		unknownObs -= tokens
	}
	return kept, max(unknownObs, 0)
}

func copilotKeptChildNanoUpTo(kept []db.UsageEvent, at string) int64 {
	var sum int64
	for _, ev := range kept {
		if ev.Source != "usage-record" && ev.Source != "session-store" {
			continue
		}
		if at != "" && ev.OccurredAt != "" && ingest.SessionTimeAfter(&ev.OccurredAt, &at) {
			continue
		}
		sum += parseCopilotDedupNano(ev.DedupKey)
	}
	return sum
}

func recomputeCopilotCoverageAfterSupersededShutdown(
	msgs []db.Message,
	covered []bool,
	kept []db.UsageEvent,
	hasPromptBetween func(string, string) bool,
) bool {
	clear(covered)
	var receipts []db.UsageEvent
	for _, ev := range kept {
		if ev.Source == "usage-record" {
			receipts = append(receipts, ev)
		}
	}
	sort.SliceStable(receipts, func(i, j int) bool {
		return ingest.SessionTimeAfter(&receipts[j].OccurredAt, &receipts[i].OccurredAt)
	})
	changed := false
	for ri, r := range receipts {
		var nextReceiptAt string
		if ri+1 < len(receipts) {
			nextReceiptAt = receipts[ri+1].OccurredAt
		}
		paired := false
		for i := range msgs {
			if covered[i] {
				continue
			}
			m := &msgs[i]
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if r.OccurredAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&r.OccurredAt, &m.Timestamp) {
				continue
			}
			if nextReceiptAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&m.Timestamp, &nextReceiptAt) {
				break
			}
			if hasPromptBetween(r.OccurredAt, m.Timestamp) {
				break
			}
			covered[i] = true
			if len(m.TokenUsage) > 0 {
				m.TokenUsage = nil
				changed = true
			}
			paired = true
			break
		}
		if paired {
			continue
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			if covered[i] {
				continue
			}
			m := &msgs[i]
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if r.OccurredAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&m.Timestamp, &r.OccurredAt) {
				continue
			}
			if hasPromptBetween(m.Timestamp, r.OccurredAt) {
				break
			}
			covered[i] = true
			if len(m.TokenUsage) > 0 {
				m.TokenUsage = nil
				changed = true
			}
			break
		}
	}
	return changed
}

// settleCopilotResumedShutdowns settles cumulative model-backed shutdown
// windows in place when a receipt-free Copilot session resumes after an
// authoritative copilot-reported shutdown charge or receives a cumulative
// settled shutdown after pruned predecessors.
func settleCopilotResumedShutdowns(kept []db.UsageEvent, settleUpTo string, allowSettledLatest bool) bool {
	latestChargeIdx := -1
	for i, ev := range kept {
		if settleUpTo != "" && ev.OccurredAt != "" && ingest.SessionTimeAfter(&ev.OccurredAt, &settleUpTo) {
			continue
		}
		if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
			latestChargeIdx = i
			continue
		}
		if allowSettledLatest && ev.Source == "shutdown" && ev.CostSource == "copilot-settled" && ev.Cost != nil {
			if _, _, hasTag := parseCopilotDedupCharge(ev.DedupKey); hasTag {
				latestChargeIdx = i
			}
		}
	}
	// Require the latest authoritative charge to have its own model breakdown
	// before settling; a model-less session-wide charge stays session-wide.
	if latestChargeIdx < 0 || !copilotEventHasTokens(kept[latestChargeIdx]) {
		return false
	}
	shIdxs := make([]int, 0)
	for i, ev := range kept {
		if ev.Source == "shutdown" && copilotEventHasTokens(ev) &&
			(settleUpTo == "" || ev.OccurredAt == "" || !ingest.SessionTimeAfter(&ev.OccurredAt, &settleUpTo)) {
			shIdxs = append(shIdxs, i)
		}
	}
	if len(shIdxs) == 0 {
		return false
	}
	sort.SliceStable(shIdxs, func(i, j int) bool {
		ti, tj := kept[shIdxs[i]].OccurredAt, kept[shIdxs[j]].OccurredAt
		if ti == tj {
			return false
		}
		if ti == "" {
			return true
		}
		if tj == "" {
			return false
		}
		return ingest.SessionTimeAfter(&tj, &ti)
	})
	type chargeWindow struct {
		end        int
		occurredAt string
		total      money.Money
	}
	var windows []chargeWindow
	appendWindow := func(endPos int, occurredAt string, total money.Money) {
		if len(windows) > 0 {
			last := &windows[len(windows)-1]
			if last.occurredAt == occurredAt && last.total.Microdollars == total.Microdollars {
				if endPos > last.end {
					last.end = endPos
				}
				return
			}
			if last.end >= endPos {
				return
			}
		}
		windows = append(windows, chargeWindow{end: endPos, occurredAt: occurredAt, total: total})
	}
	for pos, idx := range shIdxs {
		ev := kept[idx]
		var winTotal money.Money
		hasWin := false
		if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
			winTotal = *ev.Cost
			hasWin = true
		} else if micros, _, hasTag := parseCopilotDedupCharge(ev.DedupKey); hasTag {
			winTotal = money.Money{Microdollars: micros}
			hasWin = true
		}
		if !hasWin {
			continue
		}
		endPos := pos + 1
		for endPos < len(shIdxs) && kept[shIdxs[endPos]].OccurredAt == ev.OccurredAt {
			nextEv := kept[shIdxs[endPos]]
			if nextEv.CostSource == parser.CopilotReportedCostSource && nextEv.Cost != nil &&
				nextEv.Cost.Microdollars != winTotal.Microdollars {
				break
			}
			if nextMicros, _, nextTag := parseCopilotDedupCharge(nextEv.DedupKey); nextTag && nextMicros != winTotal.Microdollars {
				break
			}
			endPos++
		}
		if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
			lastIdx := shIdxs[endPos-1]
			kept[lastIdx].DedupKey = stampCopilotDedupCharge(kept[lastIdx].DedupKey, ev.Cost.Microdollars, true)
		}
		appendWindow(endPos, ev.OccurredAt, winTotal)
	}
	if len(windows) == 0 {
		return false
	}
	if windows[len(windows)-1].end < len(shIdxs) {
		windows[len(windows)-1].end = len(shIdxs)
	}
	for wi := range slices.Backward(windows) {
		var prevTotal money.Money
		prevEnd := 0
		if wi > 0 {
			prevEnd = windows[wi-1].end
			windows[wi-1].total.Microdollars = min(windows[wi-1].total.Microdollars, windows[wi].total.Microdollars)
			prevTotal = windows[wi-1].total
		}
		windowIdxs := shIdxs[prevEnd:windows[wi].end]
		if len(windowIdxs) == 0 {
			continue
		}
		rows := make([]parser.ParsedUsageEvent, len(windowIdxs))
		for k, idx := range windowIdxs {
			ev := kept[idx]
			rows[k] = parser.ParsedUsageEvent{
				Source:                   ev.Source,
				Model:                    ev.Model,
				InputTokens:              ev.InputTokens,
				OutputTokens:             ev.OutputTokens,
				CacheCreationInputTokens: ev.CacheCreationInputTokens,
				CacheReadInputTokens:     ev.CacheReadInputTokens,
				ReasoningTokens:          ev.ReasoningTokens,
			}
		}
		delta := money.MustSub(windows[wi].total, prevTotal)
		costs := copilot.SettleShutdownCost(rows, delta)
		for k, idx := range windowIdxs {
			c := costs[k]
			kept[idx].Cost = &c
			kept[idx].CostStatus = "exact"
			kept[idx].CostSource = "copilot-settled"
		}
	}
	return true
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
		(agent == parser.AgentCopilot && (candidate.Parsed.Session.IsTruncated || candidate.Parsed.Session.HasRotatedJournal)) {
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
			if agent == parser.AgentCopilot {
				prior.LoadUsageEvents = func(ctx context.Context) ([]db.UsageEvent, error) {
					return w.archivedUsageEvents(ctx, candidate.Session.ID)
				}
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

// pairTruncatedCopilotReceipts pairs archived and newly accepted usage-record
// receipts 1-to-1 with assistant replies across a truncated Copilot journal
// boundary, updating covered and clearing fallback TokenUsage on covered replies.
func pairTruncatedCopilotReceipts(
	msgs []db.Message,
	fromPrior, covered []bool,
	archivedEvents, newAcceptedReceipts []db.UsageEvent,
	hasPromptBetween func(string, string) bool,
) bool {
	usageChanged := false
	var archReceipts []db.UsageEvent
	for _, ev := range archivedEvents {
		if ev.Source == "usage-record" {
			archReceipts = append(archReceipts, ev)
		}
	}
	sort.SliceStable(archReceipts, func(i, j int) bool {
		return ingest.SessionTimeAfter(&archReceipts[j].OccurredAt, &archReceipts[i].OccurredAt)
	})
	archReplyUsed := make([]bool, len(msgs))
	var outstandingArchReceipts []db.UsageEvent
	for ri, r := range archReceipts {
		var nextReceiptAt string
		if ri+1 < len(archReceipts) {
			nextReceiptAt = archReceipts[ri+1].OccurredAt
		}
		paired := false
		// First look for a covered archived reply at or after r (receipt-before-reply
		// or same timestamp) before any intervening user prompt or next receipt.
		for i, m := range msgs {
			if !fromPrior[i] || archReplyUsed[i] || !covered[i] {
				continue
			}
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if r.OccurredAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&r.OccurredAt, &m.Timestamp) {
				continue
			}
			if nextReceiptAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&m.Timestamp, &nextReceiptAt) {
				break
			}
			if hasPromptBetween(r.OccurredAt, m.Timestamp) {
				break
			}
			archReplyUsed[i] = true
			paired = true
			break
		}
		if !paired {
			// Otherwise look for a covered archived reply immediately before r
			// (reply-before-receipt in the same turn).
			for i := len(msgs) - 1; i >= 0; i-- {
				if !fromPrior[i] || archReplyUsed[i] || !covered[i] {
					continue
				}
				m := msgs[i]
				if m.Role != "assistant" || m.OutputTokens <= 0 {
					continue
				}
				if r.OccurredAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&m.Timestamp, &r.OccurredAt) {
					continue
				}
				if hasPromptBetween(m.Timestamp, r.OccurredAt) {
					break
				}
				archReplyUsed[i] = true
				paired = true
				break
			}
		}
		if !paired {
			outstandingArchReceipts = append(outstandingArchReceipts, r)
		}
	}

	// Track which covered newly-inserted replies already belong to newly
	// accepted receipts so a new receipt with its own reply never also
	// absorbs an earlier uncovered archived reply.
	sort.SliceStable(newAcceptedReceipts, func(i, j int) bool {
		return ingest.SessionTimeAfter(&newAcceptedReceipts[j].OccurredAt, &newAcceptedReceipts[i].OccurredAt)
	})
	newCoveredUsed := make([]bool, len(msgs))
	for ri, r := range newAcceptedReceipts {
		var nextReceiptAt string
		if ri+1 < len(newAcceptedReceipts) {
			nextReceiptAt = newAcceptedReceipts[ri+1].OccurredAt
		}
		pairedInNew := false
		for i, m := range msgs {
			if fromPrior[i] || newCoveredUsed[i] || !covered[i] {
				continue
			}
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if hasPromptBetween(r.OccurredAt, m.Timestamp) {
				continue
			}
			newCoveredUsed[i] = true
			pairedInNew = true
			break
		}
		if pairedInNew {
			continue
		}
		// Receipt arriving or restored with no newly-inserted reply: first
		// look forward for the earliest uncovered archived reply at or
		// after r in the same turn (receipt-before-reply, e.g. restored
		// intermediate segment), then backward for the latest uncovered
		// archived reply at or before r (reply-before-receipt).
		pairedArchived := false
		for i := range msgs {
			if !fromPrior[i] || covered[i] {
				continue
			}
			m := &msgs[i]
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if r.OccurredAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&r.OccurredAt, &m.Timestamp) {
				continue
			}
			if nextReceiptAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&m.Timestamp, &nextReceiptAt) {
				break
			}
			if hasPromptBetween(r.OccurredAt, m.Timestamp) {
				break
			}
			covered[i] = true
			if len(m.TokenUsage) > 0 {
				m.TokenUsage = nil
				usageChanged = true
			}
			pairedArchived = true
			break
		}
		if pairedArchived {
			continue
		}
		for i := len(msgs) - 1; i >= 0; i-- {
			if !fromPrior[i] || covered[i] {
				continue
			}
			m := &msgs[i]
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if r.OccurredAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&m.Timestamp, &r.OccurredAt) {
				continue
			}
			if hasPromptBetween(m.Timestamp, r.OccurredAt) {
				break
			}
			covered[i] = true
			if len(m.TokenUsage) > 0 {
				m.TokenUsage = nil
				usageChanged = true
			}
			break
		}
	}

	// Pair each outstanding archived receipt 1-to-1 with the first uncovered
	// newly-inserted assistant reply in the same turn, clearing its fallback TokenUsage.
	for _, r := range outstandingArchReceipts {
		for i := range msgs {
			if fromPrior[i] || covered[i] {
				continue
			}
			m := &msgs[i]
			if m.Role != "assistant" || m.OutputTokens <= 0 {
				continue
			}
			if r.OccurredAt != "" && m.Timestamp != "" && ingest.SessionTimeAfter(&r.OccurredAt, &m.Timestamp) {
				continue
			}
			if hasPromptBetween(r.OccurredAt, m.Timestamp) {
				break
			}
			covered[i] = true
			if len(m.TokenUsage) > 0 {
				m.TokenUsage = nil
				usageChanged = true
			}
			break
		}
	}
	return usageChanged
}

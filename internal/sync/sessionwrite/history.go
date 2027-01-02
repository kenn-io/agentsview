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

func truncatedCopilotActivityTime(sess parser.ParsedSession) time.Time {
	if !sess.EndedAt.IsZero() {
		return sess.EndedAt
	}
	return sess.StartedAt
}

type pendingToolCallSubagentLink struct {
	sessionID         string
	toolUseID         string
	subagentSessionID string
}

type pendingCopilotShutdownCover struct {
	parentID      string
	maxShutdownAt string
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

func (w *Writer) coverArchivedCopilotChildrenAtShutdown(ctx context.Context, parentID, maxShutdownAt string) error {
	if err := applyCopilotShutdownCoverToChildren(ctx, w.DB, parentID, maxShutdownAt); err != nil {
		return err
	}
	if w.ArchiveStore != nil {
		// Orphaned archived children have not yet been copied into w.DB during
		// ResyncAll; replay after CopyOrphanedSessions completes.
		w.toolCallSubagentLinkMu.Lock()
		w.pendingCopilotShutdownCovers = append(w.pendingCopilotShutdownCovers, pendingCopilotShutdownCover{
			parentID:      parentID,
			maxShutdownAt: maxShutdownAt,
		})
		w.toolCallSubagentLinkMu.Unlock()
	}
	return nil
}

func applyCopilotShutdownCoverToChildren(ctx context.Context, targetDB *archivedb.DB, parentID, maxShutdownAt string) error {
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
			if seen[child.ID] {
				continue
			}
			seen[child.ID] = true
			if _, err := targetDB.ClearCopilotFallbackUsageUpTo(ctx, child.ID, maxShutdownAt); err != nil {
				return err
			}
			queue = append(queue, child.ID)
		}
	}
	return nil
}

// FlushPendingCopilotPostOrphanWork replays deferred Copilot subagent launch
// links and late inclusive shutdown coverage updates onto targetDB once
// ResyncAll has copied orphaned archived sessions into it.
func (w *Writer) FlushPendingCopilotPostOrphanWork(ctx context.Context, targetDB *archivedb.DB) (int, error) {
	w.toolCallSubagentLinkMu.Lock()
	links := w.pendingToolCallSubagentLinks
	w.pendingToolCallSubagentLinks = nil
	covers := w.pendingCopilotShutdownCovers
	w.pendingCopilotShutdownCovers = nil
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
	for _, cover := range covers {
		if err := applyCopilotShutdownCoverToChildren(ctx, targetDB, cover.parentID, cover.maxShutdownAt); err != nil {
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
			if seen[child.ID] {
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
	if launchCallID == "" {
		return nil, nil
	}
	rootID, _, ok := strings.Cut(sess.ID, ":subagent:")
	if !ok || rootID == "" {
		return nil, nil
	}
	store := w.historyStore()
	candidates := []string{rootID}
	children, err := w.collectArchivedCopilotSubagents(ctx, rootID)
	if err != nil {
		return nil, err
	}
	for _, child := range children {
		if child.ID != sess.ID {
			candidates = append(candidates, child.ID)
		}
	}
	for _, ownerID := range candidates {
		msgs, err := store.GetAllMessages(ctx, ownerID)
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			for _, tc := range m.ToolCalls {
				if tc.ToolUseID == launchCallID {
					parent := ownerID
					sess.ParentSessionID = &parent
					sess.RelationshipType = string(parser.RelSubagent)
					return &pendingToolCallSubagentLink{
						sessionID:         ownerID,
						toolUseID:         launchCallID,
						subagentSessionID: sess.ID,
					}, nil
				}
			}
		}
	}
	return nil, nil
}

func truncatedCopilotHasArchivedData(stored *db.Session) bool {
	return stored != nil && (stored.MessageCount > 0 || stored.NextOrdinal > 0 || stored.TotalOutputTokens > 0)
}

// ShouldPreserveTruncatedCopilotResults decides once before any writes how
// each parsed session from one incomplete rotated Copilot transcript interacts
// with archived history:
//   - If no member is archived yet (first import), or if every archived member
//     has DataVersion == 0 (an interrupted multi-session first import that
//     stopped before atomicDAG promotion), unwritten members get
//     TruncatedCopilotAllow so retries finish all children.
//   - If an established archive exists (any archived member has DataVersion > 0),
//     archived members get TruncatedCopilotUnset so
//     reconcileTruncatedCopilotHistory preserves their history and appends new
//     turns; unarchived subagents are allowed when their latest activity is
//     strictly after the archived group watermark, and preserved otherwise.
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
	anyEstablished := false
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
		if stored != nil && truncatedCopilotHasArchivedData(stored) {
			archivedMember[i] = true
			anyArchived = true
			if stored.DataVersion > 0 {
				anyEstablished = true
			}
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
		if !anyEstablished {
			policies[i] = TruncatedCopilotAllow
			continue
		}
		if activityAt := truncatedCopilotActivityTime(pr.Session); !activityAt.IsZero() && watermark != nil {
			activity := activityAt.UTC().Format(time.RFC3339Nano)
			if ingest.SessionTimeAfter(&activity, watermark) {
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
		anyEstablished := false
		var watermark *string
		for k, idx := range idxs {
			id := ApplyIDPrefixToID(w.IDPrefix, batch[idx].Sess.ID)
			stored, err := store.GetSessionFull(ctx, id)
			if err != nil {
				return err
			}
			if stored != nil && truncatedCopilotHasArchivedData(stored) {
				archived[k] = true
				anyArchived = true
				if stored.DataVersion > 0 {
					anyEstablished = true
				}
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
			if !anyEstablished {
				batch[idx].TruncatedCopilot = TruncatedCopilotAllow
				continue
			}
			if activityAt := truncatedCopilotActivityTime(batch[idx].Sess); !activityAt.IsZero() && watermark != nil {
				activity := activityAt.UTC().Format(time.RFC3339Nano)
				if ingest.SessionTimeAfter(&activity, watermark) {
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
) (bool, []pendingCopilotShutdownCover, error) {
	s := &prepared.Session
	prior, err := w.historyStore().GetSessionFull(ctx, s.ID)
	if err != nil || prior == nil {
		return false, nil, err
	}
	archivedEvents, err := w.archivedUsageEvents(ctx, s.ID)
	if err != nil {
		return false, nil, err
	}
	priorStart := history.TruncatedCopilotPriorStart
	if priorStart == nil {
		priorStart = prior.StartedAt
	}
	priorEnd := history.TruncatedCopilotPriorEnd
	if priorEnd == nil {
		priorEnd = prior.EndedAt
	}
	isSubagent := strings.Contains(s.ID, ":subagent:")

	prefixCount := min(max(history.TruncatedCopilotPrefixCount, 0), len(prepared.Messages))
	tailStart := min(max(history.TruncatedCopilotTailStart, prefixCount), len(prepared.Messages))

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
	// archived rows and parser output on newly added prefix/tail rows.
	archivedEventOutput := 0
	for _, ev := range archivedEvents {
		archivedEventOutput += ev.OutputTokens
	}
	archivedKnownUncovered := 0
	for i := prefixCount; i < tailStart; i++ {
		m := prepared.Messages[i]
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
	for i := tailStart - 1; i >= prefixCount; i-- {
		m := prepared.Messages[i]
		if m.Role != "assistant" || m.OutputTokens <= 0 {
			continue
		}
		if m.Model != "" {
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
	for i := range prepared.Messages {
		if i >= prefixCount && i < tailStart {
			continue
		}
		m := prepared.Messages[i]
		if m.Role != "assistant" || m.OutputTokens <= 0 {
			continue
		}
		if m.Model != "" {
			covered[i] = len(m.TokenUsage) == 0
		} else if parsedCoveredStr != "" && (m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &parsedCoveredStr)) {
			covered[i] = true
		}
	}

	// Adjust root cumulative reported shutdown cost by deducting all archived
	// plus newly parsed subagent charges so pruned subagents are never double-counted.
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
	adjustRootReportedCost := func(ev *db.UsageEvent) (bool, error) {
		if isSubagent || !parsedSess.HasCopilotShutdownRawCost {
			return true, nil
		}
		subagents, subErr := loadSubagents()
		if subErr != nil {
			return false, subErr
		}
		archByChild := make(map[string]int64, len(subagents))
		archEndByChild := make(map[string]*string, len(subagents))
		for _, child := range subagents {
			childEvents, evErr := w.archivedUsageEvents(ctx, child.ID)
			if evErr != nil {
				return false, evErr
			}
			var micros int64
			for _, ce := range childEvents {
				if ce.CostSource == parser.CopilotReportedCostSource && ce.Cost != nil {
					micros += ce.Cost.Microdollars
				}
			}
			archByChild[child.ID] = micros
			archEndByChild[child.ID] = child.EndedAt
		}
		newNanoByChild := make(map[string]int64)
		for _, req := range parsedSess.CopilotChildRequestCosts {
			cID := ApplyIDPrefixToID(w.IDPrefix, req.SessionID)
			cEnd, wasArchived := archEndByChild[cID]
			// When a child was archived before any cumulative shutdown
			// (archByChild[cID] == 0), its parsed requests are receiving their
			// first reported charge and must be deducted from the root.
			if !wasArchived || archByChild[cID] == 0 || cEnd == nil || req.OccurredAt == "" || ingest.SessionTimeAfter(&req.OccurredAt, cEnd) {
				newNanoByChild[cID] += req.NanoAIU
			}
		}
		var totalChildMicros int64
		seenChild := make(map[string]bool, len(archByChild)+len(newNanoByChild))
		for cID, archMicros := range archByChild {
			seenChild[cID] = true
			totalChildMicros += archMicros + copilotNanoAIUToMicros(newNanoByChild[cID])
		}
		for cID, newNano := range newNanoByChild {
			if !seenChild[cID] {
				totalChildMicros += copilotNanoAIUToMicros(newNano)
			}
		}
		parentMicros := parsedSess.CopilotShutdownRawCostMicros - totalChildMicros
		if parentMicros < 0 {
			ev.Cost = nil
			ev.CostStatus = ""
			ev.CostSource = ""
			return false, nil
		}
		cost := money.Money{Microdollars: parentMicros}
		ev.Cost = &cost
		return true, nil
	}

	hasNewStore := slices.ContainsFunc(prepared.UsageEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "session-store"
	})

	kept := make([]db.UsageEvent, 0, len(archivedEvents)+len(prepared.UsageEvents))
	usedKeys := make(map[string]bool, len(archivedEvents)+len(prepared.UsageEvents))
	nextPos := len(archivedEvents)
	allocKey := func(ev *db.UsageEvent) {
		if ev.DedupKey != "" && !usedKeys[ev.DedupKey] {
			usedKeys[ev.DedupKey] = true
			return
		}
		for {
			candidateKey := fmt.Sprintf("shutdown:%s:%s:%d", s.ID, ev.Model, nextPos)
			nextPos++
			if !usedKeys[candidateKey] {
				ev.DedupKey = candidateKey
				usedKeys[candidateKey] = true
				return
			}
		}
	}
	clearReportedCost := func() bool {
		cleared := false
		filtered := kept[:0]
		for _, existing := range kept {
			if existing.CostSource == parser.CopilotReportedCostSource {
				cleared = true
				existing.Cost = nil
				existing.CostStatus = ""
				existing.CostSource = ""
				if existing.Source == "shutdown" && !copilotEventHasTokens(existing) {
					continue
				}
			}
			filtered = append(filtered, existing)
		}
		kept = filtered
		return cleared
	}

	usageChanged := false
	var latestArchivedReportedAt string
	var archivedReportedMicros int64
	for _, ev := range archivedEvents {
		if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
			archivedReportedMicros += ev.Cost.Microdollars
			if ev.OccurredAt != "" && (latestArchivedReportedAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestArchivedReportedAt)) {
				latestArchivedReportedAt = ev.OccurredAt
			}
		}
	}

	var latestNewReceiptAt string
	var latestNewReportedAt string
	var newAcceptedReceipts []db.UsageEvent
	var newAcceptedModelShutdowns []db.UsageEvent
	hasArchivedReceipts := slices.ContainsFunc(archivedEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "session-store" || ev.Source == "usage-record"
	})
	hasIncomingReceipts := hasNewStore || slices.ContainsFunc(prepared.UsageEvents, func(ev db.UsageEvent) bool {
		return ev.Source == "usage-record"
	})
	unknownExcess := 0
	recomputeOutputRemainder := func() {
		// Drop any existing transcript-output-remainder rows and recompute
		// fresh from kept billed events and covered assistant replies so
		// store recovery and receipt reconciliation never drop or double-count
		// excess transcript output.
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
		for i, m := range prepared.Messages {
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
					SessionID:    s.ID,
					Source:       "transcript-output-remainder",
					Model:        model,
					OutputTokens: extra,
					OccurredAt:   v.at,
					DedupKey:     fmt.Sprintf("remainder:%s:%s", s.ID, model),
				}
				allocKey(&rem)
				kept = append(kept, rem)
			}
			billedOutput[model] = max(billedOutput[model]-v.tokens, 0)
		}
		for _, tokens := range billedOutput {
			unknownObs -= tokens
		}
		unknownExcess = max(unknownObs, 0)
	}

	var pendingCovers []pendingCopilotShutdownCover
	if hasNewStore {
		// Session-store recovery path: merge all session-store rows by durable
		// DedupKey (never gated by priorEnd), replace overlapping usage-record
		// and shutdown token snapshots, retain uncovered historical and later
		// receipts plus exact reported/settled charges, and recompute
		// transcript-output-remainder fresh.
		storeKeys := make(map[string]bool)
		var minStoreAt, maxStoreAt string
		recordStoreSpan := func(at string) {
			if at == "" {
				return
			}
			if minStoreAt == "" || ingest.SessionTimeAfter(&minStoreAt, &at) {
				minStoreAt = at
			}
			if maxStoreAt == "" || ingest.SessionTimeAfter(&at, &maxStoreAt) {
				maxStoreAt = at
			}
		}
		for _, ev := range archivedEvents {
			if ev.Source == "session-store" {
				recordStoreSpan(ev.OccurredAt)
			}
		}
		for _, ev := range prepared.UsageEvents {
			if ev.Source == "session-store" {
				recordStoreSpan(ev.OccurredAt)
			}
		}

		for _, ev := range archivedEvents {
			if ev.Source == "transcript-output-remainder" {
				continue
			}
			if ev.Source == "session-store" {
				if ev.DedupKey != "" {
					if storeKeys[ev.DedupKey] {
						continue
					}
					storeKeys[ev.DedupKey] = true
					usedKeys[ev.DedupKey] = true
				}
				kept = append(kept, ev)
				continue
			}
			if ev.Source == "usage-record" {
				// Retain historical receipts strictly before the recovered store
				// window and newer receipts strictly after it; drop only
				// overlapping observations replaced by store rows.
				outsideStoreWindow := minStoreAt == "" ||
					(ev.OccurredAt != "" && (ingest.SessionTimeAfter(&minStoreAt, &ev.OccurredAt) ||
						(maxStoreAt != "" && ingest.SessionTimeAfter(&ev.OccurredAt, &maxStoreAt))))
				if outsideStoreWindow {
					if ev.DedupKey != "" {
						usedKeys[ev.DedupKey] = true
					}
					kept = append(kept, ev)
				}
				continue
			}
			if ev.Source == "shutdown" {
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
				if ev.DedupKey != "" && storeKeys[ev.DedupKey] {
					continue
				}
				ev.SessionID = s.ID
				if ev.DedupKey != "" {
					storeKeys[ev.DedupKey] = true
					usedKeys[ev.DedupKey] = true
				} else {
					allocKey(&ev)
				}
				newChildStoreNanoAIU += reqNano
				if ev.OccurredAt != "" && (latestNewReceiptAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestNewReceiptAt)) {
					latestNewReceiptAt = ev.OccurredAt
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
					ok, adjErr := adjustRootReportedCost(&ev)
					if adjErr != nil {
						return false, nil, adjErr
					}
					if !ok {
						continue
					}
				} else if archivedReportedMicros > 0 {
					if latestNewReceiptAt == "" {
						continue
					}
					deltaMicros := ev.Cost.Microdollars
					if len(parsedSess.CopilotChildRequestCosts) > 0 {
						deltaMicros = copilotNanoAIUToMicros(newChildStoreNanoAIU)
					}
					sumCost := money.Money{Microdollars: archivedReportedMicros + deltaMicros}
					ev.Cost = &sumCost
				}
				clearReportedCost()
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

		recomputeOutputRemainder()
	} else {
		// Non-store path (usage-record and/or shutdown events).
		kept = append(kept, archivedEvents...)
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
		archivedVals := make(map[copilotUsageValKey]int, len(archivedEvents))
		archivedShutdowns := make(map[shutdownTokenKey][]int)
		for i, ev := range archivedEvents {
			if ev.DedupKey != "" {
				usedKeys[ev.DedupKey] = true
			}
			archivedVals[makeCopilotUsageValKey(ev)]++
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
			if ev.Source == "shutdown" && (hasArchivedReceipts || hasIncomingReceipts) {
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
			if archivedVals[vk] > 0 {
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
			inRestoredPrefix := priorStart != nil && ev.OccurredAt != "" && ingest.SessionTimeAfter(priorStart, &ev.OccurredAt)
			atOrAfterEnd := priorEnd == nil || (ev.OccurredAt != "" && !ingest.SessionTimeAfter(priorEnd, &ev.OccurredAt))
			if isReportedCost {
				if latestArchivedReportedAt != "" && ev.OccurredAt != "" &&
					ingest.SessionTimeAfter(&latestArchivedReportedAt, &ev.OccurredAt) {
					continue
				}
				if !atOrAfterEnd && !inRestoredPrefix {
					continue
				}
				if !isSubagent {
					ok, adjErr := adjustRootReportedCost(&ev)
					if adjErr != nil {
						return false, nil, adjErr
					}
					if !ok {
						continue
					}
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
				}
			} else if !atOrAfterEnd && !inRestoredPrefix {
				continue
			}
			ev.SessionID = s.ID
			allocKey(&ev)
			if isReportedCost {
				clearReportedCost()
				if ev.OccurredAt != "" {
					if latestArchivedReportedAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestArchivedReportedAt) {
						latestArchivedReportedAt = ev.OccurredAt
					}
					if latestNewReportedAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestNewReportedAt) {
						latestNewReportedAt = ev.OccurredAt
					}
				}
			} else if ev.Source == "usage-record" {
				newChildNanoAIU += reqNano
				if !inRestoredPrefix {
					newAcceptedReceipts = append(newAcceptedReceipts, ev)
				}
				if ev.OccurredAt != "" && (latestNewReceiptAt == "" || ingest.SessionTimeAfter(&ev.OccurredAt, &latestNewReceiptAt)) {
					latestNewReceiptAt = ev.OccurredAt
				}
			}
			if ev.Source == "shutdown" && copilotEventHasTokens(ev) {
				newAcceptedModelShutdowns = append(newAcceptedModelShutdowns, ev)
			}
			kept = append(kept, ev)
			usageChanged = true
		}

		// Pair archived and newly accepted usage-records 1-to-1 with assistant
		// replies across the truncation boundary.
		var archReceipts []db.UsageEvent
		for _, ev := range archivedEvents {
			if ev.Source == "usage-record" {
				archReceipts = append(archReceipts, ev)
			}
		}
		sort.SliceStable(archReceipts, func(i, j int) bool {
			return ingest.SessionTimeAfter(&archReceipts[j].OccurredAt, &archReceipts[i].OccurredAt)
		})
		archReplyUsed := make([]bool, tailStart)
		var outstandingArchReceipts []db.UsageEvent
		for ri, r := range archReceipts {
			var nextReceiptAt string
			if ri+1 < len(archReceipts) {
				nextReceiptAt = archReceipts[ri+1].OccurredAt
			}
			paired := false
			// First look for a covered archived reply at or after r (receipt-before-reply
			// or same timestamp) before any intervening user prompt or next receipt.
			for i := prefixCount; i < tailStart; i++ {
				if archReplyUsed[i] || !covered[i] {
					continue
				}
				m := prepared.Messages[i]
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
				for i := tailStart - 1; i >= prefixCount; i-- {
					if archReplyUsed[i] || !covered[i] {
						continue
					}
					m := prepared.Messages[i]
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

		// Track which covered tail replies already belong to newly accepted receipts
		// so a new receipt with its own tail reply never also absorbs an earlier
		// uncovered archived reply.
		tailCoveredUsed := make([]bool, len(prepared.Messages))
		for _, r := range newAcceptedReceipts {
			pairedInTail := false
			for i := tailStart; i < len(prepared.Messages); i++ {
				if tailCoveredUsed[i] || !covered[i] {
					continue
				}
				m := prepared.Messages[i]
				if m.Role != "assistant" || m.OutputTokens <= 0 {
					continue
				}
				if hasPromptBetween(r.OccurredAt, m.Timestamp) {
					continue
				}
				tailCoveredUsed[i] = true
				pairedInTail = true
				break
			}
			if pairedInTail {
				continue
			}
			// Late receipt arriving with no reply in tail: pair with the latest
			// uncovered archived reply in the same turn.
			for i := tailStart - 1; i >= prefixCount; i-- {
				if covered[i] {
					continue
				}
				m := &prepared.Messages[i]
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
		// tail assistant reply in the same turn, clearing its fallback TokenUsage.
		for _, r := range outstandingArchReceipts {
			for i := tailStart; i < len(prepared.Messages); i++ {
				if covered[i] {
					continue
				}
				m := &prepared.Messages[i]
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

		// Newly accepted model-backed shutdown covers replies at or before it
		// on both the parent and any already-archived subagents.
		var maxShutdownAt string
		for _, sh := range newAcceptedModelShutdowns {
			if sh.OccurredAt != "" && (maxShutdownAt == "" || ingest.SessionTimeAfter(&sh.OccurredAt, &maxShutdownAt)) {
				maxShutdownAt = sh.OccurredAt
			}
			for i := range prepared.Messages {
				if covered[i] {
					continue
				}
				m := &prepared.Messages[i]
				if m.Role != "assistant" || m.OutputTokens <= 0 {
					continue
				}
				if sh.OccurredAt == "" || m.Timestamp == "" || !ingest.SessionTimeAfter(&m.Timestamp, &sh.OccurredAt) {
					covered[i] = true
					if len(m.TokenUsage) > 0 {
						m.TokenUsage = nil
						usageChanged = true
					}
				}
			}
		}
		if !isSubagent && len(newAcceptedModelShutdowns) > 0 {
			pendingCovers = append(pendingCovers, pendingCopilotShutdownCover{
				parentID:      s.ID,
				maxShutdownAt: maxShutdownAt,
			})
		}
		if hasArchivedReceipts || hasIncomingReceipts {
			recomputeOutputRemainder()
		}
	}

	// Resumption handling after an authoritative cumulative copilot-reported
	// shutdown charge, matching copilot.go:
	// - Receipt-backed sessions clear the shutdown charge ONLY when a new
	//   receipt arrives strictly after latestArchivedReportedAt (never on a
	//   reply-only continuation).
	// - Receipt-free model-backed shutdown sessions settle unsettled covered
	//   shutdown rows when an uncovered reply or later uncharged shutdown
	//   arrives strictly after latestArchivedReportedAt, preserving any
	//   earlier settled charges and never dropping bare zero-token reports.
	if latestArchivedReportedAt != "" &&
		(latestNewReportedAt == "" || !ingest.SessionTimeAfter(&latestNewReportedAt, &latestArchivedReportedAt)) {
		if hasArchivedReceipts || hasIncomingReceipts {
			if latestNewReceiptAt != "" && ingest.SessionTimeAfter(&latestNewReceiptAt, &latestArchivedReportedAt) {
				if clearReportedCost() {
					usageChanged = true
				}
			}
		} else {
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
				var modelIdxs []int
				var modelRows []parser.ParsedUsageEvent
				var reportedTotal money.Money
				var alreadySettledMicros int64
				hasReported := false
				for i, ev := range kept {
					if ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
						reportedTotal.Microdollars += ev.Cost.Microdollars
						hasReported = true
					}
					if ev.Source == "shutdown" && ev.CostSource == "copilot-settled" && ev.Cost != nil &&
						(ev.OccurredAt == "" || !ingest.SessionTimeAfter(&ev.OccurredAt, &latestArchivedReportedAt)) {
						alreadySettledMicros += ev.Cost.Microdollars
						continue
					}
					if ev.Source == "shutdown" && copilotEventHasTokens(ev) &&
						(ev.OccurredAt == "" || !ingest.SessionTimeAfter(&ev.OccurredAt, &latestArchivedReportedAt)) {
						modelIdxs = append(modelIdxs, i)
						modelRows = append(modelRows, parser.ParsedUsageEvent{
							Source:                   ev.Source,
							Model:                    ev.Model,
							InputTokens:              ev.InputTokens,
							OutputTokens:             ev.OutputTokens,
							CacheCreationInputTokens: ev.CacheCreationInputTokens,
							CacheReadInputTokens:     ev.CacheReadInputTokens,
							ReasoningTokens:          ev.ReasoningTokens,
						})
					}
				}
				if hasReported && len(modelIdxs) > 0 {
					deltaTotal := money.Money{Microdollars: max(0, reportedTotal.Microdollars-alreadySettledMicros)}
					costs := copilot.SettleShutdownCost(modelRows, deltaTotal)
					for k, idx := range modelIdxs {
						c := costs[k]
						kept[idx].Cost = &c
						kept[idx].CostStatus = "exact"
						kept[idx].CostSource = "copilot-settled"
					}
					// Drop any bare zero-token reported-cost carrier row now that
					// the charge is settled onto the model-backed rows.
					filtered := kept[:0]
					for _, ev := range kept {
						if ev.Source == "shutdown" && ev.CostSource == parser.CopilotReportedCostSource && !copilotEventHasTokens(ev) {
							continue
						}
						filtered = append(filtered, ev)
					}
					kept = filtered
					usageChanged = true
				}
			}
		}
	}

	// Ensure every uncovered known-model reply carries fallback TokenUsage and
	// compute final session totals from kept events + uncovered replies.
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
	if !hasArchivedReceipts && !hasIncomingReceipts && !isSubagent && len(parsedSess.CopilotChildRequestCosts) == 0 {
		subagents, subErr := loadSubagents()
		if subErr != nil {
			return false, nil, subErr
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
	default:
		s.TotalOutputTokens = prior.TotalOutputTokens
		s.HasTotalOutputTokens = prior.HasTotalOutputTokens
	}
	s.PeakContextTokens = max(maxPeakContext, s.PeakContextTokens)
	s.HasPeakContextTokens = hasPeakContext || s.HasPeakContextTokens
	if s.TotalOutputTokens != prior.TotalOutputTokens ||
		s.PeakContextTokens != prior.PeakContextTokens {
		usageChanged = true
	}
	return usageChanged, pendingCovers, nil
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

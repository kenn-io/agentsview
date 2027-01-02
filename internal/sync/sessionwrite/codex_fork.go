package sessionwrite

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/agentsview/internal/timeutil"
)

// Keep local reconciliation metadata out of immutable hosted ingest payloads.
type preparedSessionWrite struct {
	ingest.PreparedSession
	codexForkState            *db.CodexForkState
	stagedToolKeys            map[string]string
	imagePolicy               config.ToolResultImages
	copilotSubagentLinks      []pendingToolCallSubagentLink
	copilotShutdownCovers     []pendingCopilotShutdownCover
	copilotChildReportedCosts []pendingCopilotChildReportedCost
	copilotLaunchRepairs      []pendingCopilotLaunchRepair
	copilotRebuildPromotionID string
}

const CodexForkUnresolvedWarning = "Fork parent unavailable. Messages remain visible; unverified history may include parent replay, and its token usage is withheld until reconciliation."

func (w *Writer) codexForkHistoryLoader(reader *archivedb.DB, load func(context.Context, string) ([]db.Message, error)) func(context.Context, string) ([]db.Message, error) {
	return func(ctx context.Context, id string) ([]db.Message, error) {
		messages, err := load(ctx, id)
		if err == nil {
			err = reader.LoadCodexForkRepositoryTouches(ctx, id, messages, w.DB.ArchiveContent().UsageOnly())
		}
		return messages, err
	}
}

func (w *Writer) codexForkComparisonKey(message db.Message) ([32]byte, error) {
	if w.DB.ArchiveContent().UsageOnly() {
		message.ToolCalls = slices.DeleteFunc(slices.Clone(message.ToolCalls), func(call db.ToolCall) bool {
			return call.ToolName == "" && call.Category == ""
		})
	}
	return db.CodexForkMessageKey(message)
}

// Usage archives can discard candidate calls after projection. Exclude their
// opaque identities from both saved provenance and subsequent comparisons.
func (w *Writer) codexForkProvenanceKey(session db.Session, message db.Message) ([32]byte, error) {
	if w.DB.ArchiveContent().UsageOnly() {
		_, projected := w.DB.ProjectSessionForStorage(session, []db.Message{message})
		if len(projected) > 0 {
			return w.codexForkComparisonKey(projected[0])
		}
	}
	return db.CodexForkMessageKey(message)
}

// codexForkSavedForComparison applies the image policy of the new read to a
// saved message, so a prompt with a saved image matches itself read under drop.
func (w *Writer) codexForkSavedForComparison(m db.Message) []db.Message {
	messages, _ := w.projectToolResultImagesForPrepare([]db.Message{m})
	return messages
}

// reconcileCodexFork keeps available content while the replay parent is absent.
// Source origins and replay evidence commit with the resulting transcript. A
// restart therefore never mistakes a fallback for previously resolved history.
func (w *Writer) reconcileCodexFork(ctx context.Context, c ingest.Candidate, staged *CodexStagingSink) (ingest.Candidate, *db.CodexForkState, map[string]string, error) {
	info := c.Parsed.Session.CodexFork
	if info == nil {
		return c, nil, nil, nil
	}
	store := w.historyStore()
	reader := w.HistoryDB()
	priorID := c.Session.ID
	previous, err := reader.GetCodexForkState(ctx, priorID)
	if err != nil {
		return c, nil, nil, err
	}
	// A resolved parse can still be empty. Reconcile saved messages against
	// the parent replay even when the new file contains only metadata.
	retainMessages := !info.Resolved || len(c.Messages) == 0 || (previous != nil && previous.PreserveHistory)
	retainedEvents, err := reader.GetUsageEvents(ctx, priorID)
	if err != nil {
		return c, nil, nil, err
	}
	// A later snapshot of a resolved fork can lose the token record for
	// an expired call. Match its metadata without loading result bodies.
	needsHistory := retainMessages || previous != nil && slices.ContainsFunc(c.Messages, func(m db.Message) bool {
		return len(m.ToolCalls) > 0 && len(m.TokenUsage) == 0 && !m.HasContextTokens && !m.HasOutputTokens
	})
	for _, event := range retainedEvents {
		needsHistory = needsHistory || event.MessageOrdinal != nil
	}
	loadHistory := w.codexForkHistoryLoader(reader, store.GetAllMessages)
	if staged != nil || !retainMessages {
		loadHistory = w.codexForkHistoryLoader(reader, reader.GetCodexForkMessageMetadata)
	}
	var prior []db.Message
	if needsHistory {
		prior, err = loadHistory(ctx, priorID)
		if err != nil {
			return c, nil, nil, err
		}
	}
	if needsHistory && len(prior) == 0 && c.Session.FilePath != nil {
		// Before version 40 a child could occupy its parent's ID. The exact
		// source path, agent and legacy version identify that shipped mapping.
		ids, err := reader.ListSessionIDsByFilePath(ctx, *c.Session.FilePath, c.Session.Agent)
		if err != nil {
			return c, nil, nil, err
		}
		for _, id := range ids {
			if c.Session.ParentSessionID == nil || id != *c.Session.ParentSessionID || reader.GetSessionDataVersion(ctx, id) >= 40 {
				continue
			}
			prior, err = loadHistory(ctx, id)
			if err != nil {
				return c, nil, nil, err
			}
			priorID = id
			retainedEvents, err = reader.GetUsageEvents(ctx, priorID)
			if err != nil {
				return c, nil, nil, err
			}
			previous, err = reader.GetCodexForkState(ctx, priorID)
			if err != nil {
				return c, nil, nil, err
			}
			break
		}
	}
	usageMessageOrdinals := make(map[int]bool)
	for _, event := range retainedEvents {
		if event.MessageOrdinal != nil {
			usageMessageOrdinals[*event.MessageOrdinal] = true
		}
	}
	state := &db.CodexForkState{ParentID: info.ParentID, ParentKnown: info.Resolved, ParentTurns: maps.Clone(info.ParentTurns)}
	if previous != nil {
		// Archived messages refer to these turns by number, also after the file
		// names another parent. The turns come from the child's own file.
		state.TurnContexts = slices.Clone(previous.TurnContexts)
	}
	if previous != nil && previous.ParentID == info.ParentID && previous.ParentKnown {
		state.ParentKnown = true
		if state.ParentTurns == nil {
			state.ParentTurns = make(map[string]struct{})
		}
		maps.Copy(state.ParentTurns, previous.ParentTurns)
	}

	state.PreserveHistory = !info.Resolved
	sourceContexts, classifyReplay := prepareCodexForkContexts(state, info.TurnContexts)
	contextMatches := make(map[[2]int]bool)
	contextAnchors := make([]string, len(state.TurnContexts)+1)
	for i, turn := range state.TurnContexts {
		contextAnchors[i+1] = turn.TurnID
		if turn.TurnID == "" {
			contextAnchors[i+1] = contextAnchors[turn.Parent]
		}
	}

	// Capture original scratch occurrence identities before replay removal or
	// insertion of archived-only messages changes the final ordinal stream.
	sourceToolKeys := make([][]string, len(c.Messages))
	occurrences := make(map[string]int)
	for i, m := range c.Messages {
		for _, call := range m.ToolCalls {
			key := db.StagedToolCallKey(call.ToolUseID, occurrences[call.ToolUseID])
			occurrences[call.ToolUseID]++
			sourceToolKeys[i] = append(sourceToolKeys[i], key)
		}
	}
	type entry struct {
		message    db.Message
		provenance db.CodexForkMessage
		source     int
		stagedKeys []string
	}
	incoming := make([]entry, 0, len(c.Messages))
	// Saved membership can be more complete than the currently readable
	// parent pages. Classify with every source context, including empty turns.
	for i, m := range c.Messages {
		origin := c.Parsed.Messages[i].CodexOrigin
		turnContext := sourceContexts[origin.TurnContext]
		inherited, known := classifyReplay(origin, turnContext)
		if inherited {
			continue
		}
		provisional := !known
		var pendingUsage *db.CodexForkUsage
		if provisional {
			pendingUsage = &db.CodexForkUsage{TokenUsage: m.TokenUsage, ContextTokens: m.ContextTokens, OutputTokens: m.OutputTokens, HasContextTokens: m.HasContextTokens, HasOutputTokens: m.HasOutputTokens}
			m.TokenUsage = nil
			m.ContextTokens, m.OutputTokens = 0, 0
			m.HasContextTokens, m.HasOutputTokens = false, false
		}
		incoming = append(incoming, entry{message: m, provenance: db.CodexForkMessage{Origin: origin, Imported: c.Parsed.Messages[i].CodexImported, Provisional: provisional, PendingUsage: pendingUsage, TurnContext: turnContext}, source: i})
	}

	// Occurrence queues preserve repeated identical messages. Legacy rows lack
	// source origins; pair them by content, timestamp and tool identities once,
	// then persist their proven source positions with this write.
	byOrigin := make(map[parser.CodexMessageOrigin][]int)
	byContent := make(map[[32]byte][]int)
	contentKeys := make([][32]byte, len(incoming))
	policy := w.DB.ArchiveContent()
	// Ignore only inputs missing from previously stripped calls. Recent
	// calls, including reused IDs at other timestamps, still compare inputs.
	type callKey struct{ timestamp, id string }
	stripped := make(map[callKey]bool)
	for _, m := range prior {
		if !m.ToolPayloadStripped() {
			continue
		}
		for _, call := range m.ToolCalls {
			if call.InputJSON == "" {
				stripped[callKey{m.Timestamp, call.ToolUseID}] = true
			}
		}
	}
	for i, item := range incoming {
		byOrigin[item.provenance.Origin] = append(byOrigin[item.provenance.Origin], i)
		_, projected := db.ProjectSessionForStoragePolicy(c.Session, []db.Message{item.message}, policy)
		if len(projected) == 0 {
			continue
		}
		db.SanitizeMessage(&projected[0])
		m := projected[0]
		if len(stripped) > 0 {
			m.ToolCalls = slices.Clone(m.ToolCalls)
			for j, call := range m.ToolCalls {
				if stripped[callKey{m.Timestamp, call.ToolUseID}] {
					m.ToolCalls[j].InputJSON = ""
				}
			}
		}
		key, err := w.codexForkComparisonKey(m)
		if err != nil {
			return c, nil, nil, err
		}
		byContent[key] = append(byContent[key], i)
		contentKeys[i] = key
	}
	used := make([]bool, len(incoming))
	merged := make([]entry, 0, len(prior)+len(incoming))
	next := 0
	priorOrdinals := make(map[int]int)
	sourceOrdinals := make(map[int]int)
	priorKeys := make([][32]byte, len(prior))
	priorOrigins := make([]db.CodexForkMessage, len(prior))
	inheritedPrior := make([]bool, len(prior))
	legacyCounts := make(map[[32]byte]int)
	reserved := make([]bool, len(incoming))
	priorMatches := make(map[int]int)
	for i, m := range prior {
		if err := ctx.Err(); err != nil {
			return c, nil, nil, err
		}
		key, err := w.codexForkProvenanceKey(c.Session, m)
		if err != nil {
			return c, nil, nil, err
		}
		var old db.CodexForkMessage
		if previous != nil && m.Ordinal < len(previous.Messages) {
			if key == previous.Messages[m.Ordinal].Digest {
				old = previous.Messages[m.Ordinal]
			}
		}
		// Archive order can combine several snapshots. Classify each record
		// using its own source prefix before reserving any incoming match.
		if inherited, _ := classifyReplay(old.Origin, old.TurnContext); inherited {
			inheritedPrior[i] = true
			continue
		}
		_, projected := db.ProjectSessionForStoragePolicy(c.Session, w.codexForkSavedForComparison(m), policy)
		if len(projected) > 0 {
			key, err = w.codexForkComparisonKey(projected[0])
			if err != nil {
				return c, nil, nil, err
			}
		}
		priorKeys[i], priorOrigins[i] = key, old
		if old.Origin.Line == 0 {
			legacyCounts[key]++
			continue
		}
		for _, index := range byOrigin[old.Origin] {
			if reserved[index] || old.TurnContext != incoming[index].provenance.TurnContext {
				continue
			}
			currentKey := contentKeys[index]
			// Only the same source occurrence can stand in for cleared output.
			// Keep the actual source bytes for the current storage policy.
			current := incoming[index].message
			if m.Content == "" && m.SourceSubtype == parser.SourceSubtypeToolResult &&
				current.SourceSubtype == m.SourceSubtype && old.Imported == incoming[index].provenance.Imported {
				current.Content = ""
				currentKey, err = w.codexForkComparisonKey(current)
				if err != nil {
					return c, nil, nil, err
				}
			}
			if key == currentKey {
				reserved[index] = true
				priorMatches[i] = index
				break
			}
		}
	}
	// A shortened source can move an idless child beside identical parent
	// content. Reserve matches supported by its saved prefix first. A restored
	// longer prefix can match only if it keeps the same nearest named turn;
	// adding a new boundary cannot transfer parent usage to an idless child.
	for _, requireContext := range []bool{true, false} {
		for i, old := range priorOrigins {
			if _, matched := priorMatches[i]; matched || inheritedPrior[i] || old.Origin.Line == 0 {
				continue
			}
			for _, index := range byContent[priorKeys[i]] {
				current := incoming[index].provenance
				if reserved[index] || old.Origin.TurnID != current.Origin.TurnID || old.Origin.InTurn != current.Origin.InTurn {
					continue
				}
				if requireContext && !codexForkContextContains(state.TurnContexts, old.TurnContext, current.TurnContext, contextMatches) {
					continue
				}
				if !requireContext && (contextAnchors[old.TurnContext] != contextAnchors[current.TurnContext] ||
					!codexForkContextContains(state.TurnContexts, current.TurnContext, old.TurnContext, contextMatches)) {
					continue
				}
				reserved[index], priorMatches[i] = true, index
				break
			}
		}
	}
	// Existing source occurrences own their matches before legacy rows can
	// claim them. Fewer returning legacy occurrences cannot identify which
	// saved usage belongs to a child rather than copied parent history.
	legacyIncoming := make(map[[32]byte]int)
	for i, key := range contentKeys {
		if !reserved[i] {
			legacyIncoming[key]++
		}
	}
	for i, m := range prior {
		if err := ctx.Err(); err != nil {
			return c, nil, nil, err
		}
		if inheritedPrior[i] {
			continue
		}
		key, old := priorKeys[i], priorOrigins[i]
		ambiguousLegacy := old.Origin.Line == 0 && legacyCounts[key] != legacyIncoming[key]
		match := -1
		if index, matched := priorMatches[i]; matched {
			match = index
		}
		if match < 0 && old.Origin.Line == 0 && !ambiguousLegacy {
			for _, index := range byContent[key] {
				if !used[index] && !reserved[index] {
					match = index
					break
				}
			}
		}
		// An imported event still owns its archived message after the source
		// omits it. Matched authoritative messages need only metadata.
		retainMessage := retainMessages || (match < 0 && usageMessageOrdinals[m.Ordinal])
		if retainMessage && len(m.ToolCalls) > 0 && (staged != nil || !retainMessages) {
			loaded, err := store.GetMessages(ctx, priorID, m.Ordinal, 1, true)
			if err == nil {
				err = reader.LoadCodexForkRepositoryTouches(ctx, priorID, loaded, w.DB.ArchiveContent().UsageOnly())
			}
			if err != nil {
				return c, nil, nil, err
			}
			if len(loaded) != 1 || loaded[0].Ordinal != m.Ordinal {
				return c, nil, nil, errors.New("archived fork message changed during reconciliation")
			}
			m.ToolCalls = loaded[0].ToolCalls
		}
		// Keep only participation observed while the imported body was readable.
		// These indexes belong to the exact archived event order and remain local.
		old.ResultSummaryParticipants = codexForkObservedSummaryParticipants(m.ToolCalls, old.ResultSummaryParticipants)
		if match >= 0 {
			current := &incoming[match]
			if retainMessages {
				// A matching shorter snapshot cannot erase observed turn boundaries.
				if old.TurnContext != current.provenance.TurnContext && codexForkContextContains(state.TurnContexts, old.TurnContext, current.provenance.TurnContext, contextMatches) {
					current.provenance.TurnContext = old.TurnContext
					state.PreserveHistory = true
				}
			}
			// Usage-only archives discard the call row and its stripping
			// marker. Require a matched source origin before restoring usage.
			usageOnlyCall := policy.UsageOnly() && m.HasToolUse && old.Origin.Line != 0
			if retainMessages || m.ToolPayloadStripped() || usageOnlyCall {
				previousUsage := m
				if old.PendingUsage != nil {
					usage := old.PendingUsage
					previousUsage.TokenUsage, previousUsage.ContextTokens, previousUsage.OutputTokens = usage.TokenUsage, usage.ContextTokens, usage.OutputTokens
					previousUsage.HasContextTokens, previousUsage.HasOutputTokens = usage.HasContextTokens, usage.HasOutputTokens
				}
				if previousUsage.TokenUsage.Kind() == 'n' {
					previousUsage.TokenUsage = nil
				}
				if current.provenance.Provisional {
					usage := current.provenance.PendingUsage
					if len(usage.TokenUsage) == 0 && !usage.HasContextTokens && !usage.HasOutputTokens {
						current.provenance.PendingUsage = &db.CodexForkUsage{TokenUsage: previousUsage.TokenUsage, ContextTokens: previousUsage.ContextTokens, OutputTokens: previousUsage.OutputTokens, HasContextTokens: previousUsage.HasContextTokens, HasOutputTokens: previousUsage.HasOutputTokens}
					}
				} else if len(current.message.TokenUsage) == 0 && !current.message.HasContextTokens && !current.message.HasOutputTokens {
					current.message.TokenUsage, current.message.ContextTokens, current.message.OutputTokens = previousUsage.TokenUsage, previousUsage.ContextTokens, previousUsage.OutputTokens
					current.message.HasContextTokens, current.message.HasOutputTokens = previousUsage.HasContextTokens, previousUsage.HasOutputTokens
					if retainMessages && (len(previousUsage.TokenUsage) > 0 || previousUsage.HasContextTokens || previousUsage.HasOutputTokens) {
						state.PreserveHistory = true
					}
				}
			}
			if retainMessages {
				for j := range current.message.ToolCalls {
					call := &current.message.ToolCalls[j]
					for _, saved := range m.ToolCalls {
						if call.ToolUseID == saved.ToolUseID && call.CallIndex == saved.CallIndex && len(saved.RepositoryTouches) > 0 {
							call.RepositoryTouches = db.MergeRepositoryTouchEvidence(saved.RepositoryTouches, call.RepositoryTouches)
							break
						}
					}
				}
				// Results are updates, not a completeness count. Equal-sized partial
				// snapshots can carry different events for the same archived call.
				for j := range current.message.ToolCalls {
					if j >= len(m.ToolCalls) {
						break
					}
					call, saved := &current.message.ToolCalls[j], m.ToolCalls[j]
					if len(saved.ResultEvents) == 0 && (saved.ResultContent != "" || saved.ResultContentLength > 0) &&
						len(call.ResultEvents) == 0 && call.ResultContent == "" && call.ResultContentLength == 0 {
						call.ResultContent, call.ResultContentLength = saved.ResultContent, saved.ResultContentLength
						state.PreserveHistory = true
						if staged != nil {
							if err := staged.stageForkCall(ctx, sourceToolKeys[current.source][j], current.message.Timestamp, call); err != nil {
								return c, nil, nil, err
							}
						}
					}
					if call.SubagentSessionID == "" && saved.SubagentSessionID != "" {
						call.SubagentSessionID = saved.SubagentSessionID
						state.PreserveHistory = true
					}
					// The message key already compared call inputs after the current
					// storage projection, which may deliberately omit arguments.
					if call.ToolUseID != saved.ToolUseID || len(saved.ResultEvents) == 0 {
						continue
					}
					if staged != nil {
						call.ResultEvents, err = staged.forkResultEvents(ctx, sourceToolKeys[current.source][j])
						if err != nil {
							return c, nil, nil, err
						}
					}
					hasCurrentResult := len(call.ResultEvents) > 0
					var savedParticipants []db.CodexForkSummaryParticipant
					if j < len(old.ResultSummaryParticipants) {
						savedParticipants = old.ResultSummaryParticipants[j]
					}
					var retained bool
					var participants []db.CodexForkSummaryParticipant
					call.ResultEvents, retained, participants = mergeCodexForkResultEvents(saved.ResultEvents, call.ResultEvents, savedParticipants)
					if len(participants) > 0 {
						for len(current.provenance.ResultSummaryParticipants) <= j {
							current.provenance.ResultSummaryParticipants = append(current.provenance.ResultSummaryParticipants, nil)
						}
						current.provenance.ResultSummaryParticipants[j] = participants
					}
					if retained {
						state.PreserveHistory = true
					}
					if staged != nil || retained {
						if !w.BlockedResultCategories[call.Category] && !w.DB.ArchiveContent().OmitsToolContent() {
							call.ResultContent, err = ingest.SummarizeToolResultEventsContext(ctx, call.ResultEvents)
							if err != nil {
								return c, nil, nil, err
							}
							call.ResultContentLength = len(call.ResultContent)
						} else {
							call.ResultContent = ""
							call.ResultContentLength = codexForkResultSummaryLength(call.ResultEvents, participants)
						}
						if !hasCurrentResult {
							// Imported raw participation can be unknown after policy
							// blanking. Keep the saved summary's known length until a
							// current output supplies replacement evidence.
							call.ResultContentLength = saved.ResultContentLength
						}
					}
					if staged != nil {
						if err := staged.stageForkCall(ctx, sourceToolKeys[current.source][j], current.message.Timestamp, call); err != nil {
							return c, nil, nil, err
						}
					}
				}
			}
			// Earlier archive matches may already have emitted this source row.
			// Publish its restored scalar usage and provenance as well as calls.
			if ordinal, emitted := sourceOrdinals[current.source]; emitted {
				merged[ordinal] = *current
			}
			for next <= match {
				if !used[next] {
					sourceOrdinals[incoming[next].source] = len(merged)
					merged = append(merged, incoming[next])
					used[next] = true
				}
				next++
			}
			priorOrdinals[m.Ordinal] = sourceOrdinals[current.source]
			continue
		}
		if !retainMessage {
			continue
		}
		if matchesInheritedUsage(info.InheritedUsage, old, m) {
			continue
		}
		// Remove only records positively identified as inherited replay. Source
		// truncation alone never erases archived child messages or tool results.
		if _, known := classifyReplay(old.Origin, old.TurnContext); known {
			if old.Provisional && (old.Origin.TurnID != "" || old.Origin.InTurn) && old.PendingUsage != nil {
				usage := old.PendingUsage
				m.TokenUsage, m.ContextTokens, m.OutputTokens = usage.TokenUsage, usage.ContextTokens, usage.OutputTokens
				m.HasContextTokens, m.HasOutputTokens = usage.HasContextTokens, usage.HasOutputTokens
				old.Provisional, old.PendingUsage = false, nil
			}
		}
		// A pre-provenance row missing from this source cannot prove whether
		// its usage is child work or replay. Retain the figures without counting
		// them until returning source records establish that ownership.
		if (!state.ParentKnown || ambiguousLegacy) && old.Origin.Line == 0 && !old.Provisional {
			old.Provisional = true
			old.PendingUsage = &db.CodexForkUsage{TokenUsage: m.TokenUsage, ContextTokens: m.ContextTokens, OutputTokens: m.OutputTokens, HasContextTokens: m.HasContextTokens, HasOutputTokens: m.HasOutputTokens}
			m.TokenUsage = nil
			m.ContextTokens, m.OutputTokens, m.HasContextTokens, m.HasOutputTokens = 0, 0, false, false
		}
		state.PreserveHistory = true
		priorOrdinals[m.Ordinal] = len(merged)
		var savedKeys []string
		if staged != nil {
			for j := range m.ToolCalls {
				key := fmt.Sprintf("fork:%d:%d", m.Ordinal, j)
				if err := staged.stageForkCall(ctx, key, m.Timestamp, &m.ToolCalls[j]); err != nil {
					return c, nil, nil, err
				}
				savedKeys = append(savedKeys, key)
			}
		}
		merged = append(merged, entry{message: m, provenance: old, source: -1, stagedKeys: savedKeys})
	}
	for i, item := range incoming {
		if !used[i] {
			merged = append(merged, item)
		}
	}
	c.Messages = make([]db.Message, len(merged))
	state.Messages = make([]db.CodexForkMessage, len(merged))
	toolKeys := make(map[string]string)
	clear(occurrences)
	for i, item := range merged {
		m := item.message
		m.Ordinal, m.SessionID = i, c.Session.ID
		for j := range m.ToolCalls {
			call := &m.ToolCalls[j]
			if w.BlockedResultCategories[call.Category] {
				call.ResultContent = ""
				for k := range call.ResultEvents {
					call.ResultEvents[k].Content = ""
				}
			}
		}
		digest, err := w.codexForkProvenanceKey(c.Session, m)
		if err != nil {
			return c, nil, nil, err
		}
		item.provenance.Digest = digest
		c.Messages[i], state.Messages[i] = m, item.provenance
		for j, call := range m.ToolCalls {
			final := db.StagedToolCallKey(call.ToolUseID, occurrences[call.ToolUseID])
			occurrences[call.ToolUseID]++
			if item.source >= 0 && sourceToolKeys[item.source][j] != "" {
				toolKeys[final] = sourceToolKeys[item.source][j]
			} else if item.source < 0 && len(item.stagedKeys) > j {
				toolKeys[final] = item.stagedKeys[j]
			}
		}
	}
	retainCodexForkContexts(state)
	c.Session.FirstMessage = nil
	for i, m := range c.Messages {
		if m.Role == "user" && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult {
			preview := codex.CodexPreviewText(m.Content, state.Messages[i].Imported)
			if preview == "" {
				continue
			}
			c.Session.FirstMessage = new(stringutil.TruncateRunes(strings.ReplaceAll(preview, "\n", " "), 300, "..."))
			break
		}
	}
	// The session totals must describe retained rows, never the unfiltered
	// fallback parse. Usage without replay evidence is deliberately absent.
	if err := ingest.ApplySessionTokenTotalsFromMessagesContext(ctx, &c.Session, c.Messages); err != nil {
		return c, nil, nil, err
	}
	if !state.ParentKnown {
		log.Print(CodexForkUnresolvedWarning)
		c.Parsed.UsageEvents = nil
		c.Parsed.Session.UsageEvents = nil
	}
	// Non-source usage, such as imported historical usage-only rows, is archive
	// history too. Codex message usage above must not erase it during a retry.
	retainedUsage := false
	if len(c.Parsed.UsageEvents) == 0 {
		for _, event := range retainedEvents {
			if event.MessageOrdinal != nil {
				ordinal, retained := priorOrdinals[*event.MessageOrdinal]
				if !retained {
					continue
				}
				event.MessageOrdinal = new(ordinal)
			}
			event.SessionID = c.Session.ID
			c.Parsed.UsageEvents = append(c.Parsed.UsageEvents, parser.ParsedUsageEvent{
				SessionID: event.SessionID, MessageOrdinal: event.MessageOrdinal, Source: event.Source, Model: event.Model, ProviderID: event.ProviderID,
				InputTokens: event.InputTokens, OutputTokens: event.OutputTokens, CacheCreationInputTokens: event.CacheCreationInputTokens, CacheReadInputTokens: event.CacheReadInputTokens,
				ReasoningTokens: event.ReasoningTokens, Cost: event.Cost, CostStatus: event.CostStatus, CostSource: event.CostSource, OccurredAt: event.OccurredAt, DedupKey: event.DedupKey,
			})
			retainedUsage = true
		}
	}
	if state.PreserveHistory || retainedUsage {
		archived, err := store.GetSession(ctx, priorID)
		if err != nil {
			return c, nil, nil, err
		}
		if archived != nil {
			for _, bound := range []struct {
				saved    *string
				current  **string
				earliest bool
			}{
				{archived.StartedAt, &c.Session.StartedAt, true},
				{archived.EndedAt, &c.Session.EndedAt, false},
			} {
				if bound.saved == nil {
					continue
				}
				savedTime, err := time.Parse(time.RFC3339Nano, *bound.saved)
				if err != nil {
					continue
				}
				if *bound.current == nil {
					*bound.current = bound.saved
					continue
				}
				currentTime, err := time.Parse(time.RFC3339Nano, **bound.current)
				if err != nil || (bound.earliest && savedTime.Before(currentTime)) || (!bound.earliest && savedTime.After(currentTime)) {
					*bound.current = bound.saved
				}
			}
		}
	}

	return c, state, toolKeys, nil
}

// Match the provider's result dedup identity, not slice length or event index.
// Keep archive order and append newly observed updates once. A current copy of
// an existing event supplies the current content policy and metadata.
func mergeCodexForkResultEvents(saved, current []db.ToolResultEvent, savedParticipants []db.CodexForkSummaryParticipant) ([]db.ToolResultEvent, bool, []db.CodexForkSummaryParticipant) {
	type identity struct{ agent, status, digest string }
	key := func(event db.ToolResultEvent) identity {
		return identity{event.AgentID, event.Status, string(event.RawContentDigest)}
	}
	currentByKey := make(map[identity]int, len(current))
	for i, event := range current {
		if event.RawContentDigest != nil {
			currentByKey[key(event)] = i
		}
	}
	merged := make([]db.ToolResultEvent, 0, len(saved)+len(current))
	seen := make(map[identity]bool)
	retained := false
	observed := make(map[db.CodexForkSummaryParticipant]bool, len(savedParticipants))
	for _, participant := range savedParticipants {
		observed[participant] = true
	}
	var participants []db.CodexForkSummaryParticipant
	appendEvent := func(event db.ToolResultEvent, participates bool) {
		// Archived display content cannot reconstruct raw provider identity.
		// Keep each unknown occurrence without inventing a digest for it.
		if event.RawContentDigest != nil {
			id := key(event)
			if seen[id] {
				return
			}
			seen[id] = true
		}
		if event.SummaryParticipates == nil && ((participates && event.Content == "") || strings.TrimSpace(event.Content) != "") {
			participants = append(participants, codexForkSummaryParticipant(event, len(merged)))
		}
		event.EventIndex = len(merged)
		merged = append(merged, event)
	}
	next := 0
	for index, event := range saved {
		if anchor, ok := currentByKey[key(event)]; event.RawContentDigest != nil && ok {
			// Restored source events before a shared event precede that anchor.
			// Current order and metadata resolve conflicting old observations.
			for next <= anchor {
				appendEvent(current[next], false)
				next++
			}
		} else {
			retained = true
			appendEvent(event, observed[codexForkSummaryParticipant(event, index)])
		}
	}
	for ; next < len(current); next++ {
		appendEvent(current[next], false)
	}
	return merged, retained, participants
}

// Reproduce the canonical latest-per-agent summary's length without restoring
// blocked text. Participation was recorded before the content was blanked.
func codexForkResultSummaryLength(events []db.ToolResultEvent, participants []db.CodexForkSummaryParticipant) int {
	latest := make(map[string]int)
	anonymous := 0
	hasAnonymous := false
	observed := make(map[db.CodexForkSummaryParticipant]bool, len(participants))
	for _, participant := range participants {
		observed[participant] = true
	}
	for index, event := range events {
		if event.SummaryParticipates != nil {
			if !*event.SummaryParticipates {
				continue
			}
		} else if !observed[codexForkSummaryParticipant(event, index)] && strings.TrimSpace(event.Content) == "" {
			continue
		}
		agent := strings.TrimSpace(event.AgentID)
		if agent == "" {
			hasAnonymous = true
			anonymous = event.ContentLength
		} else {
			latest[agent] = event.ContentLength
		}
	}
	if len(latest) == 0 {
		return anonymous
	}
	total := 2 * (len(latest) - 1)
	for agent, length := range latest {
		total += length
		if len(latest) > 1 {
			total += len(agent) + 2
		}
	}
	if hasAnonymous {
		total += 2 + anonymous
	}
	return total
}

// codexForkObservedSummaryParticipants preserves evidence for imported events
// without changing their raw nullable metadata. Blank bodies alone prove nothing.
func codexForkObservedSummaryParticipants(calls []db.ToolCall, previous [][]db.CodexForkSummaryParticipant) [][]db.CodexForkSummaryParticipant {
	var result [][]db.CodexForkSummaryParticipant
	for callIndex, call := range calls {
		observed := make(map[db.CodexForkSummaryParticipant]bool)
		if callIndex < len(previous) {
			for _, participant := range previous[callIndex] {
				observed[participant] = true
			}
		}
		for eventIndex, event := range call.ResultEvents {
			if event.SummaryParticipates != nil {
				continue
			}
			participates := strings.TrimSpace(event.Content) != ""
			if event.Content == "" {
				participates = observed[codexForkSummaryParticipant(event, eventIndex)]
			}
			if !participates {
				continue
			}
			for len(result) <= callIndex {
				result = append(result, nil)
			}
			result[callIndex] = append(result[callIndex], codexForkSummaryParticipant(event, eventIndex))
		}
	}
	return result
}

func codexForkSummaryParticipant(event db.ToolResultEvent, index int) db.CodexForkSummaryParticipant {
	return db.CodexForkSummaryParticipant{
		EventIndex: index, AgentID: event.AgentID, Source: event.Source,
		Status: event.Status, Timestamp: event.Timestamp, ContentLength: event.ContentLength,
	}
}

func matchesInheritedUsage(dropped *parser.ParsedMessage, old db.CodexForkMessage, m db.Message) bool {
	if dropped == nil || old.Origin != dropped.CodexOrigin || m.Timestamp != timeutil.Format(dropped.Timestamp) || m.Content != "" || len(m.ToolCalls) != 0 {
		return false
	}
	usage := m.TokenUsage
	if old.Provisional && old.PendingUsage != nil {
		usage = old.PendingUsage.TokenUsage
	}
	return slices.Equal(usage, dropped.TokenUsage)
}

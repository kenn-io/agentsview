package ingest

import (
	"context"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func reconcileOpenClawSQLiteArchive(
	ctx context.Context,
	candidate Candidate,
	prior PriorSession,
	options ContentOptions,
	result HistoryResult,
) (HistoryResult, error) {
	stripped := candidate.Parsed.Session.OpenClawStrippedMessages
	if len(stripped) == 0 {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	if len(prior.Messages) == 0 {
		return result, ctx.Err()
	}

	merged, changed, preserve, restoredFirstUser := mergeOpenClawSQLiteArchive(
		candidate.Messages, stripped, prior.Messages,
	)
	if preserve {
		result.Candidate.Session = prior.Session
		result.Candidate.Messages = prior.Messages
		result.Action = HistoryPreserve
		result.PriorContributed = true
		return result, ctx.Err()
	}
	if !changed {
		return result, ctx.Err()
	}

	merged = dropToolResultImagesIfPolicy(merged, options)
	candidate.Messages = merged
	applyOpenClawSQLiteArchiveSessionFields(
		&candidate.Session, &prior.Session, restoredFirstUser,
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
}

func mergeOpenClawSQLiteArchive(
	parsed []db.Message,
	stripped []parser.OpenClawStrippedMessage,
	stored []db.Message,
) (merged []db.Message, changed bool, preserve bool, restoredFirstUser bool) {
	// PairAndFilterContext drops empty toolResult carriers without renumbering
	// db.Message.Ordinal, so correlate by stable Ordinal rather than slice index.
	ordinalToSlice := make(map[int]int, len(parsed))
	for i, pm := range parsed {
		ordinalToSlice[pm.Ordinal] = i
	}

	var strippedMessages []parser.OpenClawStrippedMessage
	var strippedToolResults []parser.OpenClawStrippedMessage
	emittedSliceSet := make(map[int]parser.OpenClawStrippedMessage)
	for _, st := range stripped {
		if st.IsToolResult {
			strippedToolResults = append(strippedToolResults, st)
			continue
		}
		strippedMessages = append(strippedMessages, st)
		if st.EmittedOrdinal >= 0 {
			if sliceIdx, ok := ordinalToSlice[st.EmittedOrdinal]; ok {
				emittedSliceSet[sliceIdx] = st
			}
		}
	}

	usedStored := make([]bool, len(stored))
	parsedToStored := make([]int, len(parsed))
	for i := range parsedToStored {
		parsedToStored[i] = -1
	}

	// Anchor non-stripped parsed messages to their stored rows first so
	// gap boundaries stay tight for adjacent stripped metadata-only slots.
	for pass := range 3 {
		for i, pm := range parsed {
			if parsedToStored[i] >= 0 {
				continue
			}
			if _, isStripped := emittedSliceSet[i]; isStripped {
				continue
			}
			if idx := findStoredMatchForOpenClawParsed(pm, stored, usedStored, pass); idx >= 0 {
				parsedToStored[i] = idx
				usedStored[idx] = true
			}
		}
	}

	emittedRestored := make(map[int]int)
	omittedInserts := make(map[int][]int)

	for _, st := range strippedMessages {
		emittedSliceIdx := -1
		if st.EmittedOrdinal >= 0 {
			idx, ok := ordinalToSlice[st.EmittedOrdinal]
			if !ok {
				continue
			}
			emittedSliceIdx = idx
		}
		insertPos := openClawSlicePosForOrdinal(parsed, st.BeforeOrdinal)
		anchorPos := insertPos
		isEmitted := emittedSliceIdx >= 0
		if isEmitted {
			anchorPos = emittedSliceIdx
		}
		lo, hi := openClawStrippedStoredGap(
			anchorPos, isEmitted, parsedToStored, len(stored),
		)
		ts := ""
		if !st.Timestamp.IsZero() {
			ts = timeutil.Format(st.Timestamp)
		}
		idx, claimedEmpty, ambiguous := matchStoredRowForOpenClawStripped(
			st, isEmitted, ts, stored, usedStored, lo, hi,
		)
		if ambiguous {
			return nil, false, true, false
		}
		if claimedEmpty >= 0 {
			usedStored[claimedEmpty] = true
			if isEmitted && parsedToStored[emittedSliceIdx] < 0 {
				parsedToStored[emittedSliceIdx] = claimedEmpty
			}
			continue
		}
		if idx < 0 {
			continue
		}
		usedStored[idx] = true
		changed = true
		if isEmitted {
			parsedToStored[emittedSliceIdx] = idx
			emittedRestored[emittedSliceIdx] = idx
		} else {
			omittedInserts[insertPos] = append(omittedInserts[insertPos], idx)
		}
	}

	toolCallChanged := false
	parsedCopy := append([]db.Message(nil), parsed...)
	if len(strippedToolResults) > 0 {
		toolCallChanged = restoreOpenClawStrippedToolResults(
			parsedCopy, parsedToStored, stored, strippedToolResults,
		)
	}
	if !changed && !toolCallChanged {
		return nil, false, false, false
	}

	merged = make([]db.Message, 0, len(parsedCopy)+len(strippedMessages))
	restoredFlags := make([]bool, 0, len(parsedCopy)+len(strippedMessages))
	for i := 0; i <= len(parsedCopy); i++ {
		for _, storedIdx := range omittedInserts[i] {
			merged = append(merged, stored[storedIdx])
			restoredFlags = append(restoredFlags, true)
		}
		if i == len(parsedCopy) {
			break
		}
		if storedIdx, ok := emittedRestored[i]; ok {
			merged = append(merged, restoreOpenClawStrippedMessage(parsedCopy[i], stored[storedIdx]))
			restoredFlags = append(restoredFlags, true)
		} else {
			merged = append(merged, parsedCopy[i])
			restoredFlags = append(restoredFlags, false)
		}
	}
	for i := range merged {
		merged[i].Ordinal = i
	}
	for i, m := range merged {
		if m.Role == string(parser.RoleUser) && !m.IsSystem &&
			m.SourceSubtype != parser.SourceSubtypeToolResult &&
			strings.TrimSpace(m.Content) != "" {
			restoredFirstUser = restoredFlags[i]
			break
		}
	}
	return merged, true, false, restoredFirstUser
}

func openClawSlicePosForOrdinal(parsed []db.Message, ordinal int) int {
	for i, pm := range parsed {
		if pm.Ordinal >= ordinal {
			return i
		}
	}
	return len(parsed)
}

func restoreOpenClawStrippedToolResults(
	parsed []db.Message,
	parsedToStored []int,
	stored []db.Message,
	strippedToolResults []parser.OpenClawStrippedMessage,
) bool {
	strippedIDs := make(map[string]bool)
	for _, st := range strippedToolResults {
		if st.ToolUseID != "" {
			strippedIDs[st.ToolUseID] = true
		}
	}
	if len(strippedIDs) == 0 {
		return false
	}
	changed := false
	for sliceIdx, storedIdx := range parsedToStored {
		if storedIdx < 0 || len(parsed[sliceIdx].ToolCalls) == 0 {
			continue
		}
		storedByID := make(map[string]db.ToolCall, len(stored[storedIdx].ToolCalls))
		for _, sc := range stored[storedIdx].ToolCalls {
			if sc.ToolUseID != "" {
				storedByID[sc.ToolUseID] = sc
			}
		}
		for callIdx, tc := range parsed[sliceIdx].ToolCalls {
			if !strippedIDs[tc.ToolUseID] ||
				tc.ResultContent != "" || tc.ResultContentLength > 0 {
				continue
			}
			sc, ok := storedByID[tc.ToolUseID]
			if !ok || (sc.ResultContent == "" && sc.ResultContentLength == 0 && len(sc.ResultEvents) == 0) {
				continue
			}
			if !changed {
				parsed[sliceIdx].ToolCalls = append([]db.ToolCall(nil), parsed[sliceIdx].ToolCalls...)
			}
			restoredCall := tc
			restoredCall.ResultContent = sc.ResultContent
			restoredCall.ResultContentLength = sc.ResultContentLength
			restoredCall.ResultEvents = sc.ResultEvents
			parsed[sliceIdx].ToolCalls[callIdx] = restoredCall
			changed = true
		}
	}
	return changed
}

func findStoredMatchForOpenClawParsed(
	pm db.Message,
	stored []db.Message,
	usedStored []bool,
	pass int,
) int {
	matchIdx := -1
	for idx, sm := range stored {
		if usedStored[idx] || sm.Role != pm.Role {
			continue
		}
		var ok bool
		switch pass {
		case 0:
			ok = pm.Timestamp != "" && sm.Timestamp == pm.Timestamp &&
				sm.Content == pm.Content
		case 1:
			ok = pm.Timestamp != "" && sm.Timestamp == pm.Timestamp
		default:
			ok = pm.Content != "" && sm.Content == pm.Content
		}
		if !ok {
			continue
		}
		if matchIdx != -1 {
			if pass == 2 {
				return -1
			}
			break
		}
		matchIdx = idx
	}
	return matchIdx
}

func openClawStrippedStoredGap(
	anchorSlicePos int,
	isEmitted bool,
	parsedToStored []int,
	storedLen int,
) (int, int) {
	lo := 0
	leftLimit := min(max(anchorSlicePos, 0), len(parsedToStored))
	for i := leftLimit - 1; i >= 0; i-- {
		if parsedToStored[i] >= 0 {
			lo = parsedToStored[i] + 1
			break
		}
	}
	hi := storedLen
	rightStart := leftLimit
	if isEmitted {
		rightStart = min(anchorSlicePos+1, len(parsedToStored))
	}
	for i := rightStart; i < len(parsedToStored); i++ {
		if parsedToStored[i] >= 0 {
			hi = parsedToStored[i]
			break
		}
	}
	if lo > hi {
		return 0, storedLen
	}
	return lo, hi
}

func matchStoredRowForOpenClawStripped(
	st parser.OpenClawStrippedMessage,
	isEmitted bool,
	ts string,
	stored []db.Message,
	usedStored []bool,
	lo, hi int,
) (contentIdx int, emptyClaimIdx int, ambiguous bool) {
	matchesRole := func(sm db.Message) bool {
		return st.Role == "" || sm.Role == string(st.Role)
	}
	if ts != "" {
		if idx := uniqueOpenClawStoredIndex(stored, usedStored, lo, hi, func(sm db.Message) bool {
			return matchesRole(sm) && sm.Timestamp == ts && openClawStoredHasContent(sm)
		}); idx >= 0 {
			return idx, -1, false
		}
		if isEmitted {
			// Already-empty usage-only row with a matching timestamp: claim it so
			// later gap fallback does not accidentally resurrect a deleted sibling.
			if idx := uniqueOpenClawStoredIndex(stored, usedStored, lo, hi, func(sm db.Message) bool {
				return matchesRole(sm) && sm.Timestamp == ts && !openClawStoredHasContent(sm)
			}); idx >= 0 {
				return -1, idx, false
			}
		}
	}

	var gapCandidates []int
	for i := lo; i < hi; i++ {
		if usedStored[i] || !matchesRole(stored[i]) || !openClawStoredHasContent(stored[i]) {
			continue
		}
		if ts != "" && stored[i].Timestamp != "" && stored[i].Timestamp != ts {
			continue
		}
		gapCandidates = append(gapCandidates, i)
	}
	if len(gapCandidates) == 1 {
		return gapCandidates[0], -1, false
	}
	if len(gapCandidates) > 1 {
		return -1, -1, true
	}
	return -1, -1, false
}

func uniqueOpenClawStoredIndex(
	stored []db.Message,
	usedStored []bool,
	lo, hi int,
	pred func(db.Message) bool,
) int {
	match := -1
	for i := lo; i < hi; i++ {
		if usedStored[i] || !pred(stored[i]) {
			continue
		}
		if match != -1 {
			return -1
		}
		match = i
	}
	return match
}

func openClawStoredHasContent(sm db.Message) bool {
	return strings.TrimSpace(sm.Content) != "" ||
		strings.TrimSpace(sm.ThinkingText) != "" ||
		len(sm.ToolCalls) > 0 ||
		len(sm.ToolResults) > 0
}

func restoreOpenClawStrippedMessage(
	parsed, stored db.Message,
) db.Message {
	restored := parsed
	restored.Content = stored.Content
	restored.ContentLength = stored.ContentLength
	restored.DialogueText = cloneStringPtr(stored.DialogueText)
	restored.ThinkingText = stored.ThinkingText
	restored.HasThinking = stored.HasThinking
	restored.HasToolUse = stored.HasToolUse
	restored.ToolCalls = stored.ToolCalls
	restored.ToolResults = stored.ToolResults
	restored.IsSystem = stored.IsSystem
	restored.SourceType = stored.SourceType
	restored.SourceSubtype = stored.SourceSubtype
	restored.PromptSource = stored.PromptSource
	if restored.Timestamp == "" {
		restored.Timestamp = stored.Timestamp
	}
	if restored.Model == "" {
		restored.Model = stored.Model
	}
	if !restored.HasOutputTokens && stored.HasOutputTokens {
		restored.OutputTokens = stored.OutputTokens
		restored.HasOutputTokens = true
	}
	if !restored.HasContextTokens && stored.HasContextTokens {
		restored.ContextTokens = stored.ContextTokens
		restored.HasContextTokens = true
	}
	if len(restored.TokenUsage) == 0 && len(stored.TokenUsage) > 0 {
		restored.TokenUsage = stored.TokenUsage
	}
	return restored
}

func applyOpenClawSQLiteArchiveSessionFields(
	session *db.Session,
	archived *db.Session,
	restoredFirstUser bool,
) {
	if archived == nil {
		return
	}
	if restoredFirstUser && archived.FirstMessage != nil {
		session.FirstMessage = cloneStringPtr(archived.FirstMessage)
	}
	session.StartedAt = earlierSessionTime(archived.StartedAt, session.StartedAt)
	session.EndedAt = laterSessionTime(archived.EndedAt, session.EndedAt)
}

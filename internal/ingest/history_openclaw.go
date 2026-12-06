package ingest

import (
	"bytes"
	"context"
	"slices"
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

	merged, restoredFlags, changed, preserve, restoredFirstUser := mergeOpenClawSQLiteArchive(
		candidate.Messages, stripped, prior.Messages,
	)
	priorContributed := changed
	if preserve {
		filtered, blockedChanged := applyOpenClawBlockedResultCategories(
			prior.Messages, options.BlockedResultCategories,
		)
		if !blockedChanged {
			result.Candidate.Session = prior.Session
			result.Candidate.Messages = prior.Messages
			result.Action = HistoryPreserve
			result.PriorContributed = true
			return result, ctx.Err()
		}
		merged = filtered
		restoredFirstUser = prior.Session.FirstMessage != nil
		if candidate.Session.SessionName == nil && prior.Session.SessionName != nil {
			candidate.Session.SessionName = cloneStringPtr(prior.Session.SessionName)
		}
		priorContributed = true
	} else {
		baseMessages := merged
		if !changed || len(baseMessages) == 0 {
			baseMessages = candidate.Messages
		}
		var err error
		var repaired bool
		merged, repaired, err = repairOpenClawRestoredToolResultsContext(
			ctx, baseMessages, restoredFlags, candidate.Parsed.Messages, stripped,
			options.BlockedResultCategories,
		)
		if err != nil {
			return HistoryResult{}, err
		}
		if !changed && !repaired {
			return result, ctx.Err()
		}
		merged, _ = applyOpenClawBlockedResultCategories(
			merged, options.BlockedResultCategories,
		)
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
	result.PriorContributed = priorContributed
	return result, ctx.Err()
}

func mergeOpenClawSQLiteArchive(
	parsed []db.Message,
	stripped []parser.OpenClawStrippedMessage,
	stored []db.Message,
) (merged []db.Message, restoredFlags []bool, changed bool, preserve bool, restoredFirstUser bool) {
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
	anchorOpenClawParsedMessages(
		parsed, stored, emittedSliceSet, strippedMessages, parsedToStored, usedStored,
	)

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
			return []db.Message{}, nil, false, true, false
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
		return []db.Message{}, nil, false, false, false
	}

	merged = make([]db.Message, 0, len(parsedCopy)+len(strippedMessages))
	restoredFlags = make([]bool, 0, len(parsedCopy)+len(strippedMessages))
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
	return merged, restoredFlags, true, false, restoredFirstUser
}

type openClawRoleKey struct {
	role  string
	value string
}

type openClawRoleTSContent struct {
	role    string
	ts      string
	content string
}

func anchorOpenClawParsedMessages(
	parsed []db.Message,
	stored []db.Message,
	emittedSliceSet map[int]parser.OpenClawStrippedMessage,
	strippedMessages []parser.OpenClawStrippedMessage,
	parsedToStored []int,
	usedStored []bool,
) {
	strippedRoleTS := make(map[openClawRoleKey]bool)
	strippedAnyRoleTS := make(map[string]bool)
	for _, st := range strippedMessages {
		if st.Timestamp.IsZero() {
			continue
		}
		ts := timeutil.Format(st.Timestamp)
		if st.Role == "" {
			strippedAnyRoleTS[ts] = true
			continue
		}
		strippedRoleTS[openClawRoleKey{role: string(st.Role), value: ts}] = true
	}
	strippedCompetesForTS := func(role, ts string) bool {
		if ts == "" {
			return false
		}
		return strippedAnyRoleTS[ts] || strippedRoleTS[openClawRoleKey{role: role, value: ts}]
	}

	isCandidateParsed := func(i int) bool {
		if parsedToStored[i] >= 0 {
			return false
		}
		_, isStripped := emittedSliceSet[i]
		return !isStripped
	}

	// Pass 0: unique stable SourceUUID when available.
	anchorOpenClawUniqueKey(
		parsed, stored, isCandidateParsed, parsedToStored, usedStored,
		func(m db.Message) (openClawRoleKey, bool) {
			if m.SourceUUID == "" {
				return openClawRoleKey{}, false
			}
			return openClawRoleKey{role: m.Role, value: m.SourceUUID}, true
		},
		nil,
	)

	// Pass 1: unique shared ToolUseID identity.
	storedClaims := make(map[int]int)
	toolMatches := make(map[int]int)
	for i, pm := range parsed {
		if !isCandidateParsed(i) || len(pm.ToolCalls) == 0 {
			continue
		}
		matchIdx := -1
		ambiguous := false
		for j, sm := range stored {
			if usedStored[j] || !openClawMessagesShareToolIdentity(pm, sm) {
				continue
			}
			if matchIdx != -1 {
				ambiguous = true
				break
			}
			matchIdx = j
		}
		if matchIdx >= 0 && !ambiguous {
			toolMatches[i] = matchIdx
			storedClaims[matchIdx]++
		}
	}
	for i, j := range toolMatches {
		if storedClaims[j] == 1 {
			parsedToStored[i] = j
			usedStored[j] = true
		}
	}

	// Pass 2: exact (role, timestamp, content) groups with equal multiplicity.
	parsedByTSContent := make(map[openClawRoleTSContent][]int)
	storedByTSContent := make(map[openClawRoleTSContent][]int)
	for i, pm := range parsed {
		if !isCandidateParsed(i) || pm.Timestamp == "" {
			continue
		}
		k := openClawRoleTSContent{role: pm.Role, ts: pm.Timestamp, content: pm.Content}
		parsedByTSContent[k] = append(parsedByTSContent[k], i)
	}
	for j, sm := range stored {
		if usedStored[j] || sm.Timestamp == "" {
			continue
		}
		k := openClawRoleTSContent{role: sm.Role, ts: sm.Timestamp, content: sm.Content}
		storedByTSContent[k] = append(storedByTSContent[k], j)
	}
	for k, pIdxs := range parsedByTSContent {
		sIdxs := storedByTSContent[k]
		if len(pIdxs) != len(sIdxs) {
			continue
		}
		for pos := range pIdxs {
			parsedToStored[pIdxs[pos]] = sIdxs[pos]
			usedStored[sIdxs[pos]] = true
		}
	}

	// Pass 3: unique (role, timestamp) when no stripped slot competes for it.
	anchorOpenClawUniqueKey(
		parsed, stored, isCandidateParsed, parsedToStored, usedStored,
		func(m db.Message) (openClawRoleKey, bool) {
			if m.Timestamp == "" {
				return openClawRoleKey{}, false
			}
			return openClawRoleKey{role: m.Role, value: m.Timestamp}, true
		},
		func(_, sm db.Message) bool {
			return !strippedCompetesForTS(sm.Role, sm.Timestamp)
		},
	)

	// Pass 4: unique (role, content) unless a stripped slot claims stored's timestamp.
	anchorOpenClawUniqueKey(
		parsed, stored, isCandidateParsed, parsedToStored, usedStored,
		func(m db.Message) (openClawRoleKey, bool) {
			if m.Content == "" {
				return openClawRoleKey{}, false
			}
			return openClawRoleKey{role: m.Role, value: m.Content}, true
		},
		func(pm, sm db.Message) bool {
			return sm.Timestamp == "" ||
				pm.Timestamp == sm.Timestamp ||
				!strippedCompetesForTS(sm.Role, sm.Timestamp)
		},
	)
}

func anchorOpenClawUniqueKey(
	parsed []db.Message,
	stored []db.Message,
	isCandidateParsed func(int) bool,
	parsedToStored []int,
	usedStored []bool,
	keyFn func(db.Message) (openClawRoleKey, bool),
	allow func(pm, sm db.Message) bool,
) {
	parsedByKey := make(map[openClawRoleKey][]int)
	storedByKey := make(map[openClawRoleKey][]int)
	for i, pm := range parsed {
		if !isCandidateParsed(i) {
			continue
		}
		if k, ok := keyFn(pm); ok {
			parsedByKey[k] = append(parsedByKey[k], i)
		}
	}
	for j, sm := range stored {
		if usedStored[j] {
			continue
		}
		if k, ok := keyFn(sm); ok {
			storedByKey[k] = append(storedByKey[k], j)
		}
	}
	for k, pIdxs := range parsedByKey {
		sIdxs := storedByKey[k]
		if len(pIdxs) != 1 || len(sIdxs) != 1 {
			continue
		}
		pi, si := pIdxs[0], sIdxs[0]
		if allow != nil && !allow(parsed[pi], stored[si]) {
			continue
		}
		parsedToStored[pi] = si
		usedStored[si] = true
	}
}

func openClawMessagesShareToolIdentity(parsed, stored db.Message) bool {
	if parsed.Role != stored.Role || len(parsed.ToolCalls) == 0 || len(stored.ToolCalls) == 0 {
		return false
	}
	parsedIDs := make(map[string]string, len(parsed.ToolCalls))
	for _, call := range parsed.ToolCalls {
		id := strings.TrimSpace(call.ToolUseID)
		if id != "" {
			parsedIDs[id] = strings.TrimSpace(call.ToolName)
		}
	}
	for _, call := range stored.ToolCalls {
		id := strings.TrimSpace(call.ToolUseID)
		if id == "" {
			continue
		}
		parsedName, ok := parsedIDs[id]
		if !ok {
			continue
		}
		storedName := strings.TrimSpace(call.ToolName)
		if parsedName != "" && storedName != "" && parsedName != storedName {
			continue
		}
		return true
	}
	return false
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
		clonedCalls := false
		for callIdx, tc := range parsed[sliceIdx].ToolCalls {
			if !strippedIDs[tc.ToolUseID] ||
				tc.ResultContent != "" || tc.ResultContentLength > 0 {
				continue
			}
			sc, ok := storedByID[tc.ToolUseID]
			if !ok || (sc.ResultContent == "" && sc.ResultContentLength == 0 && len(sc.ResultEvents) == 0) {
				continue
			}
			if !clonedCalls {
				parsed[sliceIdx].ToolCalls = append([]db.ToolCall(nil), parsed[sliceIdx].ToolCalls...)
				clonedCalls = true
			}
			restoredCall := tc
			restoredCall.ResultContent = sc.ResultContent
			restoredCall.ResultContentLength = sc.ResultContentLength
			restoredCall.ResultEvents = append([]db.ToolResultEvent(nil), sc.ResultEvents...)
			parsed[sliceIdx].ToolCalls[callIdx] = restoredCall
			changed = true
		}
	}
	return changed
}

func repairOpenClawRestoredToolResultsContext(
	ctx context.Context,
	merged []db.Message,
	restoredFlags []bool,
	parsedMessages []parser.ParsedMessage,
	stripped []parser.OpenClawStrippedMessage,
	blocked map[string]bool,
) ([]db.Message, bool, error) {
	if len(merged) == 0 {
		return merged, false, ctx.Err()
	}
	strippedResultOrdinals := make(map[int]bool)
	strippedToolResultIDs := make(map[string]bool)
	for _, st := range stripped {
		if !st.IsToolResult {
			continue
		}
		if st.EmittedOrdinal >= 0 {
			strippedResultOrdinals[st.EmittedOrdinal] = true
		}
		if st.ToolUseID != "" {
			strippedToolResultIDs[st.ToolUseID] = true
		}
	}

	type intactCarrier struct {
		timestamp string
		results   []parser.ParsedToolResult
	}
	var carriers []intactCarrier
	intactIDs := make(map[string]bool)
	for _, pm := range parsedMessages {
		if len(pm.ToolResults) == 0 || strippedResultOrdinals[pm.Ordinal] {
			continue
		}
		for _, tr := range pm.ToolResults {
			if tr.ToolUseID != "" {
				intactIDs[tr.ToolUseID] = true
			}
		}
		carriers = append(carriers, intactCarrier{
			timestamp: timeutil.Format(pm.Timestamp),
			results:   pm.ToolResults,
		})
	}
	if len(intactIDs) == 0 {
		return merged, false, ctx.Err()
	}

	targetCallIDs := make(map[string]bool)
	var targetMsgIndices []int
	for mi := range merged {
		if len(merged[mi].ToolCalls) == 0 {
			continue
		}
		isRestored := mi < len(restoredFlags) && restoredFlags[mi]
		msgTargeted := false
		for _, tc := range merged[mi].ToolCalls {
			if tc.ToolUseID == "" || !intactIDs[tc.ToolUseID] {
				continue
			}
			if isRestored || strippedToolResultIDs[tc.ToolUseID] {
				targetCallIDs[tc.ToolUseID] = true
				msgTargeted = true
			}
		}
		if msgTargeted {
			targetMsgIndices = append(targetMsgIndices, mi)
		}
	}
	if len(targetCallIDs) == 0 {
		return merged, false, ctx.Err()
	}

	pairMsgs := make([]db.Message, 0, len(targetMsgIndices)+len(carriers))
	for _, mi := range targetMsgIndices {
		msg := merged[mi]
		msg.ToolCalls = append([]db.ToolCall(nil), msg.ToolCalls...)
		for ci := range msg.ToolCalls {
			if !targetCallIDs[msg.ToolCalls[ci].ToolUseID] {
				continue
			}
			msg.ToolCalls[ci].ResultContent = ""
			msg.ToolCalls[ci].ResultContentLength = 0
			msg.ToolCalls[ci].ResultEvents = nil
		}
		pairMsgs = append(pairMsgs, msg)
	}
	for _, c := range carriers {
		var relevant []parser.ParsedToolResult
		for _, tr := range c.results {
			if targetCallIDs[tr.ToolUseID] {
				relevant = append(relevant, tr)
			}
		}
		if len(relevant) == 0 {
			continue
		}
		converted, err := ConvertToolResultsContext(ctx, relevant)
		if err != nil {
			return nil, false, err
		}
		pairMsgs = append(pairMsgs, db.Message{
			Role:        string(parser.RoleUser),
			Timestamp:   c.timestamp,
			ToolResults: converted,
		})
	}
	if err := PairToolResultsContext(ctx, pairMsgs, blocked); err != nil {
		return nil, false, err
	}

	var out []db.Message
	for i, mi := range targetMsgIndices {
		msgChanged := false
		for ci := range pairMsgs[i].ToolCalls {
			if !targetCallIDs[pairMsgs[i].ToolCalls[ci].ToolUseID] {
				continue
			}
			if err := pairToolCallResultSummaryContext(
				ctx, &pairMsgs[i].ToolCalls[ci], blocked,
			); err != nil {
				return nil, false, err
			}
			if !openClawToolCallResultEqual(merged[mi].ToolCalls[ci], pairMsgs[i].ToolCalls[ci]) {
				msgChanged = true
			}
		}
		if !msgChanged {
			continue
		}
		if out == nil {
			out = append([]db.Message(nil), merged...)
		}
		out[mi] = pairMsgs[i]
	}
	if out == nil {
		return merged, false, ctx.Err()
	}
	return out, true, ctx.Err()
}

func openClawToolCallResultEqual(a, b db.ToolCall) bool {
	if a.ResultContent != b.ResultContent ||
		a.ResultContentLength != b.ResultContentLength {
		return false
	}
	return slices.EqualFunc(a.ResultEvents, b.ResultEvents, func(x, y db.ToolResultEvent) bool {
		return x.ToolUseID == y.ToolUseID &&
			x.Source == y.Source &&
			x.Status == y.Status &&
			x.Content == y.Content &&
			x.ContentLength == y.ContentLength &&
			x.Timestamp == y.Timestamp &&
			x.EventIndex == y.EventIndex &&
			bytes.Equal(x.RawContentDigest, y.RawContentDigest)
	})
}

func applyOpenClawBlockedResultCategories(
	messages []db.Message, blocked map[string]bool,
) ([]db.Message, bool) {
	if len(messages) == 0 {
		return []db.Message{}, false
	}
	if len(blocked) == 0 {
		return messages, false
	}
	var out []db.Message
	for mi := range messages {
		msg := messages[mi]
		var calls []db.ToolCall
		for ci := range msg.ToolCalls {
			call := msg.ToolCalls[ci]
			if !blocked[call.Category] {
				continue
			}
			callChanged := false
			if call.ResultContent != "" {
				call.ResultContentLength = db.ResolveResultContentLength(
					call.ResultContent, call.ResultContentLength,
				)
				call.ResultContent = ""
				callChanged = true
			}
			var events []db.ToolResultEvent
			for ei := range call.ResultEvents {
				ev := call.ResultEvents[ei]
				if ev.Content == "" {
					continue
				}
				if events == nil {
					events = append([]db.ToolResultEvent(nil), call.ResultEvents...)
				}
				ev.ContentLength = db.ResolveResultContentLength(
					ev.Content, ev.ContentLength,
				)
				ev.Content = ""
				events[ei] = ev
				callChanged = true
			}
			if events != nil {
				call.ResultEvents = events
			}
			if !callChanged {
				continue
			}
			if calls == nil {
				calls = append([]db.ToolCall(nil), msg.ToolCalls...)
			}
			calls[ci] = call
		}
		if calls == nil {
			continue
		}
		if out == nil {
			out = append([]db.Message(nil), messages...)
		}
		msg.ToolCalls = calls
		out[mi] = msg
	}
	if out == nil {
		return messages, false
	}
	return out, true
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
		var tsMatches []int
		hasContentMatch := false
		for i := lo; i < hi; i++ {
			if usedStored[i] || !matchesRole(stored[i]) || stored[i].Timestamp != ts {
				continue
			}
			tsMatches = append(tsMatches, i)
			if openClawStoredHasContent(stored[i]) {
				hasContentMatch = true
			}
		}
		if len(tsMatches) == 1 {
			idx := tsMatches[0]
			if openClawStoredHasContent(stored[idx]) {
				return idx, -1, false
			}
			if isEmitted {
				// Already-empty usage-only row with a matching timestamp: claim it so
				// later gap fallback does not accidentally resurrect a deleted sibling.
				return -1, idx, false
			}
			return -1, -1, false
		}
		if len(tsMatches) > 1 {
			if hasContentMatch {
				return -1, -1, true
			}
			return -1, -1, false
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
	restored.ToolCalls = append([]db.ToolCall(nil), stored.ToolCalls...)
	restored.ToolResults = append([]db.ToolResult(nil), stored.ToolResults...)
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
